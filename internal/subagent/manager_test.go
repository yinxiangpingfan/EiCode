package subagent

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"eicode/internal/llm"
)

func startTask(t *testing.T, m *Manager, ctx context.Context, opts Options, work func(context.Context, *Task) Result) *Task {
	t.Helper()
	task, err := m.Start(ctx, opts, work)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func waitTask(t *testing.T, task *Task) Result {
	t.Helper()
	select {
	case <-task.Done():
		return task.Result()
	case <-time.After(5 * time.Second):
		t.Fatalf("task %s did not finish", task.ID)
		return Result{}
	}
}

func waitForCancellation(ctx context.Context, _ *Task) Result {
	<-ctx.Done()
	return Result{Status: "completed", Text: "partial progress", Usage: llm.Usage{OutputTokens: 2}}
}

func TestForegroundBudgetPausesAndDetachesSameTask(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := New("", 0)
		defer m.Close()
		parent, cancel := context.WithCancel(t.Context())
		defer cancel()
		finish := make(chan struct{})
		calls := 0
		task := startTask(t, m, parent, Options{Session: "a"}, func(ctx context.Context, _ *Task) Result {
			calls++
			select {
			case <-finish:
				return Result{Text: "done"}
			case <-ctx.Done():
				return Result{Error: ctx.Err().Error()}
			}
		})
		synctest.Wait()
		time.Sleep(119 * time.Second)
		task.SetWaiting(true)
		task.SetWaiting(true)
		time.Sleep(time.Hour)
		synctest.Wait()
		if task.Background() || m.Detach("a") || task.Detach() {
			t.Fatal("task detached during approval")
		}
		task.SetWaiting(false)
		task.SetWaiting(false)
		time.Sleep(time.Second - time.Nanosecond)
		synctest.Wait()
		if task.Background() {
			t.Fatal("task detached before accumulating 120 seconds")
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if !task.Background() || calls != 1 {
			t.Fatalf("background=%t, callback count=%d", task.Background(), calls)
		}
		cancel()
		synctest.Wait()
		select {
		case <-task.Done():
			t.Fatal("parent canceled a detached task")
		default:
		}
		close(finish)
		if result := waitTask(t, task); result.Status != "completed" || result.Text != "done" {
			t.Fatalf("result = %+v", result)
		}
		if records := m.Take("a"); len(records) != 1 || records[0].ID != task.ID || !records[0].Background {
			t.Fatalf("background completions = %+v", records)
		}
	})
}

func TestForegroundCancellationAndManualDetach(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := New("", time.Hour)
		defer m.Close()
		parent, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		fg := startTask(t, m, parent, Options{Session: "fg"}, waitForCancellation)
		manual := startTask(t, m, parent, Options{Session: "manual"}, waitForCancellation)
		bg := startTask(t, m, parent, Options{Session: "explicit", Background: true}, waitForCancellation)
		synctest.Wait()
		if !m.Detach("manual") || !manual.Background() || m.Detach("manual") {
			t.Fatal("manual detach did not change exactly one task")
		}
		fg.SetWaiting(true)
		cancel(errors.New("request ended"))
		if fg.Detach() || m.Detach("fg") {
			t.Fatal("detach won after parent cancellation")
		}
		if r := waitTask(t, fg); r.Status != "canceled" || r.Error != "request ended" || r.Usage.OutputTokens != 2 || r.Text != "partial progress" {
			t.Fatalf("foreground cancellation lost partial output: %+v", r)
		}
		for _, task := range []*Task{manual, bg} {
			select {
			case <-task.Done():
				t.Fatalf("parent canceled background task %s", task.ID)
			default:
			}
		}
		if len(m.Take("fg")) != 0 || m.Cancel(manual.ID, "fg") || !m.Cancel(manual.ID, "manual") || m.Cancel(manual.ID, "manual") {
			t.Fatal("completion or cancellation crossed session boundaries")
		}
		m.CancelSession("explicit")
		for _, task := range []*Task{manual, bg} {
			if r := waitTask(t, task); r.Status != "canceled" || !strings.Contains(r.Error, "context canceled") {
				t.Fatalf("expected manager cancellation: %+v", r)
			}
		}
	})
}

func TestSerialWriteQueueCancellationAndIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := New("", time.Second)
		defer m.Close()
		first := startTask(t, m, t.Context(), Options{Session: "a", Workspace: "tree", SerialWrite: true}, waitForCancellation)
		queuedCtx, cancelQueued := context.WithCancel(t.Context())
		defer cancelQueued()
		neverRan := func(context.Context, *Task) Result {
			t.Error("canceled queued task started working")
			return Result{}
		}
		second := startTask(t, m, queuedCtx, Options{Session: "b", Workspace: "./tree", SerialWrite: true}, neverRan)
		third := startTask(t, m, t.Context(), Options{Session: "c", Workspace: "tree/", SerialWrite: true}, waitForCancellation)
		other := startTask(t, m, t.Context(), Options{Workspace: "other", SerialWrite: true}, waitForCancellation)
		reader := startTask(t, m, t.Context(), Options{Workspace: "tree"}, waitForCancellation)
		synctest.Wait()
		if first.Background() || first.Result().Status != "running" || second.Result().Status != "queued" || third.Result().Status != "queued" ||
			other.Result().Status != "running" || reader.Result().Status != "running" {
			t.Fatal("writer was not serialized while foreground, or reader/isolated writer was blocked")
		}
		cancelQueued()
		if r := waitTask(t, second); r.Status != "canceled" {
			t.Fatalf("queued result = %+v", r)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if !first.Background() || third.Background() || third.Result().Status != "queued" {
			t.Fatal("queued task consumed time or bypassed still-running writer")
		}
		m.CancelSession("a")
		waitTask(t, first)
		synctest.Wait()
		if third.Background() || third.Result().Status != "running" {
			t.Fatal("third writer did not receive a fresh foreground budget")
		}
		m.Close()
		if r := waitTask(t, third); r.Status != "canceled" {
			t.Fatalf("Close returned without canceling task: %+v", r)
		}
		if _, err := m.Start(t.Context(), Options{}, waitForCancellation); err == nil {
			t.Fatal("closed manager accepted a new task")
		}
	})
}

func TestNotificationsCoalesceAndTakeIsSessionScoped(t *testing.T) {
	m := New("", 0)
	defer m.Close()
	work := func(context.Context, *Task) Result {
		return Result{Text: "result", Messages: []llm.Message{{Role: llm.RoleAssistant}}}
	}
	one := startTask(t, m, t.Context(), Options{Session: "one", Background: true}, work)
	waitTask(t, one)
	two := startTask(t, m, t.Context(), Options{Session: "one", Background: true}, work)
	waitTask(t, two)
	other := startTask(t, m, t.Context(), Options{Session: "other", Background: true}, work)
	waitTask(t, other)
	select {
	case <-m.Notifications():
	default:
		t.Fatal("missing wake")
	}
	select {
	case <-m.Notifications():
		t.Fatal("notifications did not coalesce")
	default:
	}
	var got []string
	for _, record := range m.Take("one") {
		got = append(got, record.ID)
		if record.Messages != nil || record.Text != "result" {
			t.Fatalf("notification is not a result summary: %+v", record)
		}
	}
	if !reflect.DeepEqual(got, []string{one.ID, two.ID}) || len(m.Take("one")) != 0 || len(m.Take("other")) != 1 {
		t.Fatalf("unexpected completion delivery: %v", got)
	}
}
