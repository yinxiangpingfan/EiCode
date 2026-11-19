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
