package openaichat

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"eicode/internal/config"
	"eicode/internal/llm"
)

func history() []llm.Message {
	return []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "问"}}},
		{Role: llm.RoleAssistant, Blocks: []llm.Block{
			{Kind: llm.BlockThinking, Text: "旧思考(应被剔除)"},
			{Kind: llm.BlockText, Text: "答"},
		}},
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "再问"}}},
	}
}

func collect(ch <-chan llm.Event) []llm.Event {
	var evs []llm.Event
	for ev := range ch {
		evs = append(evs, ev)
	}
	return evs
}

func TestStreamReasoningAndUsage(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer sk-test" {
			t.Errorf("Authorization 不符: %q", got)
		}
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("路径不符: %s", r.URL.Path)
		}
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, strings.Join([]string{
			`data: {"choices":[{"delta":{"reasoning_content":"思考A"}}]}`,
			``,
			`data: {"choices":[{"delta":{"reasoning_content":"思考B"}}]}`,
			``,
			`data: {"choices":[{"delta":{"content":"答案"}}]}`,
			``,
			`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":2}}}`,
			``,
			`data: [DONE]`,
			``,
		}, "\n"))
		w.(http.Flusher).Flush()
	}))
	defer srv.Close()

	p := New(&config.Config{BaseURL: srv.URL, APIKey: "sk-test", Model: "deepseek-r1"})
	ch, err := p.Stream(context.Background(), llm.Request{History: history()})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	evs := collect(ch)
	if len(evs) != 4 {
		t.Fatalf("应 4 个事件,得到 %d: %+v", len(evs), evs)
	}
	if evs[0].Kind != llm.EventThinkingDelta || evs[0].Text != "思考A" {
		t.Errorf("事件0 不符: %+v", evs[0])
	}
	if evs[1].Kind != llm.EventThinkingDelta || evs[1].Text != "思考B" {
		t.Errorf("事件1 不符: %+v", evs[1])
	}
	if evs[2].Kind != llm.EventTextDelta || evs[2].Text != "答案" {
		t.Errorf("事件2 不符: %+v", evs[2])
	}
	d := evs[3]
	if d.Kind != llm.EventDone {
		t.Fatalf("事件3 应为 Done: %+v", d)
	}
	if d.Usage.InputTokens != 7 || d.Usage.OutputTokens != 3 || d.Usage.CachedTokens != 2 {
		t.Errorf("usage 不符: %+v", d.Usage)
	}
	if d.Message == nil || len(d.Message.Blocks) != 2 ||
		d.Message.Blocks[0].Text != "思考A思考B" || d.Message.Blocks[1].Text != "答案" {
		t.Errorf("聚合消息不符: %+v", d.Message)
	}

	// 请求体断言
	if gotBody["stream"] != true {
		t.Errorf("stream 应为 true")
	}
	so, _ := gotBody["stream_options"].(map[string]any)
	if so == nil || so["include_usage"] != true {
		t.Errorf("stream_options.include_usage 应为 true: %+v", gotBody["stream_options"])
	}
	msgs, _ := gotBody["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("应 3 条消息: %v", msgs)
	}
	b1, _ := json.Marshal(msgs[1])
	if strings.Contains(string(b1), "旧思考") {
		t.Errorf("历史不应含思考块: %s", b1)
	}
}

func TestStreamMidStreamError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, strings.Join([]string{
			`data: {"error":{"type":"server_error","message":"boom"}}`,
			``,
		}, "\n"))
		w.(http.Flusher).Flush()
	}))
	defer srv.Close()

	p := New(&config.Config{BaseURL: srv.URL, APIKey: "sk-test", Model: "m"})
	ch, _ := p.Stream(context.Background(), llm.Request{History: history()[:1]})
	evs := collect(ch)
	if len(evs) != 1 || evs[0].Kind != llm.EventError || !strings.Contains(evs[0].Err.Error(), "boom") {
		t.Fatalf("应单个含 boom 的 Error: %+v", evs)
	}
}

// TestToolRoundTrip delta.tool_calls 聚合 + 历史 tool_calls/role:tool 回传。
func TestToolRoundTrip(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, strings.Join([]string{
			`data: {"choices":[{"delta":{"reasoning_content":"要搜内容"}}]}`,
			``,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"grep","arguments":""}}]}}]}`,
			``,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"pat"}}]}}]}`,
			``,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"tern\":\"foo\"}"}}]}}]}`,
			``,
			`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":9,"completion_tokens":5}}`,
			``,
			`data: [DONE]`,
			``,
		}, "\n"))
		w.(http.Flusher).Flush()
	}))
	defer srv.Close()

	hist := []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "搜 foo"}}},
		{Role: llm.RoleAssistant, Blocks: []llm.Block{
			{Kind: llm.BlockText, Text: "我来搜"},
			{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{ID: "call_0", Name: "grep", Input: json.RawMessage(`{"pattern":"foo"}`)}},
		}},
		{Role: llm.RoleUser, Blocks: []llm.Block{
			{Kind: llm.BlockToolResult, ToolResult: &llm.ToolResult{ToolID: "call_0", Name: "grep", Content: "a.go:1:foo", Diff: "local-edit-diff-preview"}},
		}},
	}
	p := New(&config.Config{BaseURL: srv.URL, APIKey: "sk-test", Model: "m"})
	ch, err := p.Stream(context.Background(), llm.Request{
		History: hist,
		Tools:   []llm.ToolDef{{Name: "grep", Description: "search", Schema: json.RawMessage(`{"type":"object"}`)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	evs := collect(ch)
	var done llm.Event
	for _, e := range evs {
		if e.Kind == llm.EventDone {
			done = e
		}
	}
	if done.Message == nil {
		t.Fatalf("缺 Done: %+v", evs)
	}
	var use *llm.ToolUse
	for _, b := range done.Message.Blocks {
		if b.Kind == llm.BlockToolUse {
			use = b.ToolUse
		}
	}
	if use == nil || use.ID != "call_1" || use.Name != "grep" || string(use.Input) != `{"pattern":"foo"}` {
		t.Fatalf("tool_calls 聚合: %+v", done.Message.Blocks)
	}

	// wire:tools 格式;assistant 带 tool_calls(文本与工具同存);tool 结果为 role:"tool"
	tools := gotBody["tools"].([]any)
	t0 := tools[0].(map[string]any)
	if t0["type"] != "function" {
		t.Fatalf("tools wire: %+v", t0)
	}
	fn := t0["function"].(map[string]any)
	if fn["name"] != "grep" || fn["parameters"] == nil {
		t.Fatalf("function def: %+v", fn)
	}
	msgs := gotBody["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("messages: %d %v", len(msgs), msgs)
	}
	b1, _ := json.Marshal(msgs[1])
	if !strings.Contains(string(b1), `"tool_calls"`) || !strings.Contains(string(b1), `"call_0"`) ||
		!strings.Contains(string(b1), `"arguments":"{\"pattern\":\"foo\"}"`) {
		t.Fatalf("assistant tool_calls 回传: %s", b1)
	}
	b2 := msgs[2].(map[string]any)
	if b2["role"] != "tool" || b2["tool_call_id"] != "call_0" || b2["content"] != "a.go:1:foo" {
		t.Fatalf("role:tool 消息: %+v", b2)
	}
	encoded, _ := json.Marshal(b2)
	if strings.Contains(string(encoded), "local-edit-diff-preview") {
		t.Fatalf("local diff was serialized to the model: %s", encoded)
	}
}

// TestDeepSeekToolPatch DeepSeek 端点:工具轮 assistant 消息补 reasoning_content 空字段。
func TestDeepSeekToolPatch(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: [DONE]\n\n")
		w.(http.Flusher).Flush()
	}))
	defer srv.Close()

	hist := []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "问"}}},
		{Role: llm.RoleAssistant, Blocks: []llm.Block{
			{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)}},
		}},
		{Role: llm.RoleUser, Blocks: []llm.Block{
			{Kind: llm.BlockToolResult, ToolResult: &llm.ToolResult{ToolID: "c1", Name: "read", Content: "ok"}},
		}},
	}
	p := New(&config.Config{BaseURL: srv.URL, APIKey: "k", Model: "deepseek-chat"})
	p.deepseek = true // 测试服务器 URL 不含 deepseek,直接置位(URL 识别逻辑由 New 负责)
	ch, _ := p.Stream(context.Background(), llm.Request{History: hist})
	collect(ch)
	b1, _ := json.Marshal(gotBody["messages"].([]any)[1])
	if !strings.Contains(string(b1), `"reasoning_content":""`) {
		t.Fatalf("DeepSeek 工具轮 assistant 应带空 reasoning_content: %s", b1)
	}
}
