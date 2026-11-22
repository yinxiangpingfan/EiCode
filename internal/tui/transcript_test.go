package tui

import (
	"fmt"
	"strings"
	"testing"

	tui "github.com/grindlemire/go-tui"

	"eicode/internal/agent"
	"eicode/internal/llm"
)

func TestViewportDoesNotJumpWhenStreamGrowsAboveBottom(t *testing.T) {
	c := New(nil, nil, nil, 0)
	c.chat.append(msgView{Role: llm.RoleUser, Text: strings.Repeat("HISTORY\n", 35)})
	c.chat.append(msgView{Role: llm.RoleAssistant, Text: "LIVE-START", Streaming: true})
	frame := drawTranscript(&c.chat, 60, 8)
	if !strings.Contains(frame, "LIVE-START") || !c.chat.follow {
		t.Fatal("the live tail should start visible")
	}
	r := c.chat.panel.ContentRect()
	c.HandleMouse(tui.MouseEvent{X: r.X + 1, Y: r.Y + 1, Button: tui.MouseWheelUp})
	if c.chat.follow || c.chat.offset == c.chat.maxScroll() {
		t.Fatal("wheel-up did not detach from the bottom")
	}
	dat := c.chat.offset
	c.onEvent(agent.Event{Kind: agent.EventTextDelta, Text: "\n" + strings.Repeat("MORE\n", 20) + "LIVE-END"})
	frame = drawTranscript(&c.chat, 60, 8)
	if c.chat.offset != dat || strings.Contains(frame, "LIVE-END") {
		t.Fatalf("an incoming delta pulled the viewport back to the bottom:\n%s", frame)
	}
	c.chat.scrollBy(c.chat.maxScroll() - c.chat.offset)
	if frame = drawTranscript(&c.chat, 60, 8); !c.chat.follow || !strings.Contains(frame, "LIVE-END") {
		t.Fatalf("returning to the bottom did not resume following:\n%s", frame)
	}
}

func TestBottomFollowDoesNotReboundOnClosingFence(t *testing.T) {
	c := New(nil, nil, nil, 0)
	c.chat.append(msgView{Role: llm.RoleUser, Text: strings.Repeat("History\n", 24)})
	c.onEvent(agent.Event{Kind: agent.EventTextDelta, Text: "BEFORE-CODE"})
	const width, height = 54, 12
	drawTranscript(&c.chat, width, height)
	c.chat.scrollBy(-6)
	drawTranscript(&c.chat, width, height)
	c.chat.scrollBy(20)
	drawTranscript(&c.chat, width, height)
	if !c.chat.follow {
		t.Fatal("returning to the tail did not resume follow mode")
	}

	for _, delta := range []string{"\n\n`", "`", "`go\n", "fmt.Println(123)\n", "`", "`", "`"} {
		previous := c.chat.offset
		c.onEvent(agent.Event{Kind: agent.EventTextDelta, Text: delta})
		drawTranscript(&c.chat, width, height)
		if c.chat.offset < previous {
			t.Fatalf("tail moved backwards from %d to %d after %q", previous, c.chat.offset, delta)
		}
	}
	before := drawTranscript(&c.chat, width, height)
	if c.chat.scrollBy(3) {
		t.Fatal("scrolling past the reflowed tail moved the viewport")
	}
	if after := drawTranscript(&c.chat, width, height); before != after {
		t.Fatal("scrolling past the tail repainted visible content")
	}
	c.onEvent(agent.Event{Kind: agent.EventTextDelta, Text: "\n\nAFTER-CODE"})
	if frame := drawTranscript(&c.chat, width, height); !strings.Contains(frame, "AFTER-CODE") || !c.chat.follow {
		t.Fatalf("the anchored tail did not display new text:\n%s", frame)
	}
}

func TestTailPaddingIsBoundedAndClearsOnResize(t *testing.T) {
	tr := transcript{follow: true}
	tr.append(msgView{Role: llm.RoleUser, Text: strings.Repeat("History\n", 24)})
	i := tr.append(msgView{Role: llm.RoleAssistant, Thinking: strings.Repeat("Reasoning\n", 30)})
	tr.layout(60, 10)
	tr.entries[i].Thinking = "Shorter reasoning"
	tr.invalidate(i)
	tr.layout(60, 10)
	contentEnd := tr.total - tr.height
	if tr.offset != contentEnd+maxTailPad {
		t.Fatalf("large shrink left %d rows of tail padding", tr.offset-contentEnd)
	}

	tr.layout(60, 11)
	if tr.offset != tr.total-tr.height || !tr.follow {
		t.Fatal("after resizing the viewport should follow the new content height without old padding")
	}
}

func TestBlankTextDoesNotJumpAtBottom(t *testing.T) {
	c := New(nil, nil, nil, 0)
	c.chat.append(msgView{Role: llm.RoleUser, Text: strings.Repeat("History\n", 24)})
	c.chat.append(msgView{Role: llm.RoleAssistant, Streaming: true})
	before := drawTranscript(&c.chat, 60, 10)
	c.onEvent(agent.Event{Kind: agent.EventTextDelta, Text: "\n\n   \n"})
	if after := drawTranscript(&c.chat, 60, 10); before != after {
		t.Fatalf("whitespace created visible rows at the tail:\nBefore:\n%s\nAfter:\n%s", before, after)
	}
}

func TestBlankDeltaDoesNotFoldLiveThinking(t *testing.T) {
	c := New(nil, nil, nil, 0)
	c.onEvent(agent.Event{Kind: agent.EventThinkingDelta, Text: strings.Repeat("Live thinking\n", 24)})
	before := drawTranscript(&c.chat, 60, 10)
	c.onEvent(agent.Event{Kind: agent.EventTextDelta, Text: "\n  "})
	if after := drawTranscript(&c.chat, 60, 10); before != after {
		t.Fatal("invisible text shifted the viewport or folded thinking")
	}
	c.onEvent(agent.Event{Kind: agent.EventTextDelta, Text: "Visible reply"})
	if after := drawTranscript(&c.chat, 60, 10); !strings.Contains(after, "Visible reply") || strings.Contains(after, "Live thinking") {
		t.Fatal("the first visible text did not replace the live thinking")
	}
}

func TestFirstTextKeepsThinkingVisibleWhenScrolledUp(t *testing.T) {
	c := New(nil, nil, nil, 0)
	c.onEvent(agent.Event{Kind: agent.EventThinkingDelta, Text: strings.Repeat("Reading the reasoning\n", 28)})
	drawTranscript(&c.chat, 60, 8)
	c.chat.scrollBy(-12)
	before := drawTranscript(&c.chat, 60, 8)
	c.onEvent(agent.Event{Kind: agent.EventTextDelta, Text: "Final answer"})
	if after := drawTranscript(&c.chat, 60, 8); before != after {
		t.Fatalf("first text displaced the thinking being read:\nBefore:\n%s\nAfter:\n%s", before, after)
	}
}

func TestScrollAtViewportEdgeIsANoop(t *testing.T) {
	tr := transcript{follow: true}
	tr.append(msgView{Role: llm.RoleUser, Text: strings.Repeat("Message\n", 20)})
	tr.layout(60, 8)
	if tr.scrollBy(3) || !tr.scrollBy(-tr.total) || tr.scrollBy(-3) {
		t.Fatal("only a scroll that moves the viewport should request a redraw")
	}
}

func TestFinishingReplyKeepsPresentedRows(t *testing.T) {
	for _, mode := range []string{"following", "scrolled"} {
		t.Run(mode, func(t *testing.T) {
			c := New(nil, nil, nil, 0)
			c.chat.append(msgView{Role: llm.RoleUser, Text: strings.Repeat("Earlier history\n", 30)})
			c.onEvent(agent.Event{Kind: agent.EventTextDelta, Text: "# Summary\n\n" +
				strings.Repeat("A line with **emphasis**.\n", 22) + "\n```go\nvar ready = true\n```\n"})
			drawTranscript(&c.chat, 54, 12)
			if mode == "scrolled" {
				c.chat.scrollBy(-8)
			}
			before := drawTranscript(&c.chat, 54, 12)
			c.sealReply()
			after := drawTranscript(&c.chat, 54, 12)
			if before != after {
				t.Fatalf("the completion signal moved rendered rows:\nBefore:\n%s\nAfter:\n%s", before, after)
			}
			if strings.Contains(after, "**") || strings.Contains(after, "```go") {
				t.Fatal("the identical layout should be styled Markdown, not raw syntax")
			}
		})
	}
}

func TestToolCompletionAboveViewportKeepsReadingPosition(t *testing.T) {
	c := New(nil, nil, nil, 0)
	c.onEvent(agent.Event{Kind: agent.EventToolStart, ToolID: "job", ToolName: "read"})
	c.chat.entries[0].Tool.Expanded = true
	for i := range 24 {
		c.chat.append(msgView{Role: llm.RoleUser, Text: fmt.Sprintf("Message %02d", i)})
	}
	drawTranscript(&c.chat, 55, 10)
	c.chat.scrollBy(-21)
	before := drawTranscript(&c.chat, 55, 10)
	c.onEvent(agent.Event{Kind: agent.EventToolEnd, ToolID: "job", ToolOutput: strings.Repeat("Tool output\n", 13)})
	if after := drawTranscript(&c.chat, 55, 10); before != after {
		t.Fatalf("details above the viewport moved the text being read:\nBefore:\n%s\nAfter:\n%s", before, after)
	}
}

func TestLongHistoryDrawsOnlyViewportAndReusesMarkdownRows(t *testing.T) {
	tr := transcript{follow: true}
	for i := range 500 {
		tr.append(msgView{Role: llm.RoleAssistant, Text: fmt.Sprintf("Message %d with **bold**\n\n```go\nvar x = %d\n```", i, i)})
	}
	const height = 22
	panel := transcriptPanel(&tr, 90, height)
	if len(panel.Children()) != height {
		t.Fatalf("laid out %d children for a %d-row viewport", len(panel.Children()), height)
	}
	first := &tr.rows[0][0]
	last := &tr.rows[499][0]
	for range 12 {
		tr.scrollBy(-3)
		panel = transcriptPanel(&tr, 90, height)
		if len(panel.Children()) != height || &tr.rows[0][0] != first || &tr.rows[499][0] != last {
			t.Fatal("scrolling rebuilt history instead of reusing its cached rows")
		}
	}
	tr.append(msgView{Role: llm.RoleAssistant, Text: "new"})
	transcriptPanel(&tr, 90, height)
	if &tr.rows[0][0] != first || &tr.rows[499][0] != last {
		t.Fatal("appending a reply rebuilt completed history")
	}
	transcriptPanel(&tr, 65, height)
	if &tr.rows[0][0] == first {
		t.Fatal("columns changed without reflowing cached text")
	}
}

func TestCachedMarkdownRetainsStylingAndUnicode(t *testing.T) {
	var tr transcript
	tr.append(msgView{Role: llm.RoleAssistant, Text: "**加粗** e\u0301\n\n```go\nvar x = 42\n```"})
	p := transcriptPanel(&tr, 48, 14)
	buf := tui.NewBuffer(52, 18)
	p.RenderTo(buf, 52, 18)
	frame := buf.StringTrimmed()
	if !strings.Contains(frame, "加粗 e\u0301") || !strings.Contains(frame, "var x = 42") || strings.Contains(frame, "**") {
		t.Fatalf("rendered Markdown was lost when converting to rows:\n%s", frame)
	}
	for y := range buf.Height() {
		for x := range buf.Width() {
			if cell := buf.Cell(x, y); cell.Rune == '加' && cell.Style.HasAttr(tui.AttrBold) && cell.Width == 2 {
				return
			}
		}
	}
	t.Fatal("Markdown styling or CJK cell width was lost")
}

func BenchmarkStreamingMarkdown(b *testing.B) {
	const section = "## Read status\n\nFound a **result** in `file.go`.\n\n```go\nfunc test() int { return 1 }\n```\n\n"
	for _, n := range []int{40, 160} {
		text := strings.Repeat(section, n)
		b.Run(fmt.Sprint(len(text)), func(b *testing.B) {
			tr := transcript{follow: true}
			tr.append(msgView{Role: llm.RoleAssistant, Streaming: true})
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				tr.entries[0].Text = text + fmt.Sprint(i)
				tr.invalidate(0)
				transcriptPanel(&tr, 96, 27)
			}
		})
	}
}

func BenchmarkTranscriptScroll(b *testing.B) {
	for _, n := range []int{50, 500, 2000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			var tr transcript
			for i := range n {
				tr.append(msgView{Role: llm.RoleAssistant, Text: fmt.Sprintf("Message %d with **bold**\n\n```go\nvar x = %d\n```", i, i)})
			}
			tr.layout(96, 27)
			buf := tui.NewBuffer(100, 31)
			b.ReportAllocs()
			for b.Loop() {
				tr.scrollBy(3)
				if tr.follow {
					tr.scrollBy(-tr.offset)
				}
				p := transcriptPanel(&tr, 96, 27)
				buf.Clear()
				p.RenderTo(buf, 100, 31)
			}
		})
	}
}
