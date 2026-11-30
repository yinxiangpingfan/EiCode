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

// 与保存的环境快照一致时不补发。
func TestGitBaselineFromSnapshot(t *testing.T) {
	dir := initGitRepo(t)
	tools, _ := tool.Builtin(dir)
	fp := &fakeProvider{rounds: [][]llm.Event{
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "ok"})},
	}}
	ag := New(fp, tools, nil)
	hist := append([]llm.Message{envsnap.Gather(dir).Message()}, userMsg("一")...)
	done := lastEvent(t, ag.Run(context.Background(), hist, RunOpts{GitWatch: true}))
	if len(done.Turn) != 2 {
		t.Fatalf("与基线一致不应补发: %+v", done.Turn)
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
	cur, known := envsnap.ProbeGit(cwd)
	if !known {
		t.Fatal("fixture Git status unavailable")
	}
	want := prompts.Reminder(prompts.NoticeGitCurrent(prompts.GitStatus(cur.Repo, cur.Branch, cur.Head, cur.Dirty)))
	done := lastEvent(t, ag.Run(context.Background(), hist, RunOpts{GitWatch: true}))
	if len(done.History) != 4 || done.History[0].Text() != snapshot.Text() ||
		done.History[2].Origin != llm.OriginReminder || done.History[2].Text() != want {
		t.Fatalf("expected a Git status reminder after the user message: %+v", done.History)
	}
	ag.NewSession()
	done = lastEvent(t, ag.Run(context.Background(), append(done.History, userMsg("follow-up")...), RunOpts{GitWatch: true}))
	if len(done.Turn) != 2 {
		t.Fatalf("repeated the saved Git status: %+v", done.Turn)
	}
}

func TestGitStatusRestoresLatestReminder(t *testing.T) {
	cwd := initGitRepo(t)
	tools, _ := tool.Builtin(cwd)
	reply := doneMsg(llm.Block{Kind: llm.BlockText, Text: "ok"})
	cur, known := envsnap.ProbeGit(cwd)
	if !known {
		t.Fatal("fixture Git status unavailable")
	}
	status := prompts.GitStatus(cur.Repo, cur.Branch, cur.Head, cur.Dirty)
	snapshot := (envsnap.Snapshot{Cwd: cwd, GitUnknown: true}).Message()
	legacy := prompts.Reminder("The environment snapshot did not establish the git state of the working directory. The current status is: " + status + ". Re-check files with read/glob/grep before relying on remembered contents.")
	history := []llm.Message{snapshot, reminderMessage(legacy)}

	gitIn(t, cwd, "git commit --allow-empty -qm newer")
	newer, known := envsnap.ProbeGit(cwd)
	if !known || newer.Head == cur.Head {
		t.Fatal("expected a new commit")
	}
	fp := &fakeProvider{rounds: [][]llm.Event{{reply}, {reply}}}
	ag := New(fp, tools, nil)
	done := lastEvent(t, ag.Run(context.Background(), append(history, userMsg("after restart")...), RunOpts{GitWatch: true}))
	want := prompts.Reminder(prompts.NoticeGitChanged(prompts.GitStatus(newer.Repo, newer.Branch, newer.Head, newer.Dirty)))
	if len(done.Turn) != 3 || done.Turn[1].Text() != want || done.Turn[1].Origin != llm.OriginReminder {
		t.Fatalf("new Git state not reported after a saved resolution: %+v", done.Turn)
	}
	// Both reminders now exist. The most recent one wins after another restart.
	ag.NewSession()
	done = lastEvent(t, ag.Run(context.Background(), append(done.History, userMsg("same HEAD")...), RunOpts{GitWatch: true}))
	if len(done.Turn) != 2 {
		t.Fatalf("ignored latest Git state: %+v", done.Turn)
	}
}

func TestGitStatusRestoresAfterCompaction(t *testing.T) {
	cwd := initGitRepo(t)
	tools, _ := tool.Builtin(cwd)
	env := envsnap.Gather(cwd).Message()
	reply := doneMsg(llm.Block{Kind: llm.BlockText, Text: "ok"})
	fp := &fakeProvider{rounds: [][]llm.Event{{reply}}}
	// Compaction can replace the last Git reminder while retaining the snapshot.
	hist := append([]llm.Message{env, reminderMessage("summary without Git state")}, userMsg("after compact")...)
	done := lastEvent(t, New(fp, tools, nil).Run(context.Background(), hist, RunOpts{GitWatch: true, SyntheticPrefix: 2}))
	if len(done.Turn) != 3 || done.Turn[1].Text() != prompts.Reminder(prompts.NoticeGitCurrent(prompts.EnvGitStatus(env.Text()))) {
		t.Fatalf("expected current Git status after compaction: %+v", done.Turn)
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
