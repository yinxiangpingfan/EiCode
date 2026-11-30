package tui

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	tui "github.com/grindlemire/go-tui"

	"eicode/internal/agent"
	"eicode/internal/llm"
	"eicode/internal/store"
	"eicode/internal/tool"
)

type captureProvider struct {
	requests chan llm.Request
	events   chan llm.Event
}

func (*captureProvider) Name() string { return "fixture" }

func (p *captureProvider) Stream(ctx context.Context, req llm.Request) (<-chan llm.Event, error) {
	select {
	case p.requests <- req:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if p.events != nil {
		return p.events, nil
	}
	events := make(chan llm.Event, 1)
	events <- llm.Event{Kind: llm.EventDone, Stop: llm.StopEndTurn, Message: &llm.Message{Role: llm.RoleAssistant,
		Blocks: []llm.Block{{Kind: llm.BlockText, Text: "ok"}}}}
	close(events)
	return events, nil
}

func TestLongPromptSubmitClearsEditorAndKeepsWholeMessage(t *testing.T) {
	p := &captureProvider{requests: make(chan llm.Request, 1), events: make(chan llm.Event)}
	defer close(p.events)
	r := tool.NewRegistry(t.TempDir())
	c := New(agent.New(p, r, nil), &store.Session{}, nil, 0)
	defer c.finishStream()
	prompt := "  START\n" + strings.Repeat("中文提示词 — abc 123\n", 600) + "END\n"
	c.editor.InsertText(prompt)
	c.editor.HandleEvent(tui.KeyEvent{Key: tui.KeyEnter})

	if c.editor.Text() != "" || c.editor.CursorPos() != 0 {
		t.Fatal("submitted draft or its cursor did not clear")
	}
	if len(c.chat.entries) != 2 || c.chat.entries[0].Text != prompt || !c.chat.entries[1].Streaming {
		t.Fatal("the full prompt and reply placeholder should be visible before the model responds")
	}
	select {
	case req := <-p.requests:
		if len(req.History) != 1 || req.History[0].Text() != prompt {
			t.Fatal("the model did not receive the full prompt")
		}
	case <-time.After(time.Second):
		t.Fatal("Enter did not submit a model request")
	}
}

func TestStreamDeltasPaintBeforeTurnDone(t *testing.T) {
	c := New(nil, &store.Session{}, nil, 0)
	c.chat.append(msgView{Role: llm.RoleAssistant, Streaming: true})
	c.onEvent(agent.Event{Kind: agent.EventThinkingDelta, Text: "THINKING-NOW"})
	if got := drawTranscript(&c.chat, 70, 20); !strings.Contains(got, "THINKING-NOW") {
		t.Fatalf("missing live thinking:\n%s", got)
	}
	c.onEvent(agent.Event{Kind: agent.EventTextDelta, Text: "LIVE-ONE"})
	c.onEvent(agent.Event{Kind: agent.EventTextDelta, Text: " and LIVE-TWO"})
	if got := drawTranscript(&c.chat, 70, 20); !strings.Contains(got, "LIVE-ONE and LIVE-TWO") || strings.Contains(got, "THINKING-NOW") {
		t.Fatalf("expected live text and folded thinking:\n%s", got)
	}
	if !c.chat.entries[0].Streaming {
		t.Fatal("the first text delta ended the reply segment prematurely")
	}
	c.onEvent(agent.Event{Kind: agent.EventTurnDone})
	if c.chat.entries[0].Streaming {
		t.Fatal("the final reply stayed in streaming mode")
	}
}

func TestToolDetailsAreClickableForLiveAndRestoredCalls(t *testing.T) {
	for _, restored := range []bool{false, true} {
		name := "live"
		if restored {
			name = "restored"
		}
		t.Run(name, func(t *testing.T) {
			c := New(nil, &store.Session{}, nil, 0)
			const args = `{"path":"source.go","offset":3}`
			const payload = "FIRST-LINE\nSECOND-LINE"
			if restored {
				c.session.History = []llm.Message{
					{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockToolUse,
						ToolUse: &llm.ToolUse{ID: "1", Name: "read", Input: json.RawMessage(args)}}}},
					{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockToolResult,
						ToolResult: &llm.ToolResult{ToolID: "1", Name: "read", Content: payload}}}},
				}
				c.LoadHistory()
			} else {
				c.onEvent(agent.Event{Kind: agent.EventToolStart, ToolID: "1", ToolName: "read", ToolArgs: args, ArgsSummary: args})
				c.onEvent(agent.Event{Kind: agent.EventToolEnd, ToolID: "1", ToolOutput: payload})
			}
			if frame := drawTranscript(&c.chat, 50, 11); strings.Contains(frame, "FIRST-LINE") {
				t.Fatal("the detail should start collapsed")
			}
			clickRow(t, c, toggleTool)
			frame := drawTranscript(&c.chat, 50, 11)
			if !strings.Contains(frame, "参数") || !strings.Contains(frame, `"offset": 3`) || !strings.Contains(frame, "FIRST-LINE") || !strings.Contains(frame, "SECOND-LINE") {
				t.Fatalf("expanded detail is incomplete:\n%s", frame)
			}
			clickRow(t, c, toggleTool)
			if frame := drawTranscript(&c.chat, 50, 11); strings.Contains(frame, "SECOND-LINE") {
				t.Fatal("second click did not collapse the detail")
			}
		})
	}
}

func TestThinkingCanBeOpenedAndClosedByClick(t *testing.T) {
	c := New(nil, &store.Session{}, nil, 0)
	c.chat.append(msgView{Role: llm.RoleAssistant, Text: "RESULT", Thinking: "REASONING", Collapsed: true})
	drawTranscript(&c.chat, 40, 9)
	clickRow(t, c, toggleThinking)
	if got := drawTranscript(&c.chat, 40, 9); !strings.Contains(got, "REASONING") {
		t.Fatalf("thinking did not open:\n%s", got)
	}
	clickRow(t, c, toggleThinking)
	if got := drawTranscript(&c.chat, 40, 9); strings.Contains(got, "REASONING") {
		t.Fatalf("thinking did not close:\n%s", got)
	}
}

func transcriptPanel(chat *transcript, width, height int) *tui.Element {
	panel := newChatPanel()
	chat.drawVisible(panel, width, height)
	panel.Apply(tui.WithWidth(width+4), tui.WithHeight(height+4))
	return panel
}

func drawTranscript(chat *transcript, width, height int) string {
	panel := transcriptPanel(chat, width, height)
	buf := tui.NewBuffer(width+4, height+4)
	panel.RenderTo(buf, width+4, height+4)
	return buf.StringTrimmed()
}

func clickRow(t *testing.T, c *ChatApp, action rowAction) {
	t.Helper()
	r := c.chat.panel.ContentRect()
	for y, v := range c.chat.visible {
		if v.action == action {
			if !c.HandleMouse(tui.MouseEvent{X: r.X + 1, Y: r.Y + y, Button: tui.MouseLeft, Action: tui.MousePress}) {
				t.Fatal("visible disclosure row did not accept the click")
			}
			return
		}
	}
	t.Fatal("no visible disclosure row")
}

func TestInputRuneDoesNotSwallowSubmitOrControls(t *testing.T) {
	for _, key := range []tui.KeyEvent{{Key: tui.KeyEnter}, {Key: tui.KeyRune, Rune: 'c', Mod: tui.ModCtrl}} {
		if _, ok := inputRune(key); ok {
			t.Errorf("control was treated as pasted text: %+v", key)
		}
	}
	for _, key := range []tui.KeyEvent{
		{Key: tui.KeyEnter, Mod: tui.ModShift}, {Key: tui.KeyEnter, Mod: tui.ModAlt}, {Key: tui.KeyRune, Rune: 'j', Mod: tui.ModCtrl},
	} {
		if r, ok := inputRune(key); !ok || r != '\n' {
			t.Errorf("expected newline for %+v, got %q", key, r)
		}
	}
}

// chatFixture captures each request and lets the provider naturally finish each turn.
func chatFixture(t *testing.T) (*ChatApp, *captureProvider) {
	t.Helper()
	p := &captureProvider{requests: make(chan llm.Request, 1)}
	r, err := tool.Builtin(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return New(agent.New(p, r, nil), &store.Session{}, nil, 0), p
}

// lastSentUserText 返回转录区最后一条用户消息的原文。
func lastSentUserText(c *ChatApp) (string, bool) {
	for i := len(c.chat.entries) - 1; i >= 0; i-- {
		if c.chat.entries[i].Role == llm.RoleUser {
			return c.chat.entries[i].Text, true
		}
	}
	return "", false
}
