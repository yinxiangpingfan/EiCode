package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"eicode/internal/llm"
	"eicode/internal/tool"
)

// fakeProvider 按脚本逐轮返回事件。
type fakeProvider struct {
	rounds  [][]llm.Event
	idx     int
	lastReq llm.Request
}

func (f *fakeProvider) Name() string { return "fake" }

func (f *fakeProvider) Stream(ctx context.Context, req llm.Request) (<-chan llm.Event, error) {
	f.lastReq = req
	if f.idx >= len(f.rounds) {
		return nil, context.Canceled
	}
	evs := f.rounds[f.idx]
	f.idx++
	ch := make(chan llm.Event, len(evs)+1)
	for _, e := range evs {
		ch <- e
	}
	close(ch)
	return ch, nil
}

func doneMsg(blocks ...llm.Block) llm.Event {
	m := llm.Message{Role: llm.RoleAssistant, Blocks: blocks}
	return llm.Event{Kind: llm.EventDone, Message: &m, Usage: llm.Usage{InputTokens: 10, OutputTokens: 5, ElapsedMS: 100}}
}

func collectEvents(t *testing.T, ch <-chan Event) []Event {
	t.Helper()
	var out []Event
	for ev := range ch {
		out = append(out, ev)
	}
	return out
}

func TestLoopSingleToolThenFinal(t *testing.T) {
	cwd := t.TempDir()
	os.WriteFile(filepath.Join(cwd, "hello.txt"), []byte("hi there\n"), 0o644)
	tools, _ := tool.Builtin(cwd)

	fp := &fakeProvider{rounds: [][]llm.Event{
		{ // 第一轮:思考 + 调 read
			llm.Event{Kind: llm.EventThinkingDelta, Text: "想想"},
			doneMsg(
				llm.Block{Kind: llm.BlockThinking, Text: "想想"},
				llm.Block{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{
					ID: "t1", Name: "read", Input: json.RawMessage(`{"path":"hello.txt"}`),
				}},
			),
		},
		{ // 第二轮:看到结果,给最终回答
			llm.Event{Kind: llm.EventTextDelta, Text: "内容是 hi"},
			doneMsg(llm.Block{Kind: llm.BlockText, Text: "内容是 hi"}),
		},
	}}
	a := New(fp, tools, nil)

	history := []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "读文件"}}}}
	evs := collectEvents(t, a.Run(context.Background(), history, RunOpts{}))

	var kinds []EventKind
	for _, e := range evs {
		kinds = append(kinds, e.Kind)
	}
	// 期望:User、思考delta、ToolStart、ToolEnd、文本delta、TurnDone
	want := []EventKind{EventUser, EventThinkingDelta, EventToolStart, EventToolEnd, EventTextDelta, EventTurnDone}
	if len(kinds) != len(want) {
		t.Fatalf("事件序列: %v", kinds)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("事件序列: %v", kinds)
		}
	}
	// 工具结果摘要可见
	if !strings.Contains(evs[3].ResultSummary, "hi there") {
		t.Fatalf("结果摘要: %s", evs[3].ResultSummary)
	}
	// TurnDone:历史含 5 条(user、assistant(tool_use)、user(tool_result)、assistant(final)…4 条)
	done := evs[len(evs)-1]
	if done.Message == nil || done.Message.Text() != "内容是 hi" {
		t.Fatalf("最终消息: %+v", done.Message)
	}
	if len(done.History) != 4 {
		t.Fatalf("历史应 4 条: %d", len(done.History))
	}
	tr := done.History[2].Blocks[0].ToolResult
	if tr == nil || tr.ToolID != "t1" || tr.IsError || !strings.Contains(tr.Content, "hi there") {
		t.Fatalf("tool_result: %+v", tr)
	}
	if done.Usage.InputTokens != 20 || done.Usage.OutputTokens != 10 {
		t.Fatalf("usage 累计: %+v", done.Usage)
	}
	// 第二轮请求带了工具与工具结果历史
	if len(fp.lastReq.Tools) != 6 {
		t.Fatalf("工具列表: %d", len(fp.lastReq.Tools))
	}
	toolResults := 0
	for _, m := range fp.lastReq.History {
		for _, b := range m.Blocks {
			if b.Kind == llm.BlockToolResult {
				toolResults++
			}
		}
	}
	if toolResults != 1 {
		t.Fatalf("第二轮历史应含 1 个工具结果: %d", toolResults)
	}
}

func TestEditDiffIsSeparateFromToolOutput(t *testing.T) {
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, "note.txt"), []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tools, err := tool.Builtin(cwd)
	if err != nil {
		t.Fatal(err)
	}
	provider := &fakeProvider{rounds: [][]llm.Event{
		{doneMsg(llm.Block{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{
			ID: "edit-1", Name: "edit", Input: json.RawMessage(`{"path":"note.txt","old_text":"old","new_text":"new"}`),
		}})},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "done"})},
	}}
	events := collectEvents(t, New(provider, tools, nil).Run(context.Background(), []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "replace old with new"}}},
	}, RunOpts{}))
	if len(events) != 4 || events[2].Kind != EventToolEnd || events[3].Kind != EventTurnDone {
		t.Fatalf("unexpected events: %+v", events)
	}
	end := events[2]
	const summary = "Replaced 1 occurrence in note.txt at line 1 (3 -> 3 bytes)."
	if end.IsError || end.ToolID != "edit-1" || end.ToolOutput != summary || !strings.Contains(end.ToolDiff, "\n-old\n+new\n") {
		t.Fatalf("unexpected edit event: %+v", end)
	}
	result := events[3].Turn[2].Blocks[0].ToolResult
	if result == nil || result.ToolID != end.ToolID || result.Content != summary || result.Diff != end.ToolDiff {
		t.Fatalf("diff was not retained on the tool result: %+v", result)
	}
}

func TestParallelExecutionAndOrder(t *testing.T) {
	cwd := t.TempDir()
	for _, n := range []string{"a.txt", "b.txt"} {
		os.WriteFile(filepath.Join(cwd, n), []byte(n+"\n"), 0o644)
	}
	tools, _ := tool.Builtin(cwd)

	fp := &fakeProvider{rounds: [][]llm.Event{
		{doneMsg(
			llm.Block{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{ID: "t1", Name: "read", Input: json.RawMessage(`{"path":"a.txt"}`)}},
			llm.Block{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{ID: "t2", Name: "read", Input: json.RawMessage(`{"path":"b.txt"}`)}},
		)},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "done"})},
	}}
	a := New(fp, tools, nil)
	evs := collectEvents(t, a.Run(context.Background(), []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "并行读"}}},
	}, RunOpts{}))

	var starts, ends int
	for _, e := range evs {
		if e.Kind == EventToolStart {
			starts++
		}
		if e.Kind == EventToolEnd {
			ends++
		}
	}
	if starts != 2 || ends != 2 {
		t.Fatalf("start/end: %d/%d", starts, ends)
	}
	// 结果按原顺序回灌
	done := evs[len(evs)-1]
	rs := done.History[2].Blocks
	if rs[0].ToolResult.ToolID != "t1" || rs[1].ToolResult.ToolID != "t2" {
		t.Fatalf("顺序: %+v", rs)
	}
}

// TestParallelActuallyConcurrent 两个可并行工具(慢 read×2)总耗时应显著小于串行。
func TestParallelActuallyConcurrent(t *testing.T) {
	cwd := t.TempDir()
	os.WriteFile(filepath.Join(cwd, "slow.txt"), []byte("x\n"), 0o644)
	tools := tool.NewRegistry(cwd)
	var concurrent atomic.Int32
	slow := tool.Tool{
		Name: "slow", Description: "slow", Schema: json.RawMessage(`{"type":"object"}`),
		CanParallel: true, ReadOnly: true,
		Validate: func(json.RawMessage) error { return nil },
		Execute: func(ctx context.Context, _ json.RawMessage) (tool.Output, error) {
			cur := concurrent.Add(1)
			if cur > 1 {
				time.Sleep(100 * time.Millisecond)
			} else {
				time.Sleep(300 * time.Millisecond)
			}
			concurrent.Add(-1)
			return tool.Output{Content: "ok"}, nil
		},
	}
	tools.Register(slow)

	fp := &fakeProvider{rounds: [][]llm.Event{
		{doneMsg(
			llm.Block{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{ID: "s1", Name: "slow", Input: json.RawMessage(`{}`)}},
			llm.Block{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{ID: "s2", Name: "slow", Input: json.RawMessage(`{}`)}},
		)},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "ok"})},
	}}
	a := New(fp, tools, nil)
	start := time.Now()
	evs := collectEvents(t, a.Run(context.Background(), []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "并行"}}},
	}, RunOpts{}))
	_ = evs
	if time.Since(start) > 500*time.Millisecond {
		t.Fatal("两个可并行工具应并发执行")
	}
}

func TestSerialWhenNotAllParallel(t *testing.T) {
	cwd := t.TempDir()
	os.WriteFile(filepath.Join(cwd, "x.txt"), []byte("x\n"), 0o644)
	tools, _ := tool.Builtin(cwd)

	fp := &fakeProvider{rounds: [][]llm.Event{
		{doneMsg(
			// read(可并行) + write(不可并行)→ 整批串行
			llm.Block{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{ID: "r1", Name: "read", Input: json.RawMessage(`{"path":"x.txt"}`)}},
			llm.Block{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{ID: "w1", Name: "write", Input: json.RawMessage(`{"path":"y.txt","content":"y"}`)}},
		)},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "ok"})},
	}}
	a := New(fp, tools, nil)
	evs := collectEvents(t, a.Run(context.Background(), []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "混合"}}},
	}, RunOpts{}))
	done := evs[len(evs)-1]
	if done.Kind != EventTurnDone {
		t.Fatalf("应完成: %+v", done)
	}
	if _, err := os.Stat(filepath.Join(cwd, "y.txt")); err != nil {
		t.Fatal("write 未执行")
	}
}

func TestUnknownToolFeedsBack(t *testing.T) {
	cwd := t.TempDir()
	tools, _ := tool.Builtin(cwd)

	fp := &fakeProvider{rounds: [][]llm.Event{
		{doneMsg(llm.Block{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{
			ID: "h1", Name: "hallucinated_tool", Input: json.RawMessage(`{}`),
		}})},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "知道了"})},
	}}
	a := New(fp, tools, nil)
	evs := collectEvents(t, a.Run(context.Background(), []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "x"}}},
	}, RunOpts{}))
	var endEvent Event
	for _, e := range evs {
		if e.Kind == EventToolEnd {
			endEvent = e
		}
	}
	if !endEvent.IsError || !strings.Contains(endEvent.ResultSummary, "Unknown tool") {
		t.Fatalf("未知工具应报错回灌: %+v", endEvent)
	}
	// 第二轮历史里的 tool_result 是错误文本
	done := evs[len(evs)-1]
	tr := done.History[2].Blocks[0].ToolResult
	if !tr.IsError || !strings.Contains(tr.Content, "Unknown tool") {
		t.Fatalf("错误结果: %+v", tr)
	}
}

func TestValidationErrorFeedsBack(t *testing.T) {
	cwd := t.TempDir()
	os.WriteFile(filepath.Join(cwd, "dup.txt"), []byte("same\nsame\n"), 0o644)
	tools, _ := tool.Builtin(cwd)

	fp := &fakeProvider{rounds: [][]llm.Event{
		{doneMsg(llm.Block{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{
			ID: "e1", Name: "edit", Input: json.RawMessage(`{"path":"dup.txt","old_text":"same","new_text":"uniq"}`),
		}})},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "改用更长上下文"})},
	}}
	a := New(fp, tools, nil)
	evs := collectEvents(t, a.Run(context.Background(), []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "编辑"}}},
	}, RunOpts{}))
	done := evs[len(evs)-1]
	tr := done.History[2].Blocks[0].ToolResult
	if !tr.IsError || !strings.Contains(tr.Content, "2 occurrences") {
		t.Fatalf("edit 多匹配应回灌: %+v", tr)
	}
	// 文件未被修改
	data, _ := os.ReadFile(filepath.Join(cwd, "dup.txt"))
	if string(data) != "same\nsame\n" {
		t.Fatal("失败的 edit 不应改文件")
	}
}

func TestStreamErrorStops(t *testing.T) {
	cwd := t.TempDir()
	tools, _ := tool.Builtin(cwd)
	fp := &fakeProvider{rounds: [][]llm.Event{
		{llm.Event{Kind: llm.EventError, Err: fmt.Errorf("连接失败")}},
	}}
	a := New(fp, tools, nil)
	evs := collectEvents(t, a.Run(context.Background(), []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "x"}}},
	}, RunOpts{}))
	if len(evs) != 2 || evs[0].Kind != EventUser || evs[1].Kind != EventTurnDone || evs[1].End != EndRequestError {
		t.Fatalf("应 User + 请求错误终止: %+v", evs)
	}
	if evs[1].Err == nil || !strings.Contains(evs[1].Err.Error(), "连接失败") {
		t.Fatalf("请求错误详情: %v", evs[1].Err)
	}
}
