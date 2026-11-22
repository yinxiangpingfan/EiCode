package tui

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	tui "github.com/grindlemire/go-tui"

	"eicode/internal/agent"
	"eicode/internal/llm"
	"eicode/internal/store"
)

func TestEditToolDetailsShowColoredDiff(t *testing.T) {
	const args = `{"path":"note.txt","old_text":"old","new_text":"new"}`
	const diff = "--- note.txt\n+++ note.txt\n@@ -1 +1 @@\n-old text\n+new text\n"
	const output = "Replaced 1 occurrence in note.txt at line 1."

	for _, source := range []string{"live", "restored"} {
		t.Run(source, func(t *testing.T) {
			c := New(nil, &store.Session{}, nil, 0)
			if source == "live" {
				c.onEvent(agent.Event{Kind: agent.EventToolStart, ToolName: "edit", ToolID: "e1", ToolArgs: args})
				if frame := drawTranscript(&c.chat, 65, 20); strings.Contains(frame, "差异") {
					t.Fatalf("pending edit has a diff:\n%s", frame)
				}
				c.onEvent(agent.Event{Kind: agent.EventToolEnd, ToolID: "e1", ToolOutput: output, ToolDiff: diff})
			} else {
				c.session.History = toolHistory("e1", "edit", args, output, diff)
				c.LoadHistory()
			}
			if frame := drawTranscript(&c.chat, 65, 20); !strings.Contains(frame, "edit · ✓  note.txt") || strings.Contains(frame, "差异") {
				t.Fatalf("edit should start collapsed with the path in the header:\n%s", frame)
			}
			clickRow(t, c, toggleTool)
			frame := drawTranscript(&c.chat, 65, 20)
			for _, want := range []string{"差异", "-old text", "+new text", "参数", output} {
				if !strings.Contains(frame, want) {
					t.Fatalf("missing %q from expanded edit:\n%s", want, frame)
				}
			}
			rows := c.chat.rows[0]
			assertToolRowColor(t, rows, "@@ -1 +1 @@", tui.Cyan)
			assertToolRowColor(t, rows, "-old text", tui.Red)
			assertToolRowColor(t, rows, "+new text", tui.Green)
			clickRow(t, c, toggleTool)
			if frame := drawTranscript(&c.chat, 65, 20); strings.Contains(frame, "+new text") {
				t.Fatalf("diff is still visible after closing:\n%s", frame)
			}
		})
	}
}

func TestWriteToolDetailsShowDecodedContent(t *testing.T) {
	const args = `{"path":"config.yaml","content":"server:\n  port: 9090\n"}`
	const output = "Wrote config.yaml (21 bytes, 3 line(s))."

	for _, source := range []string{"pending", "restored"} {
		t.Run(source, func(t *testing.T) {
			c := New(nil, &store.Session{}, nil, 0)
			if source == "pending" {
				c.onEvent(agent.Event{Kind: agent.EventToolStart, ToolName: "write", ToolID: "w1", ToolArgs: args})
			} else {
				c.session.History = toolHistory("w1", "write", args, output, "")
				c.LoadHistory()
			}
			if frame := drawTranscript(&c.chat, 65, 14); !strings.Contains(frame, "config.yaml") || strings.Contains(frame, "9090") {
				t.Fatalf("write preview should be folded under the path:\n%s", frame)
			}
			clickRow(t, c, toggleTool)
			frame := drawTranscript(&c.chat, 65, 14)
			if !strings.Contains(frame, "拟写入内容") || !strings.Contains(frame, "    port: 9090") || strings.Contains(frame, `\n`) || strings.Contains(frame, "差异") {
				t.Fatalf("expected a raw text preview without a diff:\n%s", frame)
			}
			if source == "pending" {
				if strings.Contains(frame, output) {
					t.Fatal("pending write already shows a success result")
				}
				c.onEvent(agent.Event{Kind: agent.EventToolEnd, ToolID: "w1", ToolOutput: output})
				frame = drawTranscript(&c.chat, 65, 14)
			}
			if !strings.Contains(frame, output) || !strings.Contains(frame, "server:") {
				t.Fatalf("write preview should remain visible with the result:\n%s", frame)
			}
		})
	}
}

func TestWritePreviewHandlesEmptyInvalidAndOversizedContent(t *testing.T) {
	for _, tt := range []struct {
		args string
		want string
	}{
		{`{"path":"file.txt","content":""}`, "(空)"},
		{`{"path":"file.txt","content":"first\r\nsecond\r\n"}`, "second"},
		{`{"path":"file.txt","content":7}`, "参数"},
	} {
		tr := transcript{}
		v := newToolView("write", "", tt.args)
		v.Expanded = true
		tr.append(msgView{Tool: v})
		if frame := drawTranscript(&tr, 65, 14); !strings.Contains(frame, tt.want) || strings.ContainsRune(frame, '\uFFFD') {
			t.Fatalf("expected %q for %s:\n%s", tt.want, tt.args, frame)
		}
	}

	args, err := json.Marshal(map[string]string{"path": "big.txt", "content": strings.Repeat("\u754c", maxWritePreviewBytes)})
	if err != nil {
		t.Fatal(err)
	}
	v := newToolView("write", "", string(args))
	if v.WritePreview == nil || !utf8.ValidString(*v.WritePreview) || len(*v.WritePreview) >= len(args) || !strings.HasSuffix(*v.WritePreview, "(已截断)") {
		t.Fatal("oversized write content was not safely truncated")
	}
}

func TestToolPermissionEvidenceLiveAndRestored(t *testing.T) {
	const rule = "sandbox.outside"
	const reason = "outside the allowed directories"
	for _, source := range []string{"live", "restored"} {
		t.Run(source, func(t *testing.T) {
			c := New(nil, &store.Session{}, nil, 0)
			if source == "live" {
				c.onEvent(agent.Event{Kind: agent.EventToolStart, ToolName: "read", ToolID: "r1"})
				c.onEvent(agent.Event{Kind: agent.EventToolEnd, ToolID: "r1", IsError: true,
					PermRuleID: rule, PermReason: reason})
			} else {
				c.session.History = toolHistory("r1", "read", `{"path":"note.txt"}`, "denied", "")
				res := c.session.History[1].Blocks[0].ToolResult
				res.IsError, res.PermRuleID, res.PermReason = true, rule, reason
				c.LoadHistory()
			}
			if frame := drawTranscript(&c.chat, 65, 14); !strings.Contains(frame, "‹"+rule+"›") {
				t.Fatalf("missing permission marker:\n%s", frame)
			}
			clickRow(t, c, toggleTool)
			if frame := drawTranscript(&c.chat, 65, 14); !strings.Contains(frame, reason) {
				t.Fatalf("missing permission reason:\n%s", frame)
			}
		})
	}
}

func toolHistory(id, name, args, output, diff string) []llm.Message {
	return []llm.Message{
		{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockToolUse,
			ToolUse: &llm.ToolUse{ID: id, Name: name, Input: json.RawMessage(args)}}}},
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockToolResult,
			ToolResult: &llm.ToolResult{ToolID: id, Name: name, Content: output, Diff: diff}}}},
	}
}

func assertToolRowColor(t *testing.T, rows []chatRow, text string, color tui.Color) {
	t.Helper()
	for _, row := range rows {
		if strings.TrimSpace(row.text) == text {
			if !row.style.Fg.Equal(color) {
				t.Fatalf("wrong color on %q: %+v (want %+v)", text, row.style.Fg, color)
			}
			return
		}
	}
	t.Fatalf("row %q not found", text)
}
