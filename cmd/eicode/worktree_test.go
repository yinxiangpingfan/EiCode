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
	"time"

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
	if _, _, err := coord.exitUnverified(tui.WorktreeActionForceRemove); err != nil {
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
	coord.SetPromptExit(func(_ context.Context, name, branch, head, path string, st tui.WorktreeStatus) tui.WorktreeExitAction {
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

type noopTestProvider struct{}

func (noopTestProvider) Name() string { return "noop" }
func (noopTestProvider) Stream(context.Context, llm.Request) (<-chan llm.Event, error) {
	ch := make(chan llm.Event, 2)
	ch <- llm.Event{Kind: llm.EventTextDelta, Text: "ok"}
	ch <- llm.Event{Kind: llm.EventDone}
	close(ch)
	return ch, nil
}

func drainRemindersFromAgent(t *testing.T, ag *agent.Agent) string {
	t.Helper()
	hist := []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "ping"}}}}
	var done agent.Event
	for ev := range ag.Run(context.Background(), hist, agent.RunOpts{Mode: perm.ModeYolo}) {
		if ev.Kind == agent.EventTurnDone {
			done = ev
		}
	}
	var out []string
	for _, m := range done.Turn {
		if m.Origin == llm.OriginReminder {
			for _, b := range m.Blocks {
				out = append(out, b.Text)
			}
		}
	}
	return strings.Join(out, "\n")
}

func TestStartupResumeSameWorktreeLockedFallsBackAndNotifiesModel(t *testing.T) {
	repo := initTestGitRepo(t)
	ctx := context.Background()

	// 1. 进程 A 创建归档会话并进入 lock-wt，随后保留退出
	sessA, err := store.Open(repo, "noop", "m")
	if err != nil {
		t.Fatal(err)
	}
	if err := sessA.StartFirstPrompt("initial turn"); err != nil {
		t.Fatal(err)
	}
	if err := sessA.AppendTurn(store.Turn{
		User: "initial turn",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "initial turn"}}},
			{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "ok"}}},
		},
		End: "done",
	}); err != nil {
		t.Fatal(err)
	}
	sessID := sessA.ID
	mgrA, err := worktree.NewManager(ctx, repo, "", func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	coordA := newWorktreeCoord(mgrA, repo, "m", tool.NewRegistry(repo), nil, nil, nil, nil, nil, sessA)
	if _, err := coordA.EnterStartup(ctx, "lock-wt"); err != nil {
		t.Fatal(err)
	}
	// 保持 mgrA 持锁（模拟另一进程正占用 lock-wt），仅关闭会话句柄以便进程 B 按 ID 打开
	_ = sessA.Close()
	defer mgrA.ReleaseActive()

	// 2. 进程 B 用 --resume <ID> --worktree lock-wt 启动：必须回退主仓库且不报错，并向模型注入退出提醒
	sessB, err := openInitialSession(repo, "noop", "m", cliOptions{resumeSet: true, resumeID: sessID[:6]})
	if err != nil {
		t.Fatalf("openInitialSession: %v", err)
	}
	defer sessB.Close()
	toolsB := tool.NewRegistry(repo)
	engB, err := perm.New(repo, perm.Paths{})
	if err != nil {
		t.Fatal(err)
	}
	agB := agent.New(noopTestProvider{}, toolsB, engB)
	mgrB, err := worktree.NewManager(ctx, repo, "", func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	coordB := newWorktreeCoord(mgrB, repo, "m", toolsB, engB, nil, nil, nil, agB, sessB)

	notice, err := resolveStartupWorktree(ctx, cliOptions{
		resumeSet:    true,
		resumeID:     sessID[:6],
		worktreeSet:  true,
		worktreeName: "lock-wt",
	}, sessB, coordB)
	if err != nil {
		t.Fatalf("--resume + 同名 --worktree 锁冲突应优雅回退，不应返回致命错误: %v", err)
	}
	if !strings.Contains(notice, "占用") {
		t.Fatalf("回退提示应说明被其他进程占用: %q", notice)
	}
	if mgrB.Active() != nil || toolsB.Cwd() != repo {
		t.Fatalf("锁冲突回退后应停留在主仓库: active=%+v cwd=%s", mgrB.Active(), toolsB.Cwd())
	}
	rems := drainRemindersFromAgent(t, agB)
	if !strings.Contains(rems, "Exited Git worktree") || !strings.Contains(rems, "lock-wt") {
		t.Fatalf("锁冲突回退后应向模型注入工作区回退提醒，实际: %q", rems)
	}
}

func TestEnterStartupWithHistoryEnqueuesWorkspaceNotice(t *testing.T) {
	repo := initTestGitRepo(t)
	ctx := context.Background()

	sess, err := store.Open(repo, "noop", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if err := sess.AppendTurn(store.Turn{
		User: "main repo turn",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "main repo turn"}}},
			{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "done"}}},
		},
		End: "done",
	}); err != nil {
		t.Fatal(err)
	}

	tools := tool.NewRegistry(repo)
	eng, err := perm.New(repo, perm.Paths{})
	if err != nil {
		t.Fatal(err)
	}
	ag := agent.New(noopTestProvider{}, tools, eng)
	mgr, err := worktree.NewManager(ctx, repo, "", func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	coord := newWorktreeCoord(mgr, repo, "m", tools, eng, nil, nil, nil, ag, sess)
	defer coord.Shutdown(ctx)

	if _, err := coord.EnterStartup(ctx, "hist-wt"); err != nil {
		t.Fatalf("EnterStartup: %v", err)
	}
	rems := drainRemindersFromAgent(t, ag)
	if !strings.Contains(rems, "hist-wt") || !strings.Contains(rems, "eicode/hist-wt") {
		t.Fatalf("已有历史会话经 --worktree 启动切入时应追加目录切换提醒，实际: %q", rems)
	}
}

func TestDetachedEnterRollsBackAndSerializesWithSessionSwitch(t *testing.T) {
	repo := initTestGitRepo(t)
	ctx := context.Background()

	// 配置可信的慢 post_create，写入就绪哨兵文件后短暂等待，模拟双 Ctrl+C 强制脱离窗口
	readyFile := filepath.Join(t.TempDir(), "post-create-ready")
	wtYAML := "post_create:\n  - cmd: \"touch '" + readyFile + "' && sleep 0.4\"\n"
	if err := os.MkdirAll(filepath.Join(repo, ".eicode"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".eicode", "worktree.yaml"), []byte(wtYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	sess1, err := store.Open(repo, "noop", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer sess1.Close()
	sess2, err := store.Open(repo, "noop", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer sess2.Close()

	tools := tool.NewRegistry(repo)
	mgr, err := worktree.NewManager(ctx, repo, "", func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	coord := newWorktreeCoord(mgr, repo, "m", tools, nil, nil, nil, nil, nil, sess1)
	if err := coord.registerWorktreeTools(tools); err != nil {
		t.Fatal(err)
	}
	enterTool, ok := tools.Get("enter_worktree")
	if !ok {
		t.Fatal("enter_worktree 未注册")
	}

	enterCtx, cancelEnter := context.WithCancel(ctx)
	enterDone := make(chan error, 1)
	go func() {
		_, err := enterTool.Execute(enterCtx, json.RawMessage(`{"name":"detached-wt"}`))
		enterDone <- err
	}()

	// 等待 post_create 启动（此时 Manager.Enter 正在运行且 coord.opMu 被持有）
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			cancelEnter()
			t.Fatal("等待 post_create 就绪超时")
		}
		time.Sleep(15 * time.Millisecond)
	}

	// 模拟双 Ctrl+C 强制脱离并立刻 /resume 切换到 sess2
	cancelEnter()
	switchDone := make(chan struct{})
	go func() {
		coord.RestoreSession(ctx, sess2)
		close(switchDone)
	}()

	enterErr := <-enterDone
	if enterErr == nil {
		t.Fatal("被强制脱离并切走会话的 enter_worktree 必须返回错误并回滚")
	}
	<-switchDone

	if sess2.ActiveWorktree() != nil {
		t.Fatalf("新会话 sess2 绝不能被旧 enter_worktree 写入 Worktree 记录: %+v", sess2.ActiveWorktree())
	}
	if sess1.ActiveWorktree() != nil {
		t.Fatalf("已回滚的旧 enter_worktree 不应写入 sess1: %+v", sess1.ActiveWorktree())
	}
	if mgr.Active() != nil || tools.Cwd() != repo {
		t.Fatalf("回滚并切到 sess2 后必须停留在主仓库: active=%+v cwd=%s", mgr.Active(), tools.Cwd())
	}
}

func TestShutdownDraftHintAndForeignOrDetachedBranchKept(t *testing.T) {
	repo := initTestGitRepo(t)
	ctx := context.Background()

	// 1. 未归档草稿 + post_create/未追踪脏文件退出：提示使用 --worktree <name> 而非 --resume
	draftSess, err := store.Open(repo, "noop", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer draftSess.Close()
	if draftSess.Archive() != "" {
		t.Fatalf("预期草稿会话未建档，实际: %s", draftSess.Archive())
	}
	tools := tool.NewRegistry(repo)
	mgr, err := worktree.NewManager(ctx, repo, "", func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	coord := newWorktreeCoord(mgr, repo, "m", tools, nil, nil, nil, nil, nil, draftSess)
	if _, err := coord.EnterStartup(ctx, "draft-dirty"); err != nil {
		t.Fatal(err)
	}
	wtPath := mgr.Active().Path
	if err := os.WriteFile(filepath.Join(wtPath, "generated.txt"), []byte("from post_create\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	draftHint := coord.Shutdown(ctx)
	if !strings.Contains(draftHint, "--worktree draft-dirty") || strings.Contains(draftHint, "--resume") {
		t.Fatalf("未归档草稿脏退应提示 --worktree draft-dirty 而非 --resume，实际: %q", draftHint)
	}

	// 2. 已归档会话退出时目录删除成功但分支删除失败：记录 exit(branch_kept)，提示准确说明目录已清理且分支保留
	archSess, err := store.Open(repo, "noop", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer archSess.Close()
	if err := archSess.AppendTurn(store.Turn{
		User: "turn1",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "turn1"}}},
			{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "ok"}}},
		},
		End: "done",
	}); err != nil {
		t.Fatal(err)
	}
	coord.RestoreSession(ctx, archSess)
	if _, _, err := coord.Enter("partial-exit"); err != nil {
		t.Fatal(err)
	}
	partPath := mgr.Active().Path
	partBranch := mgr.Active().Branch
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}

	// 2a. 已归档会话 + 非托管分支（用户在 Worktree 内切到自建分支 user-topic 并提交）：
	// /exit 必须静默保留目录与分支、提示显示实际检出分支、JSONL 保持 enter 且附带完整 --resume <id>，绝不删除 user-topic。
	runGit(partPath, "switch", "-c", "user-topic")
	runGit(partPath, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "--allow-empty", "-m", "topic")
	topicHint := coord.Shutdown(ctx)
	if !strings.Contains(topicHint, "已保留 Worktree partial-exit") || !strings.Contains(topicHint, "分支: user-topic") {
		t.Fatalf("非托管分支脏退应静默保留并显示实际检出分支，实际: %q", topicHint)
	}
	if !strings.Contains(topicHint, "eicode --resume "+archSess.ID) {
		t.Fatalf("已归档会话的保留提示应附带完整会话 ID，实际: %q", topicHint)
	}
	if aw := archSess.ActiveWorktree(); aw == nil || aw.Name != "partial-exit" {
		t.Fatalf("保留时会话应保持 enter 记录以便 --resume 续聊，实际: %+v", aw)
	}
	if _, err := os.Stat(partPath); err != nil {
		t.Fatalf("非托管分支下 /exit 绝不能删除目录: %v", err)
	}
	if tools.Cwd() != repo {
		t.Fatalf("/exit 后运行时应切回主仓库，got %s", tools.Cwd())
	}
	if out, _ := exec.Command("git", "-C", repo, "branch", "--list", "user-topic").Output(); !strings.Contains(string(out), "user-topic") {
		t.Fatalf("user-topic 分支必须保留，实际 branch --list: %q", out)
	}
	if out, _ := exec.Command("git", "-C", repo, "branch", "--list", partBranch).Output(); !strings.Contains(string(out), partBranch) {
		t.Fatalf("托管分支 %s 必须保留，实际 branch --list: %q", partBranch, out)
	}

	// 2b. detached HEAD（含独有提交）下 /exit 同样静默保留，提示显示 detached HEAD，目录与提交均不丢失。
	if _, err := coord.EnterStartup(ctx, "partial-exit"); err != nil {
		t.Fatalf("重新进入保留的 Worktree 失败: %v", err)
	}
	runGit(partPath, "checkout", "--detach")
	runGit(partPath, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "--allow-empty", "-m", "orphan")
	orphanHead, _ := exec.Command("git", "-C", partPath, "rev-parse", "HEAD").Output()
	detachedHint := coord.Shutdown(ctx)
	if !strings.Contains(detachedHint, "已保留 Worktree partial-exit") || !strings.Contains(detachedHint, "detached HEAD") {
		t.Fatalf("detached HEAD 下 /exit 应静默保留并显示 detached HEAD，实际: %q", detachedHint)
	}
	if _, err := os.Stat(partPath); err != nil {
		t.Fatalf("detached HEAD 下 /exit 绝不能删除目录: %v", err)
	}
	if head, _ := exec.Command("git", "-C", partPath, "rev-parse", "HEAD").Output(); string(head) != string(orphanHead) {
		t.Fatalf("detached HEAD 独有提交必须保留: got %q want %q", head, orphanHead)
	}
	if tools.Cwd() != repo {
		t.Fatalf("/exit 后运行时应切回主仓库，got %s", tools.Cwd())
	}
}

// exitInternalLocked 的 mustVerify=true 且快照为空时必须拒绝（不得退化为无校验强删）；
// mustVerify=false 才允许无快照退出（Shutdown 等无卡路径）。
func TestExitInternalMustVerifyRejectsEmptySnapshot(t *testing.T) {
	repo := initTestGitRepo(t)
	ctx := context.Background()
	sess, err := store.Open(repo, "noop", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	tools := tool.NewRegistry(repo)
	mgr, err := worktree.NewManager(ctx, repo, "", func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	coord := newWorktreeCoord(mgr, repo, "m", tools, nil, nil, nil, nil, nil, sess)
	defer coord.Shutdown(ctx)
	if _, _, err := coord.Enter("empty-snapshot"); err != nil {
		t.Fatal(err)
	}
	wtPath := mgr.Active().Path

	coord.opMu.Lock()
	_, err = coord.exitInternalLocked(ctx, sess, tui.WorktreeActionForceRemove, true, true, "", "")
	coord.opMu.Unlock()
	if !errors.Is(err, tui.ErrWorktreeTargetChanged) {
		t.Fatalf("mustVerify 且快照为空必须返回 ErrWorktreeTargetChanged，实际: %v", err)
	}
	if _, statErr := os.Stat(wtPath); statErr != nil {
		t.Fatalf("拒绝时目录不得删除: %v", statErr)
	}
	if mgr.Active() == nil {
		t.Fatal("拒绝时应仍在 Worktree 中")
	}

	// mustVerify=false 的无卡路径（Shutdown）允许无快照执行
	coord.opMu.Lock()
	_, err = coord.exitInternalLocked(ctx, sess, tui.WorktreeActionKeep, true, false, "", "")
	coord.opMu.Unlock()
	if err != nil {
		t.Fatalf("mustVerify=false 无快照 keep 应成功: %v", err)
	}
}

// 工具 exit_worktree：d 与 y 之间目标漂移时，协调层必须在 ErrTargetChanged 后刷新快照并再次弹卡，
// 用新卡确认的快照执行，而不是直接返回错误。
func TestWorktreeToolExitReconfirmsOnTargetDrift(t *testing.T) {
	repo := initTestGitRepo(t)
	ctx := context.Background()
	sess, err := store.Open(repo, "noop", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	tools := tool.NewRegistry(repo)
	mgr, err := worktree.NewManager(ctx, repo, "", func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	coord := newWorktreeCoord(mgr, repo, "m", tools, nil, nil, nil, nil, nil, sess)
	defer coord.Shutdown(ctx)
	if err := coord.registerWorktreeTools(tools); err != nil {
		t.Fatal(err)
	}
	if _, _, err := coord.Enter("tool-drift"); err != nil {
		t.Fatal(err)
	}
	wtPath := mgr.Active().Path
	branch := mgr.Active().Branch
	// 让状态为"有改动"以强制走确认卡
	if err := os.WriteFile(filepath.Join(wtPath, "dirty.txt"), []byte("d\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var prompts int
	var seenHeads []string
	coord.SetPromptExit(func(_ context.Context, name, br, head, path string, st tui.WorktreeStatus) tui.WorktreeExitAction {
		prompts++
		seenHeads = append(seenHeads, head)
		if prompts == 1 {
			// 第一次弹卡后、协调层执行前：在 Worktree 内落地一个新提交，使旧快照失效
			if err := os.WriteFile(filepath.Join(wtPath, "late.txt"), []byte("l\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("git", "-C", wtPath, "add", "late.txt", "dirty.txt")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git add: %v\n%s", err, out)
			}
			cmd = exec.Command("git", "-C", wtPath, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-m", "late")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git commit: %v\n%s", err, out)
			}
			return tui.WorktreeActionForceRemove // 用户按 d+y，但协调层执行时会发现快照已漂移
		}
		return tui.WorktreeActionKeep // 第二次用新快照弹卡，用户改选保留
	})
	res := tools.Execute(ctx, "exit_worktree", json.RawMessage(`{"action":"remove"}`))
	if res.IsError {
		t.Fatalf("目标漂移后应重新弹卡而非报错，实际: %+v", res)
	}
	if prompts < 2 {
		t.Fatalf("目标漂移后应至少重新弹卡一次，实际 prompts=%d", prompts)
	}
	if len(seenHeads) < 2 || seenHeads[0] == seenHeads[1] {
		t.Fatalf("第二次弹卡应携带刷新后的新 HEAD，实际 heads=%v", seenHeads)
	}
	if _, statErr := os.Stat(wtPath); statErr != nil {
		t.Fatalf("第二次用户选 keep，目录应保留: %v", statErr)
	}
	if mgr.Active() != nil {
		t.Fatalf("keep 后应离开 Worktree，实际 active=%+v", mgr.Active())
	}
	if !branchExists(ctx, repo, branch) {
		t.Fatal("keep 后分支必须保留")
	}
	if !strings.Contains(res.Content, "keep") && !strings.Contains(res.Content, branch) {
		t.Fatalf("工具结果应说明保留结果，实际: %q", res.Content)
	}
}

func branchExists(ctx context.Context, repo, branch string) bool {
	out, err := exec.Command("git", "-C", repo, "branch", "--list", branch).Output()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), branch)
}

func TestWorktreeCoordInspectLockedAndVerifiedRemove(t *testing.T) {
	repo := initTestGitRepo(t)
	ctx := context.Background()

	newCoord := func() *worktreeCoord {
		t.Helper()
		sess, err := store.Open(repo, "noop", "m")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { sess.Close() })
		mgr, err := worktree.NewManager(ctx, repo, "", func() bool { return true })
		if err != nil {
			t.Fatal(err)
		}
		return newWorktreeCoord(mgr, repo, "m", tool.NewRegistry(repo), nil, nil, nil, nil, nil, sess)
	}

	coord1 := newCoord()
	coord2 := newCoord()
	defer coord1.Shutdown(ctx)
	defer coord2.Shutdown(ctx)

	if _, _, err := coord1.Enter("shared-wt"); err != nil {
		t.Fatal(err)
	}
	wtPath := coord1.Active().Path
	if err := os.WriteFile(filepath.Join(wtPath, "wip.txt"), []byte("wip\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// coord1 占用中：coord2.Inspect 必须在弹确认卡前直接拒绝
	if _, err := coord2.Inspect("shared-wt"); err == nil || !strings.Contains(err.Error(), "正被其他进程占用") {
		t.Fatalf("Inspect on locked worktree = %v, want cross-process lock error", err)
	}

	// coord1 保留退出后，在目录里切换到 custom-branch 并提交
	if _, _, err := coord1.exitUnverified(tui.WorktreeActionKeep); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=tester",
			"GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=tester",
			"GIT_COMMITTER_EMAIL=tester@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit(wtPath, "checkout", "-b", "custom-branch")
	runGit(wtPath, "add", "wip.txt")
	runGit(wtPath, "commit", "-m", "work on custom-branch")

	target, err := coord2.Inspect("shared-wt")
	if err != nil {
		t.Fatalf("Inspect after release error: %v", err)
	}
	if target.Branch != "custom-branch" || target.Head == "" {
		t.Fatalf("coord2.Inspect target = %+v, want Branch=custom-branch with non-empty Head", target)
	}
	if !target.Status.HasChanges() {
		t.Fatalf("expected HasChanges=true, got %+v", target.Status)
	}

	// 用旧分支名调用 Remove 必须返回 tui.ErrWorktreeTargetChanged，不删除目录与分支
	if _, _, err := coord2.Remove("shared-wt", "eicode/shared-wt", target.Head, tui.WorktreeActionForceRemove); !errors.Is(err, tui.ErrWorktreeTargetChanged) {
		t.Fatalf("Remove with stale expectedBranch = %v, want ErrWorktreeTargetChanged", err)
	}
	if _, err := os.Stat(wtPath); err != nil {
		t.Fatalf("target mismatch must keep directory: %v", err)
	}

	// 同一分支新增第 2 个提交后，用旧 HEAD 调用 Remove 必须返回 tui.ErrWorktreeTargetChanged 并保留新提交
	if err := os.WriteFile(filepath.Join(wtPath, "wip2.txt"), []byte("wip2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(wtPath, "add", "wip2.txt")
	runGit(wtPath, "commit", "-m", "second work on custom-branch")
	if _, _, err := coord2.Remove("shared-wt", target.Branch, target.Head, tui.WorktreeActionForceRemove); !errors.Is(err, tui.ErrWorktreeTargetChanged) {
		t.Fatalf("Remove with stale Head on same branch = %v, want ErrWorktreeTargetChanged", err)
	}
	if _, err := os.Stat(wtPath); err != nil {
		t.Fatalf("same-branch new-commit mismatch must keep directory: %v", err)
	}

	// 重新核验获取最新 HEAD 后执行 Remove 成功
	target2, err := coord2.Inspect("shared-wt")
	if err != nil {
		t.Fatalf("Inspect after second commit error: %v", err)
	}
	if target2.Branch != "custom-branch" || target2.Head == "" || target2.Head == target.Head {
		t.Fatalf("target2 = %+v, want custom-branch with new Head != %q", target2, target.Head)
	}
	if _, _, err := coord2.Remove("shared-wt", target2.Branch, target2.Head, tui.WorktreeActionForceRemove); err != nil {
		t.Fatalf("Remove with verified branch+head error: %v", err)
	}
	if _, err := os.Stat(wtPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("verified Remove should delete directory: %v", err)
	}
}

// /wt remove 核验后、删目录后被其他 Git 进程推进分支：协调器必须按部分成功处理，
// 返回明确提示（目录已删、分支已保留）而不是笼统报错。
func TestWorktreeCoordRemoveBranchMovedIsPartialSuccess(t *testing.T) {
	repo := initTestGitRepo(t)
	ctx := context.Background()
	sess, err := store.Open(repo, "noop", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	tools := tool.NewRegistry(repo)
	mgr, err := worktree.NewManager(ctx, repo, "", func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	coord := newWorktreeCoord(mgr, repo, "m", tools, nil, nil, nil, nil, nil, sess)
	defer coord.Shutdown(ctx)

	if _, _, err := coord.Enter("moved-by-other"); err != nil {
		t.Fatal(err)
	}
	branch := mgr.Active().Branch
	if _, err := mgr.Exit(ctx, worktree.CleanupKept, false); err != nil {
		t.Fatal(err)
	}
	target, err := mgr.InspectTarget(ctx, "moved-by-other")
	if err != nil {
		t.Fatal(err)
	}
	// 删目录后、删分支前：外部进程向同一分支推进一个新提交（通过另一个 Worktree 持有该分支制造真实竞态）
	runExtGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	// Git 不允许多处检出同一分支：外部 Worktree 先 detached 检出同一提交，待托管目录删除释放分支后再检出并推进。
	tmpOther := filepath.Join(t.TempDir(), "other")
	runExtGit(repo, "worktree", "add", "-q", "--detach", tmpOther, target.Head)
	defer runExtGit(repo, "worktree", "remove", "--force", tmpOther)
	mgr.SetRemoveAfterDirHookForTest(func(string) {
		runExtGit(tmpOther, "checkout", "-q", branch)
		if err := os.WriteFile(filepath.Join(tmpOther, "concurrent.txt"), []byte("c\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runExtGit(tmpOther, "add", "concurrent.txt")
		runExtGit(tmpOther, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-m", "concurrent")
	})
	_, status, err := coord.Remove("moved-by-other", target.Branch, target.Head, tui.WorktreeActionForceRemove)
	mgr.SetRemoveAfterDirHookForTest(nil)
	if err != nil {
		t.Fatalf("分支被推进时应按部分成功处理而非报错，实际: %v", err)
	}
	if !strings.Contains(status, "已删除 Worktree moved-by-other 目录") || !strings.Contains(status, "已保留") || !strings.Contains(status, branch) {
		t.Fatalf("提示应明确说明目录已删、分支 %s 已保留，实际: %q", branch, status)
	}
	wtPath, _ := worktree.ManagedPath(repo, "moved-by-other")
	if _, err := os.Stat(wtPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("目录应已删除: %v", err)
	}
	if out, _ := exec.Command("git", "-C", repo, "branch", "--list", branch).Output(); !strings.Contains(string(out), branch) {
		t.Fatalf("被推进的分支必须保留，实际 branch --list: %q", out)
	}
}

func TestRollbackEnteredPreservesReusedBranch(t *testing.T) {
	repo := initTestGitRepo(t)
	ctx := context.Background()

	sess, err := store.Open(repo, "noop", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	tools := tool.NewRegistry(repo)
	mgr, err := worktree.NewManager(ctx, repo, "", func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	coord := newWorktreeCoord(mgr, repo, "m", tools, nil, nil, nil, nil, nil, sess)
	defer coord.Shutdown(ctx)

	// 1. 先创建并保留分支（删目录、留分支 eicode/preexist），且分支位于 main 同提交
	if _, _, err := coord.Enter("preexist"); err != nil {
		t.Fatal(err)
	}
	branch := coord.Active().Branch
	if _, _, err := coord.exitUnverified(tui.WorktreeActionBranchKept); err != nil {
		t.Fatal(err)
	}

	// 2. 配置耗时 post_create，在重入该既有分支期间取消 ctx 触发 rollbackEnteredLocked
	readyFile := filepath.Join(t.TempDir(), "reenter-ready")
	if err := os.MkdirAll(filepath.Join(repo, ".eicode"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgYAML := "post_create:\n  - cmd: \"touch '" + readyFile + "' && sleep 5\"\n"
	if err := os.WriteFile(filepath.Join(repo, ".eicode", "worktree.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	enterCtx, cancelEnter := context.WithCancel(ctx)
	enterDone := make(chan error, 1)
	go func() {
		_, err := coord.enterInternal(enterCtx, "preexist", "tool", true)
		enterDone <- err
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			cancelEnter()
			t.Fatal("等待 post_create 就绪超时")
		}
		time.Sleep(15 * time.Millisecond)
	}
	cancelEnter()

	if err := <-enterDone; err == nil {
		t.Fatal("取消重入应返回错误并触发回滚")
	}
	if mgr.Active() != nil {
		t.Fatalf("回滚后 Active 必须为空: %+v", mgr.Active())
	}
	if _, err := os.Stat(filepath.Join(repo, ".eicode", "worktrees", "preexist")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("本次新建的 Worktree 目录应已回滚删除: %v", err)
	}
	// 既有分支 eicode/preexist 必须完好保留，绝不能被误删
	cmd := exec.Command("git", "-C", repo, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	if err := cmd.Run(); err != nil {
		t.Fatalf("回滚取消重入绝不能删除原本就存在的分支 %s: %v", branch, err)
	}
}

func TestRestoreSameActiveNameFallsBackWhenDeletedExternally(t *testing.T) {
	repo := initTestGitRepo(t)
	ctx := context.Background()

	sess1, err := store.Open(repo, "noop", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer sess1.Close()
	if err := sess1.AppendTurn(store.Turn{
		User: "u1",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "u1"}}},
			{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "a1"}}},
		},
		End: "done",
	}); err != nil {
		t.Fatal(err)
	}

	tools := tool.NewRegistry(repo)
	eng, err := perm.New(repo, perm.Paths{})
	if err != nil {
		t.Fatal(err)
	}
	ag := agent.New(noopTestProvider{}, tools, eng)
	mgr, err := worktree.NewManager(ctx, repo, "", func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	coord := newWorktreeCoord(mgr, repo, "m", tools, eng, nil, nil, nil, ag, sess1)
	defer coord.Shutdown(ctx)

	if _, _, err := coord.Enter("same-wt"); err != nil {
		t.Fatal(err)
	}
	wtPath := mgr.Active().Path

	// 外部删除该 Worktree 目录并 prune，随后再切到指向同名 Worktree 的已归档会话
	if err := os.RemoveAll(wtPath); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", repo, "worktree", "prune").CombinedOutput(); err != nil {
		t.Fatalf("git worktree prune: %v\n%s", err, out)
	}

	sessID := sess1.ID
	_ = sess1.Close()
	reopened, err := store.OpenByID(repo, sessID, "noop", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()

	notice := coord.OnSessionSwitch(reopened)
	if !strings.Contains(notice, "已不存在") {
		t.Fatalf("同名 Worktree 被外部删除后切换应回报缺失并回退主仓库，实际 notice=%q", notice)
	}
	if mgr.Active() != nil || tools.Cwd() != repo {
		t.Fatalf("缺失回退后应释放锁并切回主仓库: active=%+v cwd=%s", mgr.Active(), tools.Cwd())
	}
	reminders := drainAgentReminders(t, ag)
	if !strings.Contains(reminders, "missing") {
		t.Fatalf("缺失回退应向模型入队 exited(missing) 提醒，实际: %q", reminders)
	}

	// 恢复回退后执行 /new：新草稿必须继承协调器确认仍活跃的 Worktree（此时为空），
	// 绝不能把旧归档里已删除的恢复目标当作 worktree: enter 写进新归档。
	// 与 TUI 一致：NewDraft 原地重置同一个 Session 对象（NewDraft 会继承旧会话的活跃 Worktree 状态）。
	if err := reopened.NewDraft("noop", "m"); err != nil {
		t.Fatal(err)
	}
	if aw := reopened.ActiveWorktree(); aw == nil || aw.Name != "same-wt" {
		t.Fatalf("前置条件：NewDraft 应先继承旧会话记录的 Worktree 状态，实际: %+v", aw)
	}
	var switched *store.Session
	coord.OnNewSession(func() {
		switched = reopened
	})
	if switched == nil {
		t.Fatal("OnNewSession 应执行 reset 回调")
	}
	if aw := reopened.ActiveWorktree(); aw != nil {
		t.Fatalf("/new 新草稿不得继承已失效的 Worktree，实际: %+v", aw)
	}
	if err := reopened.StartFirstPrompt("new session after fallback"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(reopened.Archive())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "\"type\":\"worktree\"") || strings.Contains(string(raw), "same-wt") {
		t.Fatalf("/new 新归档不得写入失效 Worktree 的 enter 记录，实际 JSONL:\n%s", raw)
	}
}

func TestOnNewSessionSerializesWithInFlightExitAndClearsNotices(t *testing.T) {
	repo := initTestGitRepo(t)
	ctx := context.Background()

	sess, err := store.Open(repo, "noop", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if err := sess.AppendTurn(store.Turn{
		User: "u1",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "u1"}}},
			{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "a1"}}},
		},
		End: "done",
	}); err != nil {
		t.Fatal(err)
	}
	oldID := sess.ID

	tools := tool.NewRegistry(repo)
	eng, err := perm.New(repo, perm.Paths{})
	if err != nil {
		t.Fatal(err)
	}
	ag := agent.New(noopTestProvider{}, tools, eng)
	mgr, err := worktree.NewManager(ctx, repo, "", func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	coord := newWorktreeCoord(mgr, repo, "m", tools, eng, nil, nil, nil, ag, sess)
	defer coord.Shutdown(ctx)

	if _, _, err := coord.Enter("new-race"); err != nil {
		t.Fatal(err)
	}
	_ = drainAgentReminders(t, ag)

	// 模拟已持 opMu 的在途 exit_worktree，并发触发 /new (OnNewSession)
	locked := make(chan struct{})
	exitDone := make(chan error, 1)
	go func() {
		coord.opMu.Lock()
		defer coord.opMu.Unlock()
		close(locked)
		time.Sleep(60 * time.Millisecond)
		_, err := coord.exitInternalLocked(ctx, sess, tui.WorktreeActionRemoveClean, true, false, "", "")
		exitDone <- err
	}()
	<-locked

	newDone := make(chan struct{})
	go func() {
		coord.OnNewSession(func() {
			if err := sess.NewDraft("noop", "m"); err != nil {
				t.Errorf("NewDraft failed: %v", err)
			}
		})
		close(newDone)
	}()

	if err := <-exitDone; err != nil {
		t.Fatalf("在途 exitInternalLocked 应完成退出: %v", err)
	}
	<-newDone

	// 1. 旧归档必须在 NewDraft 关闭文件前收到 exit 记录
	reopenedOld, err := store.OpenByID(repo, oldID, "noop", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer reopenedOld.Close()
	if reopenedOld.ActiveWorktree() != nil {
		t.Fatalf("旧归档应已落盘 worktree exit，实际仍停留在: %+v", reopenedOld.ActiveWorktree())
	}
	// 2. 新草稿绝不能继承已删除的 Worktree
	if sess.ActiveWorktree() != nil {
		t.Fatalf("新草稿不应继承已删除的 Worktree: %+v", sess.ActiveWorktree())
	}
	// 3. 新草稿绝不能收到旧会话的退出提醒
	if reminders := drainAgentReminders(t, ag); reminders != "" {
		t.Fatalf("OnNewSession 后不应残留旧会话退出提醒，实际: %q", reminders)
	}
}

func TestOnSessionSwitchClearsStaleExitNoticeFromInFlightExit(t *testing.T) {
	repo := initTestGitRepo(t)
	ctx := context.Background()

	sess1, err := store.Open(repo, "noop", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer sess1.Close()
	sess2, err := store.Open(repo, "noop", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer sess2.Close()

	if err := sess1.AppendTurn(store.Turn{
		User: "s1",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "s1"}}},
			{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "ok1"}}},
		},
		End: "done",
	}); err != nil {
		t.Fatal(err)
	}
	if err := sess2.AppendTurn(store.Turn{
		User: "s2",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "s2"}}},
			{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "ok2"}}},
		},
		End: "done",
	}); err != nil {
		t.Fatal(err)
	}

	tools := tool.NewRegistry(repo)
	eng, err := perm.New(repo, perm.Paths{})
	if err != nil {
		t.Fatal(err)
	}
	ag := agent.New(noopTestProvider{}, tools, eng)
	mgr, err := worktree.NewManager(ctx, repo, "", func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	coord := newWorktreeCoord(mgr, repo, "m", tools, eng, nil, nil, nil, ag, sess1)
	defer coord.Shutdown(ctx)

	if _, _, err := coord.Enter("notice-race"); err != nil {
		t.Fatal(err)
	}
	_ = drainAgentReminders(t, ag)

	// 模拟已持 opMu 的在途 exit_worktree 结束时，/resume (OnSessionSwitch) 已经切向 sess2 并在等 opMu
	locked := make(chan struct{})
	exitDone := make(chan error, 1)
	go func() {
		coord.opMu.Lock()
		defer coord.opMu.Unlock()
		close(locked)
		time.Sleep(60 * time.Millisecond)
		_, err := coord.exitInternalLocked(ctx, sess1, tui.WorktreeActionRemoveClean, true, false, "", "")
		exitDone <- err
	}()
	<-locked

	switchDone := make(chan struct{})
	go func() {
		coord.OnSessionSwitch(sess2)
		close(switchDone)
	}()

	if err := <-exitDone; err != nil {
		t.Fatalf("在途 exitInternalLocked 失败: %v", err)
	}
	<-switchDone

	// 切到 sess2 后，旧会话 sess1 的 exit 提醒绝不能注入给 sess2
	if reminders := drainAgentReminders(t, ag); strings.Contains(reminders, "notice-race") {
		t.Fatalf("旧会话 exit_worktree 提醒泄漏到了新会话 sess2: %q", reminders)
	}
}

func TestShutdownArchivedDirtyHintIncludesSessionID(t *testing.T) {
	repo := initTestGitRepo(t)
	ctx := context.Background()

	// 创建较早的归档会话 olderSess（关联脏 Worktree），再创建较新的归档会话 newerSess
	olderSess, err := store.Open(repo, "noop", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer olderSess.Close()
	if err := olderSess.AppendTurn(store.Turn{
		User: "older",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "older"}}},
			{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "ok"}}},
		},
		End: "done",
	}); err != nil {
		t.Fatal(err)
	}

	tools := tool.NewRegistry(repo)
	mgr, err := worktree.NewManager(ctx, repo, "", func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	coord := newWorktreeCoord(mgr, repo, "m", tools, nil, nil, nil, nil, nil, olderSess)
	if _, _, err := coord.Enter("older-dirty"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mgr.Active().Path, "wip.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	hint := coord.Shutdown(ctx)
	wantCmd := "eicode --resume " + olderSess.ID
	if !strings.Contains(hint, wantCmd) {
		t.Fatalf("已归档会话脏退出提示应携带完整会话 ID (%q)，实际: %q", wantCmd, hint)
	}
}

// 从主仓库归档进入 Worktree 后、下一轮前执行 /new（清空待投递提醒），再 /resume 回原归档：
// 即使协调器仍持有同名 Worktree，只要目标会话已有历史，恢复成功后就必须重新入队进入提醒，
// 确保模型下一次请求能看见当前 Worktree 路径，而不是仅依赖主仓库 <env>。
func TestRestoreSameActiveWorktreeRequeuesEnteredNoticeAfterNew(t *testing.T) {
	repo := initTestGitRepo(t)
	ctx := context.Background()

	sess, err := store.Open(repo, "noop", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if err := sess.AppendTurn(store.Turn{
		User: "main turn",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "main turn"}}},
			{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "ok"}}},
		},
		End: "done",
	}); err != nil {
		t.Fatal(err)
	}

	tools := tool.NewRegistry(repo)
	eng, err := perm.New(repo, perm.Paths{})
	if err != nil {
		t.Fatal(err)
	}
	ag := agent.New(noopTestProvider{}, tools, eng)
	mgr, err := worktree.NewManager(ctx, repo, "", func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	coord := newWorktreeCoord(mgr, repo, "m", tools, eng, nil, nil, nil, ag, sess)
	defer coord.Shutdown(ctx)

	if _, _, err := coord.Enter("requeue-wt"); err != nil {
		t.Fatal(err)
	}
	wtPath := mgr.Active().Path

	// 原归档 ID 必须在 /new 之前保存：NewDraft 会关闭旧句柄并重置会话状态。
	archivedID := sess.ID
	if archivedID == "" {
		t.Fatal("前置条件：原归档应已有会话 ID")
	}

	// /new：原地重置为新草稿，并经协调器提交边界清空待投递提醒（草稿继承当前活跃 Worktree）
	if err := sess.NewDraft("noop", "m"); err != nil {
		t.Fatal(err)
	}
	coord.OnNewSession(func() {})
	if rems := drainAgentReminders(t, ag); strings.Contains(rems, "requeue-wt") {
		t.Fatalf("/new 后待投递提醒应被清空，实际仍有: %q", rems)
	}

	// /resume 回原归档（仍记录 requeue-wt）：协调器已持有同名 Worktree，但恢复成功后必须重新入队进入提醒
	_ = sess.Close()
	reopened, err := store.OpenByID(repo, archivedID, "noop", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	// 同名 Worktree 内切换会话不产生 UI "已恢复" 提示（避免噪音），但绝不能因此跳过模型提醒。
	_ = coord.OnSessionSwitch(reopened)
	if mgr.Active() == nil || mgr.Active().Path != wtPath {
		t.Fatalf("恢复后应仍在原 Worktree，实际: %+v", mgr.Active())
	}
	rems := drainAgentReminders(t, ag)
	if !strings.Contains(rems, "requeue-wt") || !strings.Contains(rems, wtPath) {
		t.Fatalf("同名 Worktree 恢复后必须重新入队含当前路径的进入提醒，实际: %q", rems)
	}
}

func drainAgentReminders(t *testing.T, ag *agent.Agent) string {
	t.Helper()
	hist := []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "check"}}}}
	var doneEv agent.Event
	for ev := range ag.Run(context.Background(), hist, agent.RunOpts{}) {
		if ev.Kind == agent.EventTurnDone {
			doneEv = ev
		}
	}
	var out []string
	for _, m := range doneEv.Turn {
		if m.Origin == llm.OriginReminder {
			for _, b := range m.Blocks {
				out = append(out, b.Text)
			}
		}
	}
	return strings.Join(out, "\n")
}



