package tui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"eicode/internal/agent"
	"eicode/internal/llm"
	"eicode/internal/prompts"
	"eicode/internal/store"
	"eicode/internal/tool"
)

func awaitTurnPreparation(t *testing.T, c *ChatApp) {
	t.Helper()
	if c.preparing == nil {
		t.Fatal("no turn is being prepared")
	}
	select {
	case prep := <-c.preparing:
		c.onTurnPrepared(prep)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for turn preparation")
	}
}

func TestCanceledPreparationKeepsPlanAndMCPFirstTurn(t *testing.T) {
	c, p := chatFixture(t)
	started := make(chan struct{}, 2)
	ready := make(chan struct{})
	c.SetMCP(&fakeMCP{ready: func(ctx context.Context) error {
		started <- struct{}{}
		select {
		case <-ready:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}})
	t.Cleanup(func() {
		if c.cancel != nil {
			c.cancel()
		}
	})
	waitForReadiness := func() {
		t.Helper()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("the first real request did not wait for MCP readiness")
		}
		select {
		case <-p.requests:
			t.Fatal("model called before MCP readiness")
		default:
		}
	}
	c.command("/plan")
	c.handleSubmit("canceled before the agent runs")
	waitForReadiness()
	c.interruptTurn()
	awaitTurnPreparation(t, c)
	if c.busy() || c.planTurns != 0 || !c.firstTurn {
		t.Fatalf("canceled preparation consumed first-turn state: busy=%v planTurns=%d firstTurn=%v", c.busy(), c.planTurns, c.firstTurn)
	}
	c.handleSubmit("retry after cancellation")
	waitForReadiness()
	close(ready)
	awaitTurnPreparation(t, c)
	req := waitReq(t, p)
	if got := reminderAfterUser(req.History); !strings.Contains(got, prompts.NoticePlanFull) {
		t.Fatalf("first actual model request did not get the complete Plan reminder: %q", got)
	}
	if c.planTurns != 1 || c.firstTurn {
		t.Fatal("starting the agent should consume the first-turn state")
	}
	drainTurn(t, c)
}

func TestFirstArchiveFailureRemainsVisibleAfterProviderError(t *testing.T) {
	c := newSessionTestApp(t)
	p := &captureProvider{requests: make(chan llm.Request, 1), events: make(chan llm.Event, 1)}
	p.events <- llm.Event{Kind: llm.EventError, Err: errors.New("provider unavailable")}
	close(p.events)
	c.agent = agent.New(p, tool.NewRegistry(c.session.Cwd), nil)
	root, err := store.Root()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "projects"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	c.handleSubmit("keep this prompt in memory")
	awaitTurnPreparation(t, c)
	req := waitReq(t, p)
	if got := req.History[len(req.History)-1].Text(); got != "keep this prompt in memory" {
		t.Fatalf("memory-only request lost its prompt: %q", got)
	}
	for ev := range c.turn {
		c.onEvent(ev)
	}
	if !strings.Contains(c.status.Get(), "provider unavailable") || !strings.Contains(lastNotice(c), "退出后无法恢复") {
		t.Fatalf("expected both the provider error and the memory-only warning, got %q, %q", c.status.Get(), lastNotice(c))
	}
	history, _, _ := c.session.ModelHistory()
	if len(history) != 2 || history[1].Text() != "keep this prompt in memory" || c.session.Archive() != "" {
		t.Fatalf("expected one environment message and one unsaved prompt, got %+v", history)
	}
}
