package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"eicode/internal/agent"
	"eicode/internal/llm"
	"eicode/internal/skill"
	"eicode/internal/subagent"
	"eicode/internal/tool"
)

func tuiTaskFixture(t *testing.T, active bool) (*ChatApp, *captureProvider, *subagent.Manager) {
	t.Helper()
	c := newSessionTestApp(t)
	p := &captureProvider{requests: make(chan llm.Request, 2)}
	c.agent = agent.New(p, tool.NewRegistry(c.session.Cwd), nil)
	manager := subagent.New("", time.Hour)
	c.agent.SetSubagents(manager, nil)
	t.Cleanup(manager.Close)
	if active {
		c.sendUser("original user prompt")
		awaitTurnPreparation(t, c)
		waitReq(t, p)
		drainTurn(t, c)
	}
	return c, p, manager
}

func tuiStartTask(t *testing.T, manager *subagent.Manager, session string, background bool,
	work func(context.Context, *subagent.Task) subagent.Result) *subagent.Task {
	t.Helper()
	task, err := manager.Start(context.Background(), subagent.Options{
		Session: session, Background: background, Label: "inspect", Role: "explore",
	}, work)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func tuiWaitWake(t *testing.T, c *ChatApp, manager *subagent.Manager) {
	t.Helper()
	select {
	case <-manager.Notifications():
		c.tasks.ready = true
		c.deliverTaskNotices()
	case <-time.After(2 * time.Second):
		t.Fatal("did not receive a task completion signal")
	}
}

func TestTUITasksRegistryAndSessionScope(t *testing.T) {
	c, p, manager := tuiTaskFixture(t, true)
	c.command("/help tasks")
	if !strings.Contains(lastNotice(c), tasksUsage) {
		t.Fatalf("task command missing from help: %q", lastNotice(c))
	}
	started := make(chan struct{})
	local := tuiStartTask(t, manager, c.session.ID, true, func(ctx context.Context, _ *subagent.Task) subagent.Result {
		close(started)
		<-ctx.Done()
		return subagent.Result{Text: "partially completed"}
	})
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("task never started")
	}
	other := tuiStartTask(t, manager, "other-session", true, func(ctx context.Context, _ *subagent.Task) subagent.Result {
		<-ctx.Done()
		return subagent.Result{}
	})
	userDir := t.TempDir()
	dir := filepath.Join(userDir, "tasks")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: tasks\ndescription: colliding skill\n---\nSkill body\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	catalog := skill.New(userDir, func(string) bool { return true }, nil)
	if err := catalog.Scan(""); err != nil {
		t.Fatal(err)
	}
	c.SetSkills(catalog, nil)
	if c.skillAliases["tasks"] != "skill_tasks" {
		t.Fatalf("colliding skill should receive a fallback alias: %v", c.skillAliases)
	}
	c.command("/tasks")
	if notice := lastNotice(c); !strings.Contains(notice, local.ID) || strings.Contains(notice, other.ID) {
		t.Fatalf("list scoped incorrectly: %q", notice)
	}
	c.command("/tasks stop " + other.ID)
	if !strings.Contains(lastNotice(c), "没有可停止") {
		t.Fatalf("cannot stop another session's task: %q", lastNotice(c))
	}
	c.command("/tasks stop " + local.ID)
	tuiWaitWake(t, c, manager)
	waitReq(t, p)
	drainTurn(t, c)
	c.command("/tasks show " + local.ID)
	if notice := lastNotice(c); !strings.Contains(notice, "partially completed") || !strings.Contains(notice, "canceled") {
		t.Fatalf("missing cancelled task's partial result: %q", notice)
	}
}

func TestTUITaskCompletionAfterLastRequestStartsInternalTurn(t *testing.T) {
	c, p, manager := tuiTaskFixture(t, true)
	p.events = make(chan llm.Event, 1)
	c.sendUser("busy user turn")
	waitReq(t, p)
	tuiStartTask(t, manager, c.session.ID, true, func(context.Context, *subagent.Task) subagent.Result {
		return subagent.Result{Text: "child result", Messages: []llm.Message{{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "private transcript"}}}}}
	})
	tuiWaitWake(t, c, manager)
	if len(c.tasks.pending) != 1 || !c.tasks.pending[0].queued {
		t.Fatal("completion during a request should be queued for the next model boundary")
	}
	result := llm.Event{Kind: llm.EventDone, Stop: llm.StopEndTurn, Message: &llm.Message{Role: llm.RoleAssistant,
		Blocks: []llm.Block{{Kind: llm.BlockText, Text: "reply"}}}}
	p.events <- result
	close(p.events)
	drainTurn(t, c)

	p.events = make(chan llm.Event, 1)
	c.editor.InsertText("unsent draft")
	c.SetTurnObserver(func(string, int, string, string) { t.Error("automatic turn reached the user turn observer") })
	c.deliverTaskNotices()
	req := waitReq(t, p)
	var triggerCount, resultCount int
	for _, message := range req.History {
		if message.Origin == taskNoticeOrigin {
			triggerCount++
		}
		if strings.Contains(message.Text(), "child result") {
			resultCount++
		}
		if strings.Contains(message.Text(), "private transcript") || strings.Contains(message.Text(), "unsent draft") {
			t.Fatalf("unexpected message sent to the model: %+v", message)
		}
	}
	if triggerCount != 1 || resultCount != 1 || c.editor.Text() != "unsent draft" {
		t.Fatalf("automatic turn should deliver once and preserve the draft: trigger=%d result=%d draft=%q", triggerCount, resultCount, c.editor.Text())
	}
	for _, spec := range req.Tools {
		if spec.Name == "subagent" {
			t.Fatal("automatic request offered the delegation tool")
		}
	}
	p.events <- result
	close(p.events)
	drainTurn(t, c)
	archive, err := os.ReadFile(c.session.Archive())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(archive), taskNoticeOrigin) || !strings.Contains(string(archive), "child result") {
		t.Fatalf("completion origin or result was not saved: %s", archive)
	}
	if txt, ok := lastSentUserText(c); !ok || txt != "busy user turn" || !strings.Contains(lastNotice(c), taskTurnLabel) {
		t.Fatalf("automatic turn should show a notice, not a user bubble: user=%q notice=%q", txt, lastNotice(c))
	}
}

func TestTUITaskCompletionDefersManualCompactionAndDropsDraftCompletions(t *testing.T) {
	c, p, manager := tuiTaskFixture(t, true)
	c.turn, c.compacting = make(chan agent.Event), true
	tuiStartTask(t, manager, c.session.ID, true, func(context.Context, *subagent.Task) subagent.Result {
		return subagent.Result{Text: "held through compaction"}
	})
	tuiWaitWake(t, c, manager)
	if !c.tasks.ready || len(c.tasks.pending) != 0 {
		t.Fatal("manual compaction should leave notifications untouched")
	}
	c.onCompactDone(agent.Event{})
	c.deliverTaskNotices()
	req := waitReq(t, p)
	if m := req.History[len(req.History)-1]; m.Origin != taskNoticeOrigin || !strings.Contains(m.Text(), "held through compaction") {
		t.Fatalf("result should start an internal turn once compaction ends: %+v", m)
	}
	drainTurn(t, c)

	c.command("/new")
	tuiStartTask(t, manager, c.session.ID, true, func(context.Context, *subagent.Task) subagent.Result {
		return subagent.Result{Text: "must not create an archive"}
	})
	tuiWaitWake(t, c, manager)
	if c.busy() || c.session.Archive() != "" || !c.session.IsDraft() || len(c.chat.entries) != 0 {
		t.Fatalf("child completion changed an unstarted session: busy=%v archive=%q entries=%d", c.busy(), c.session.Archive(), len(c.chat.entries))
	}
}

func TestTUITaskDetachRespectsApprovalAndNewCancels(t *testing.T) {
	c, _, manager := tuiTaskFixture(t, true)
	local := tuiStartTask(t, manager, c.session.ID, false, func(ctx context.Context, _ *subagent.Task) subagent.Result {
		<-ctx.Done()
		return subagent.Result{}
	})
	c.turn = make(chan agent.Event)
	c.onEvent(agent.Event{Kind: agent.EventApprovalAsk, ApprovalID: "test-approval", ToolName: "child-tool"})
	if c.detachTask() || len(c.approvalQ) != 1 {
		t.Fatal("Escape cannot detach or consume an approval")
	}
	c.onEvent(agent.Event{Kind: agent.EventApprovalDone, ApprovalID: "test-approval", ApprovalChoice: "once"})
	if !c.detachTask() {
		t.Fatal("Escape should detach the current task")
	}
	c.finishStream()
	c.command("/new")
	select {
	case <-local.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("leaving the session did not cancel its detached child")
	}
	select {
	case <-manager.Notifications():
		t.Fatal("departed task emitted a completion notification")
	default:
	}
	if c.busy() || c.session.Archive() != "" {
		t.Fatal("completion from the departed session entered the new draft")
	}
}
