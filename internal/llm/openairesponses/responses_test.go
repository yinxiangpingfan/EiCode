package openairesponses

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

func TestStreamSummaryAndUsage(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer sk-test" {
			t.Errorf("Authorization 不符: %q", got)
		}
		if r.URL.Path != "/v1/responses" {
			t.Errorf("路径不符: %s", r.URL.Path)
		}
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, strings.Join([]string{
			`event: response.reasoning_summary_text.delta`,
			`data: {"type":"response.reasoning_summary_text.delta","delta":"摘要"}`,
			``,
			`event: response.output_text.delta`,
			`data: {"type":"response.output_text.delta","delta":"回复"}`,
			``,
			`event: response.completed`,
			`data: {"type":"response.completed","response":{"usage":{"input_tokens":11,"output_tokens":6,"input_tokens_details":{"cached_tokens":1}}}}`,
			``,
		}, "\n"))
		w.(http.Flusher).Flush()
	}))
	defer srv.Close()

	c := &config.Config{BaseURL: srv.URL, APIKey: "sk-test", Model: "gpt-5",
		Thinking: config.Thinking{Enabled: true, BudgetTokens: 8192}}
	ch, err := New(c).Stream(context.Background(), llm.Request{History: history()})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	evs := collect(ch)
	if len(evs) != 3 {
		t.Fatalf("应 3 个事件,得到 %d: %+v", len(evs), evs)
	}
	if evs[0].Kind != llm.EventThinkingDelta || evs[0].Text != "摘要" {
		t.Errorf("事件0 不符: %+v", evs[0])
	}
	if evs[1].Kind != llm.EventTextDelta || evs[1].Text != "回复" {
		t.Errorf("事件1 不符: %+v", evs[1])
	}
	d := evs[2]
	if d.Kind != llm.EventDone {
		t.Fatalf("事件2 应为 Done: %+v", d)
	}
	if d.Usage.InputTokens != 11 || d.Usage.OutputTokens != 6 || d.Usage.CachedTokens != 1 {
		t.Errorf("usage 不符: %+v", d.Usage)
	}
	if d.Message == nil || len(d.Message.Blocks) != 2 ||
		d.Message.Blocks[0].Text != "摘要" || d.Message.Blocks[1].Text != "回复" {
		t.Errorf("聚合消息不符: %+v", d.Message)
	}

	// 请求体断言
	if gotBody["stream"] != true || gotBody["store"] != false {
		t.Errorf("stream/store 不符: %v / %v", gotBody["stream"], gotBody["store"])
	}
	rz, _ := gotBody["reasoning"].(map[string]any)
	if rz == nil || rz["effort"] != "medium" || rz["summary"] != "auto" {
		t.Errorf("reasoning 配置不符(budget 8192 应折算 medium): %+v", gotBody["reasoning"])
	}
	input, _ := gotBody["input"].([]any)
	if len(input) != 3 {
		t.Fatalf("应 3 条 input: %v", input)
	}
	first, _ := input[0].(map[string]any)
	if first["role"] != "user" {
		t.Errorf("首条 role 应为 user: %v", first)
	}
	cp, _ := first["content"].([]any)
	part, _ := cp[0].(map[string]any)
	if part["type"] != "input_text" {
		t.Errorf("用户内容类型应为 input_text: %v", part)
	}
	second, _ := input[1].(map[string]any)
	cp2, _ := second["content"].([]any)
	part2, _ := cp2[0].(map[string]any)
	if part2["type"] != "output_text" {
		t.Errorf("助手内容类型应为 output_text: %v", part2)
	}
	b1, _ := json.Marshal(input[1])
	if strings.Contains(string(b1), "旧思考") {
		t.Errorf("历史不应含思考块: %s", b1)
	}
}

func TestStreamFailed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, strings.Join([]string{
			`event: response.failed`,
			`data: {"type":"response.failed","response":{"error":{"code":"rate_limit_exceeded","message":"too fast"}}}`,
			``,
		}, "\n"))
		w.(http.Flusher).Flush()
	}))
	defer srv.Close()

	p := New(&config.Config{BaseURL: srv.URL, APIKey: "sk-test", Model: "m"})
	ch, _ := p.Stream(context.Background(), llm.Request{History: history()[:1]})
	evs := collect(ch)
	if len(evs) != 1 || evs[0].Kind != llm.EventError || !strings.Contains(evs[0].Err.Error(), "too fast") {
		t.Fatalf("应单个含 too fast 的 Error: %+v", evs)
	}
}

func TestEffortMapping(t *testing.T) {
	cases := []struct {
		budget uint
		want   string
	}{
		{2048, "low"}, {4095, "low"}, {4096, "medium"}, {16383, "medium"}, {16384, "high"}, {32768, "high"},
	}
	for _, c := range cases {
		if got := effort(c.budget); got != c.want {
			t.Errorf("effort(%d) = %s, want %s", c.budget, got, c.want)
		}
	}
}

// TestToolRoundTrip function_call 流式聚合 + 历史 function_call/output 回传 + encrypted reasoning。
func TestToolRoundTrip(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, strings.Join([]string{
			`event: response.output_item.added`,
			`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"read","arguments":""}}`,
			``,
			`event: response.function_call_arguments.delta`,
			`data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"{\"path\""}`,
			``,
			`event: response.function_call_arguments.delta`,
			`data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":":\"a.go\"}"}`,
			``,
			`event: response.completed`,
			`data: {"type":"response.completed","response":{"usage":{"input_tokens":15,"output_tokens":8},"output":[{"type":"reasoning","id":"rs_9","summary":[{"type":"summary_text","text":"思考"}],"encrypted_content":"ENC-PAYLOAD"},{"type":"function_call","id":"fc_1","call_id":"call_1","name":"read","arguments":"{\"path\":\"a.go\"}"}]}}`,
			``,
		}, "\n"))
		w.(http.Flusher).Flush()
	}))
	defer srv.Close()

	hist := []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "读 a.go"}}},
		{Role: llm.RoleAssistant, Blocks: []llm.Block{
			{Kind: llm.BlockThinking, Text: "旧思考", Signature: `{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"旧"}],"encrypted_content":"ENC-OLD"}`},
			{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{ID: "call_0", Name: "glob", Input: json.RawMessage(`{"pattern":"**/*.go"}`)}},
		}},
		{Role: llm.RoleUser, Blocks: []llm.Block{
			{Kind: llm.BlockToolResult, ToolResult: &llm.ToolResult{ToolID: "call_0", Name: "glob", Content: "a.go", Diff: "local-edit-diff-preview"}},
		}},
	}
	c := &config.Config{BaseURL: srv.URL, APIKey: "sk-test", Model: "gpt-5",
		Thinking: config.Thinking{Enabled: true, BudgetTokens: 8192}}
	ch, err := New(c).Stream(context.Background(), llm.Request{
		History: hist,
		Tools:   []llm.ToolDef{{Name: "read", Description: "read", Schema: json.RawMessage(`{"type":"object"}`)}},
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
	var sig string
	for _, b := range done.Message.Blocks {
		if b.Kind == llm.BlockToolUse {
			use = b.ToolUse
		}
		if b.Kind == llm.BlockThinking && b.Signature != "" {
			sig = b.Signature
		}
	}
	if use == nil || use.ID != "call_1" || use.Name != "read" || string(use.Input) != `{"path":"a.go"}` {
		t.Fatalf("function_call 聚合: %+v", done.Message.Blocks)
	}
	if !strings.Contains(sig, "ENC-PAYLOAD") || strings.Contains(sig, "rs_9") {
		t.Fatalf("encrypted reasoning 应剥 id 存 Signature: %s", sig)
	}

	// wire 断言
	if inc, _ := gotBody["include"].([]any); len(inc) != 1 || inc[0] != "reasoning.encrypted_content" {
		t.Fatalf("include: %v", gotBody["include"])
	}
	tools := gotBody["tools"].([]any)
	t0 := tools[0].(map[string]any)
	if t0["type"] != "function" || t0["strict"] != false {
		t.Fatalf("tools wire: %+v", t0)
	}
	input := gotBody["input"].([]any)
	if len(input) != 4 {
		b, _ := json.Marshal(input)
		t.Fatalf("input 应 4 条(user/reasoning/function_call/output): %s", b)
	}
	b1, _ := json.Marshal(input[1])
	if !strings.Contains(string(b1), `"reasoning"`) || !strings.Contains(string(b1), "ENC-OLD") || strings.Contains(string(b1), "rs_1") {
		t.Fatalf("reasoning 回传应剥 id: %s", b1)
	}
	b2, _ := json.Marshal(input[2])
	if !strings.Contains(string(b2), `"function_call"`) || !strings.Contains(string(b2), "call_0") {
		t.Fatalf("function_call 回传: %s", b2)
	}
	b3, _ := json.Marshal(input[3])
	if !strings.Contains(string(b3), `"function_call_output"`) || !strings.Contains(string(b3), "a.go") {
		t.Fatalf("function_call_output 回传: %s", b3)
	}
	if strings.Contains(string(b3), "local-edit-diff-preview") {
		t.Fatalf("local diff was serialized to the model: %s", b3)
	}
}

// TestReasoningWithoutContentSkipped 无 encrypted_content 且 summary 无文本的 reasoning item 不回传。
func TestReasoningWithoutContentSkipped(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{}}\n\n")
		w.(http.Flusher).Flush()
	}))
	defer srv.Close()

	hist := []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "问"}}},
		{Role: llm.RoleAssistant, Blocks: []llm.Block{
			{Kind: llm.BlockThinking, Text: "空壳", Signature: `{"type":"reasoning","id":"rs_2","summary":[]}`},
			{Kind: llm.BlockText, Text: "答"},
		}},
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "再问"}}},
	}
	c := &config.Config{BaseURL: srv.URL, APIKey: "sk-test", Model: "m",
		Thinking: config.Thinking{Enabled: true, BudgetTokens: 8192}}
	ch, _ := New(c).Stream(context.Background(), llm.Request{History: hist})
	collect(ch)
	input := gotBody["input"].([]any)
	if len(input) != 3 {
		b, _ := json.Marshal(input)
		t.Fatalf("空 reasoning item 应跳过: %s", b)
	}
	for _, it := range input {
		b, _ := json.Marshal(it)
		if strings.Contains(string(b), "reasoning") {
			t.Fatalf("无内容 reasoning 不应回传: %s", b)
		}
	}
}
