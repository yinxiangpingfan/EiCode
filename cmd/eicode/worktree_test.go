package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"eicode/internal/agent"
	"eicode/internal/llm"
	"eicode/internal/memory"
	"eicode/internal/perm"
	"eicode/internal/store"
	"eicode/internal/tool"
	"eicode/internal/tui"
	"eicode/internal/worktree"
)

func initTestGitRepo(t *testing.T) string {
	t.Helper()
	// 隔离 TMPDIR 防止 perm.Sandbox 的系统 temp 白名单覆盖主仓库路径。
	base := t.TempDir()
	sandboxTmp := filepath.Join(base, "sandbox-tmp")
	if err := os.MkdirAll(sandboxTmp, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", sandboxTmp)
	t.Setenv("HOME", filepath.Join(base, "home"))

	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=tester",
			"GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=tester",
			"GIT_COMMITTER_EMAIL=tester@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "AGENTS.md"), []byte("MAIN_REPO_INSTRUCTIONS\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md", "AGENTS.md")
	runGit("commit", "-m", "initial")

	realRepo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		return repo
	}
	return realRepo
}

type noopProvider struct{}

func (noopProvider) Name() string { return "noop" }
func (noopProvider) Stream(context.Context, llm.Request) (<-chan llm.Event, error) {
	ch := make(chan llm.Event)
	close(ch)
	return ch, nil
}

func TestParseCLIArgs(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want cliOptions
	}{
		{"empty", nil, cliOptions{}},
		{"bare -w", []string{"-w"}, cliOptions{worktreeSet: true}},
		{"bare --worktree before --config", []string{"--worktree", "--config", "c.yaml"}, cliOptions{worktreeSet: true, configPath: "c.yaml"}},
		{"--worktree=name", []string{"--worktree=feat-a"}, cliOptions{worktreeSet: true, worktreeName: "feat-a"}},
		{"-w name", []string{"-w", "feat-b"}, cliOptions{worktreeSet: true, worktreeName: "feat-b"}},
		{"bare --resume", []string{"--resume"}, cliOptions{resumeSet: true}},
		{"--resume=id", []string{"--resume=abc123"}, cliOptions{resumeSet: true, resumeID: "abc123"}},
		{"--resume id --worktree feat", []string{"--resume", "abc123", "--worktree", "feat-c"}, cliOptions{resumeSet: true, resumeID: "abc123", worktreeSet: true, worktreeName: "feat-c"}},
		{"--resume --worktree", []string{"--resume", "--worktree"}, cliOptions{resumeSet: true, worktreeSet: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseCLIArgs(tc.args)
			if err != nil {
				t.Fatalf("parseCLIArgs(%v) err = %v", tc.args, err)
			}
			if got != tc.want {
				t.Fatalf("parseCLIArgs(%v) = %+v, want %+v", tc.args, got, tc.want)
			}
		})
	}

	if _, err := parseCLIArgs([]string{"--help"}); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("--help 应返回 flag.ErrHelp, got %v", err)
	}
	for _, bad := range [][]string{{"--unknown"}, {"positional"}} {
		if _, err := parseCLIArgs(bad); err == nil {
			t.Fatalf("parseCLIArgs(%v) 应报错", bad)
		}
	}
}

func TestWorktreeCoordRuntimeSwitch(t *testing.T) {
	repo := initTestGitRepo(t)
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	root, err := store.Root()
	if err != nil {
		t.Fatal(err)
	}
	projectKey := store.ProjectKey(repo)
	tools, err := tool.Builtin(repo)
	if err != nil {
		t.Fatal(err)
	}
	engine := buildPermEngine(repo, projectKey)
	if engine == nil {
		t.Fatal("engine 不应为 nil")
	}
	if err := engine.Trust(); err != nil {
		t.Fatal(err)
	}
	hooks := buildHookEngine(repo, projectKey, engine)
	hookAdp := newHooksAdapter(hooks)
	ctxSrc := newContextSource(projectKey, engine)
	// 在主仓库写入一条项目记忆，验证进入 Worktree 后记忆仍锚定主仓库。
	memDir := ctxSrc.mem.Dir(memory.ScopeProject)
	if err := os.MkdirAll(memDir, 0o755); err != nil {
		t.Fatal(err)
	}
	note := memory.Note{Name: "main-note", Type: memory.TypeProject, Description: "anchored to main repo", Body: "body"}
	if err := os.WriteFile(filepath.Join(memDir, "main-note.md"), []byte(note.Render()), 0o644); err != nil {
		t.Fatal(err)
	}
	ag := agent.New(noopProvider{}, tools, engine)
	ag.SetHooks(hooks)
	ag.SetRuntime(repo, "test-model")
	ag.SetContextSource(ctxSrc)

	sess, err := store.Open(repo, "noop", "test-model")
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	mgr, err := worktree.NewManager(context.Background(), repo, filepath.Join(root, "worktree.yaml"), func() bool { return engine.Trusted() })
	if err != nil {
		t.Fatal(err)
	}
	coord := newWorktreeCoord(mgr, repo, "test-model", tools, engine, hooks, hookAdp, ctxSrc, ag, sess)

	// 进入 Worktree feat-switch
	if _, _, err := coord.Enter("feat-switch"); err != nil {
		t.Fatalf("Enter 失败: %v", err)
	}
	act := coord.Active()
	if act == nil || act.Name != "feat-switch" {
		t.Fatalf("Active = %+v", act)
	}
	// 严禁 os.Chdir
	afterWd, _ := os.Getwd()
	if afterWd != origWd {
		t.Fatalf("进程 cwd 不应改变: before=%s after=%s", origWd, afterWd)
	}
	if tools.Cwd() != act.Path {
		t.Fatalf("tools.Cwd() = %s, want %s", tools.Cwd(), act.Path)
	}
	if hooks.Cwd() != act.Path {
		t.Fatalf("hooks.Cwd() = %s, want %s", hooks.Cwd(), act.Path)
	}
	if !engine.Trusted() {
		t.Fatal("托管 Worktree 应继承主仓库信任")
	}

	// 沙箱隔离：拒绝写主仓库文件，允许写 Worktree 内文件
	outsideArgs, _ := json.Marshal(map[string]string{"path": filepath.Join(repo, "escape.txt"), "content": "x"})
	if dec := engine.Evaluate(perm.ModeDefault, "write", outsideArgs); dec.Kind != perm.KindDeny || dec.RuleID != "sandbox.outside" {
		t.Fatalf("在 Worktree 内写主仓库应被沙箱拒绝: %+v", dec)
	}
	insideArgs, _ := json.Marshal(map[string]string{"path": "inside.txt", "content": "ok"})
	if dec := engine.Evaluate(perm.ModeDefault, "write", insideArgs); dec.Kind != perm.KindAllow {
		t.Fatalf("在 Worktree 内写相对路径应允许: %+v", dec)
	}

	// 在 Worktree 内修改 AGENTS.md，刷新后 ctxSrc 立即读到 Worktree 版本且项目记忆仍来自主仓库
	if err := os.WriteFile(filepath.Join(act.Path, "AGENTS.md"), []byte("WORKTREE_ONLY_INSTRUCTIONS\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctxSrc.SetInstructionsRoot(repo) // 先重置再切回以强制重读
	ctxSrc.SetInstructionsRoot(act.Path)
	var ctxJoined strings.Builder
	for _, m := range ctxSrc.Context() {
		ctxJoined.WriteString(m.Text())
	}
	if !strings.Contains(ctxJoined.String(), "WORKTREE_ONLY_INSTRUCTIONS") {
		t.Fatalf("Worktree 内应读到隔离分支 AGENTS.md: %s", ctxJoined.String())
	}
	if !strings.Contains(ctxJoined.String(), "main-note") {
		t.Fatalf("项目记忆应仍锚定主仓库: %s", ctxJoined.String())
	}

	// 在 Worktree 中新增项目级 hooks.yaml 并验证 Rebind 能加载
	if err := os.MkdirAll(filepath.Join(act.Path, ".eicode"), 0o755); err != nil {
		t.Fatal(err)
	}
	hookYAML := "hooks:\n  - id: wt-only\n    event: pre_tool_use\n    action:\n      type: command\n      command: \"true\"\n"
	if err := os.WriteFile(filepath.Join(act.Path, ".eicode", "hooks.yaml"), []byte(hookYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	hooks.Rebind(act.Path, act.Path)
	foundWT := false
	for _, sum := range hooks.Summaries() {
		if sum.Name == "project" && sum.Rules == 1 {
			foundWT = true
		}
	}
	if !foundWT {
		t.Fatalf("Worktree 的 .eicode/hooks.yaml 未生效: %+v", hooks.Summaries())
	}

	// 强制退出回主仓库，所有运行时组件与信任、AGENTS.md、hooks.yaml 必须完整恢复
	if _, _, err := coord.Exit(tui.WorktreeActionForceRemove); err != nil {
		t.Fatalf("Exit 失败: %v", err)
	}
	if coord.Active() != nil {
		t.Fatal("退出后 Active 应为 nil")
	}
	if tools.Cwd() != repo || hooks.Cwd() != repo {
		t.Fatalf("退出后 cwd 未恢复主仓库: tools=%s hooks=%s", tools.Cwd(), hooks.Cwd())
	}
	if !engine.Trusted() {
		t.Fatal("退出回主仓库后信任状态不应丢失")
	}
	ctxJoined.Reset()
	for _, m := range ctxSrc.Context() {
		ctxJoined.WriteString(m.Text())
	}
	if !strings.Contains(ctxJoined.String(), "MAIN_REPO_INSTRUCTIONS") || strings.Contains(ctxJoined.String(), "WORKTREE_ONLY_INSTRUCTIONS") {
		t.Fatalf("退出后 AGENTS.md 应恢复主仓库版本: %s", ctxJoined.String())
	}
	if sess.ActiveWorktree() != nil {
		t.Fatalf("退出后 session.ActiveWorktree 应为 nil: %+v", sess.ActiveWorktree())
	}
}

func TestWorktreeLLMTools(t *testing.T) {
	// 1. 非 Git 目录也必须注册工具且执行返回 ErrNotGitRepo
	nonGitDir := t.TempDir()
	nonGitTools, err := tool.Builtin(nonGitDir)
	if err != nil {
		t.Fatal(err)
	}
	nonGitCoord := newWorktreeCoord(nil, nonGitDir, "m", nonGitTools, nil, nil, nil, nil, nil, nil)
	if err := nonGitCoord.registerWorktreeTools(nonGitTools); err != nil {
		t.Fatal(err)
	}
	enterT, ok := nonGitTools.Get("enter_worktree")
	if !ok || enterT.CanParallel || enterT.ReadOnly || enterT.Plan {
		t.Fatalf("enter_worktree 元数据不符合契约: %+v ok=%v", enterT, ok)
	}
	exitT, ok := nonGitTools.Get("exit_worktree")
	if !ok || exitT.CanParallel || exitT.ReadOnly || exitT.Plan {
		t.Fatalf("exit_worktree 元数据不符合契约: %+v ok=%v", exitT, ok)
	}
	if res := nonGitTools.Execute(context.Background(), "enter_worktree", json.RawMessage(`{}`)); !res.IsError {
		t.Fatalf("非 Git 目录执行 enter_worktree 应报错: %+v", res)
	}

	// 2. Git 仓库内测试路径遍历拦截、进入、脏退出确认桥接与干净自动退出
	repo := initTestGitRepo(t)
	root, _ := store.Root()
	tools, err := tool.Builtin(repo)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.Open(repo, "noop", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	mgr, err := worktree.NewManager(context.Background(), repo, filepath.Join(root, "worktree.yaml"), func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	coord := newWorktreeCoord(mgr, repo, "m", tools, nil, nil, nil, nil, nil, sess)
	if err := coord.registerWorktreeTools(tools); err != nil {
		t.Fatal(err)
	}

	// 路径遍历拒绝
	for _, bad := range []string{`{"name":"../escape"}`, `{"name":".meta"}`, `{"name":"/tmp/x"}`} {
		if res := tools.Execute(context.Background(), "enter_worktree", json.RawMessage(bad)); !res.IsError {
			t.Fatalf("应拒绝非法名 %s: %+v", bad, res)
		}
	}

	// 正常进入
	res := tools.Execute(context.Background(), "enter_worktree", json.RawMessage(`{"name":"tool-wt"}`))
	if res.IsError || !strings.Contains(res.Content, "tool-wt") {
		t.Fatalf("enter_worktree 失败: %+v", res)
	}
	wtPath := mgr.Active().Path

	// 禁止嵌套
	if res := tools.Execute(context.Background(), "enter_worktree", json.RawMessage(`{"name":"nested"}`)); !res.IsError {
		t.Fatalf("嵌套 enter_worktree 应被拒绝: %+v", res)
	}

	// 制造脏文件，调用 exit_worktree(action="remove") 必须触发用户确认回调
	if err := os.WriteFile(filepath.Join(wtPath, "dirty.txt"), []byte("wip"), 0o644); err != nil {
		t.Fatal(err)
	}
	prompted := 0
	coord.SetPromptExit(func(_ context.Context, name, branch, path string, st tui.WorktreeStatus) tui.WorktreeExitAction {
		prompted++
		if name != "tool-wt" || !st.Dirty {
			t.Errorf("promptExit 参数异常: name=%s st=%+v", name, st)
		}
		if prompted == 1 {
			return tui.WorktreeActionCancel
		}
		return tui.WorktreeActionKeep
	})

	// 第一次：用户取消 → 必须留在 Worktree 中
	res = tools.Execute(context.Background(), "exit_worktree", json.RawMessage(`{"action":"remove"}`))
	if res.IsError || mgr.Active() == nil || prompted != 1 {
		t.Fatalf("用户取消应留在 Worktree: res=%+v active=%v prompted=%d", res, mgr.Active(), prompted)
	}

	// 第二次：用户选保留 → 回到主仓库且目录保留
	res = tools.Execute(context.Background(), "exit_worktree", json.RawMessage(`{"action":"remove"}`))
	if res.IsError || mgr.Active() != nil || prompted != 2 {
		t.Fatalf("用户选择保留应返回主仓库: res=%+v active=%v prompted=%d", res, mgr.Active(), prompted)
	}
	if _, err := os.Stat(filepath.Join(wtPath, "dirty.txt")); err != nil {
		t.Fatalf("保留后脏文件应仍在磁盘: %v", err)
	}

	// 新建干净 Worktree，exit_worktree(action="remove") 无需确认直接清理
	res = tools.Execute(context.Background(), "enter_worktree", json.RawMessage(`{"name":"clean-tool-wt"}`))
	if res.IsError {
		t.Fatalf("enter clean-tool-wt 失败: %+v", res)
	}
	cleanPath := mgr.Active().Path
	res = tools.Execute(context.Background(), "exit_worktree", json.RawMessage(`{"action":"remove"}`))
	if res.IsError || prompted != 2 || mgr.Active() != nil {
		t.Fatalf("干净 Worktree 退出不应触发确认卡: res=%+v prompted=%d", res, prompted)
	}
	if _, err := os.Stat(cleanPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("干净 Worktree 目录应已删除: %v", err)
	}
}

func TestWorktreeSessionRestoreAndShutdown(t *testing.T) {
	repo := initTestGitRepo(t)
	root, _ := store.Root()
	tools, err := tool.Builtin(repo)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.Open(repo, "noop", "m")
	if err != nil {
		t.Fatal(err)
	}
	// 让草稿落盘归档，确保 JSONL 持久化被真实校验
	if err := sess.StartFirstPrompt("hi"); err != nil {
		t.Fatal(err)
	}
	sessID := sess.ID

	mgr1, err := worktree.NewManager(context.Background(), repo, filepath.Join(root, "worktree.yaml"), func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	coord1 := newWorktreeCoord(mgr1, repo, "m", tools, nil, nil, nil, nil, nil, sess)
	if _, _, err := coord1.Enter("dirty-exit"); err != nil {
		t.Fatal(err)
	}
	wtPath := mgr1.Active().Path
	if err := os.WriteFile(filepath.Join(wtPath, "uncommitted.txt"), []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. 脏态进程退出：静默保留、释放锁、返回提示行、JSONL 保留 enter
	hint := coord1.Shutdown(context.Background())
	if !strings.Contains(hint, "dirty-exit") || !strings.Contains(hint, "--resume") {
		t.Fatalf("脏态退出应返回保留提示: %q", hint)
	}
	_ = sess.Close()

	// 2. 重启后 --resume：自动恢复 Worktree
	reopened, err := openInitialSession(repo, "noop", "m", cliOptions{resumeSet: true, resumeID: sessID[:6]})
	if err != nil {
		t.Fatalf("openInitialSession 前缀恢复失败: %v", err)
	}
	defer reopened.Close()
	if aw := reopened.ActiveWorktree(); aw == nil || aw.Name != "dirty-exit" {
		t.Fatalf("恢复会话应仍记录活跃 Worktree dirty-exit: %+v", aw)
	}
	mgr2, err := worktree.NewManager(context.Background(), repo, filepath.Join(root, "worktree.yaml"), func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	coord2 := newWorktreeCoord(mgr2, repo, "m", tools, nil, nil, nil, nil, nil, reopened)
	notice := coord2.RestoreSession(context.Background(), reopened)
	if !strings.Contains(notice, "已恢复到 Worktree dirty-exit") || tools.Cwd() != wtPath {
		t.Fatalf("RestoreSession 应自动恢复: notice=%q cwd=%s", notice, tools.Cwd())
	}

	// 3. 删除脏文件变干净后退出：静默清理目录与分支并追加 exit 记录
	if err := os.Remove(filepath.Join(wtPath, "uncommitted.txt")); err != nil {
		t.Fatal(err)
	}
	hintClean := coord2.Shutdown(context.Background())
	if hintClean != "" {
		t.Fatalf("干净退出不应返回保留提示: %q", hintClean)
	}
	if _, err := os.Stat(wtPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("干净退出应自动删除目录: %v", err)
	}
	if reopened.ActiveWorktree() != nil {
		t.Fatalf("干净退出后会话应已追加 exit 记录: %+v", reopened.ActiveWorktree())
	}

	// 4. 外部删除目录后的优雅回退
	if _, _, err := coord2.Enter("vanished-wt"); err != nil {
		t.Fatal(err)
	}
	vanishedPath := mgr2.Active().Path
	mgr2.ReleaseActive()
	if err := os.RemoveAll(vanishedPath); err != nil {
		t.Fatal(err)
	}
	fallbackNotice := coord2.RestoreSession(context.Background(), reopened)
	if !strings.Contains(fallbackNotice, "已不存在") || tools.Cwd() != repo {
		t.Fatalf("目录缺失时应优雅回退主仓库: notice=%q cwd=%s", fallbackNotice, tools.Cwd())
	}
}
