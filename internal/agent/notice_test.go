package agent

import (
	"context"
	"os/exec"
	"strings"
	"testing"

	"eicode/internal/envsnap"
	"eicode/internal/llm"
	"eicode/internal/perm"
	"eicode/internal/prompts"
	"eicode/internal/tool"
)

func gitIn(t *testing.T, dir string, script string) {
	t.Helper()
	if out, err := exec.Command("sh", "-c", "cd "+dir+" && "+script).CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", script, err, out)
	}
}

func initGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitIn(t, dir, "git init -q && git config user.email t@t && git config user.name t && echo hi > a.txt && git add a.txt && git commit -qm init")
	return dir
}

// Build 模式默认不注入任何补充消息(历史不被污染)。
func TestBuildModeNoNotices(t *testing.T) {
	cwd := t.TempDir()
	tools, _ := tool.Builtin(cwd)
	fp := &fakeProvider{rounds: [][]llm.Event{
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "好的"})},
	}}
	done := lastEvent(t, New(fp, tools, nil).Run(context.Background(), userMsg("hi"), RunOpts{}))
	if len(done.History) != 2 { // [user, assistant]
		t.Fatalf("Build 无注入,历史应 2 条: %d", len(done.History))
	}
}

// Plan 节奏:第 2 轮精简,第 6 轮重复完整;补充消息持久化且带标签。
func TestPlanCadenceInjection(t *testing.T) {
	cwd := t.TempDir()
	tools, _ := tool.Builtin(cwd)
	for _, tc := range []struct {
		turn int
		full bool
	}{
		{2, false}, {6, true},
	} {
		fp := &fakeProvider{rounds: [][]llm.Event{
			{doneMsg(llm.Block{Kind: llm.BlockText, Text: "ok"})},
		}}
		done := lastEvent(t, New(fp, tools, nil).Run(context.Background(), userMsg("hi"), RunOpts{Mode: perm.ModePlan, PlanTurns: tc.turn}))
		rem := done.History[1]
		if rem.Origin != llm.OriginReminder {
			t.Fatalf("第 %d 轮历史[1]应为提醒: %+v", tc.turn, rem)
		}
		if got := strings.Contains(rem.Text(), "Plan mode is still active"); got == tc.full {
			t.Fatalf("第 %d 轮注入(full=%v): %q", tc.turn, tc.full, rem.Text())
		}
	}
}

// git 变更补发:首次探测建基线不补发;变更后注入一条提醒,快照消息不动。
// 同一 Agent 实例跨轮复用(生产中 main 只建一个)。
func TestGitChangeNotice(t *testing.T) {
	dir := initGitRepo(t)
	tools, _ := tool.Builtin(dir)
	fp := &fakeProvider{rounds: [][]llm.Event{
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "ok一"})},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "ok二"})},
	}}
	ag := New(fp, tools, nil)

	// 第一次 Run:建基线,无 git 提醒
	done := lastEvent(t, ag.Run(context.Background(), userMsg("一"), RunOpts{GitWatch: true}))
	for _, m := range done.History {
		if m.Origin == llm.OriginReminder && strings.Contains(m.Text(), "git state") {
			t.Fatal("首次探测只建基线,不应补发")
		}
	}

	// 提交一个变更
	gitIn(t, dir, "echo x >> a.txt && git add a.txt && git commit -qm second")

	// 第二次 Run:应补发 git 变更提醒
	done = lastEvent(t, ag.Run(context.Background(), userMsg("二"), RunOpts{GitWatch: true}))
	found := false
	for _, m := range done.History {
		if m.Origin == llm.OriginReminder && strings.Contains(m.Text(), "git state of the working directory has changed") {
			found = true
		}
	}
	if !found {
		t.Fatalf("应补发 git 变更提醒: %+v", done.History)
	}
	// 变更后请求历史里带着提醒,且系统提示词不变
	if fp.lastReq.System != prompts.System() {
		t.Fatal("系统提示词应保持稳定")
	}
}

// 预置基线(新会话从快照初始化):与快照一致时不补发,变更后才补发。
func TestGitBaselineFromSnapshot(t *testing.T) {
	dir := initGitRepo(t)
	tools, _ := tool.Builtin(dir)
	before := envsnap.ProbeGit(dir)
	fp := &fakeProvider{rounds: [][]llm.Event{
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "ok"})},
	}}
	ag := New(fp, tools, nil)
	ag.SetGitBaseline(before)
	done := lastEvent(t, ag.Run(context.Background(), userMsg("一"), RunOpts{GitWatch: true}))
	for _, m := range done.History {
		if m.Origin == llm.OriginReminder && strings.Contains(m.Text(), "git state") {
			t.Fatal("与基线一致不应补发")
		}
	}
}

func TestUnknownGitSnapshotSendsMissingStatus(t *testing.T) {
	cwd := initGitRepo(t)
	tools, err := tool.Builtin(cwd)
	if err != nil {
		t.Fatal(err)
	}
	reply := doneMsg(llm.Block{Kind: llm.BlockText, Text: "ok"})
	fp := &fakeProvider{rounds: [][]llm.Event{{reply}, {reply}}}
	ag := New(fp, tools, nil)
	snapshot := (envsnap.Snapshot{Cwd: cwd, GitUnknown: true}).Message()
	hist := append([]llm.Message{snapshot}, userMsg("after restarting")...)
	done := lastEvent(t, ag.Run(context.Background(), hist, RunOpts{GitWatch: true}))
	if len(done.History) != 4 || done.History[0].Text() != snapshot.Text() ||
		done.History[2].Origin != llm.OriginReminder || !prompts.IsGitResolution(done.History[2].Text()) ||
		!strings.Contains(done.History[2].Text(), envsnap.ProbeGit(cwd).Head) {
		t.Fatalf("expected a Git status reminder after the user message: %+v", done.History)
	}
	// Reusing the restored history with a fresh baseline must not repeat the reminder.
	ag.NewSession()
	done = lastEvent(t, ag.Run(context.Background(), append(done.History, userMsg("follow-up")...), RunOpts{GitWatch: true}))
	for _, m := range done.Turn {
		if m.Origin == llm.OriginReminder && prompts.IsGitResolution(m.Text()) {
			t.Fatal("repeated the saved Git resolution")
		}
	}
}

// CacheKey 透传到每个请求。
func TestCacheKeyPassthrough(t *testing.T) {
	cwd := t.TempDir()
	tools, _ := tool.Builtin(cwd)
	fp := &fakeProvider{rounds: [][]llm.Event{
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "ok"})},
	}}
	lastEvent(t, New(fp, tools, nil).Run(context.Background(), userMsg("hi"), RunOpts{CacheKey: "sess-42"}))
	if fp.lastReq.CacheKey != "sess-42" {
		t.Fatalf("CacheKey 应透传: %q", fp.lastReq.CacheKey)
	}
}

// 环境快照作为历史首条:agent 原样携带,不改动。
func TestEnvSnapshotCarried(t *testing.T) {
	cwd := t.TempDir()
	tools, _ := tool.Builtin(cwd)
	envMsg := llm.Message{Role: llm.RoleUser, Origin: llm.OriginEnv,
		Blocks: []llm.Block{{Kind: llm.BlockText, Text: "<env>\nWorking directory: " + cwd + "\n</env>"}}}
	fp := &fakeProvider{rounds: [][]llm.Event{
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "ok"})},
	}}
	hist := append([]llm.Message{envMsg}, userMsg("hi")...)
	done := lastEvent(t, New(fp, tools, nil).Run(context.Background(), hist, RunOpts{}))
	if done.History[0].Origin != llm.OriginEnv || done.History[0].Text() != envMsg.Text() {
		t.Fatalf("env 快照应原样保留在首位: %+v", done.History[0])
	}
	if fp.lastReq.History[0].Origin != llm.OriginEnv {
		t.Fatal("请求历史应携带 env 快照")
	}
}
