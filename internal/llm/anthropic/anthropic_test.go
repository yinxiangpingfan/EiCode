package anthropic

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

func sseServer(t *testing.T, check func(r *http.Request) (int, string)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status, body := check(r)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(status)
		io.WriteString(w, body)
		w.(http.Flusher).Flush()
	}))
}

func history() []llm.Message {
	return []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "上一问"}}},
		{Role: llm.RoleAssistant, Blocks: []llm.Block{
			{Kind: llm.BlockThinking, Text: "旧思考(应被剔除)"},
			{Kind: llm.BlockText, Text: "上一答"},
		}},
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "这一问"}}},
	}
}

func cfg(base string) *config.Config {
	return &config.Config{
		Provider: config.ProviderAnthropic,
		Model:    "claude-sonnet-4",
		BaseURL:  base,
		APIKey:   "sk-test",
		Thinking: config.Thinking{Enabled: true, BudgetTokens: 4096},
	}
}

func collect(ch <-chan llm.Event) []llm.Event {
	var evs []llm.Event
	for ev := range ch {
		evs = append(evs, ev)
	}
	return evs
}

func TestStreamThinkingAndText(t *testing.T) {
	var gotBody map[string]any
	srv := sseServer(t, func(r *http.Request) (int, string) {
		if got := r.Header.Get("x-api-key"); got != "sk-test" {
			t.Errorf("x-api-key 不符: %q", got)
		}
		if got := r.Header.Get("anthropic-version"); got != apiVersion {
			t.Errorf("anthropic-version 不符: %q", got)
		}
		if r.URL.Path != "/v1/messages" {
			t.Errorf("路径不符: %s", r.URL.Path)
		}
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &gotBody)
		return 200, strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":5}}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"让我想想"}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"你好"}}`,
			``,
			`event: message_delta`,
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":42}}`,
			``,
			`event: message_stop`,
			`data: {"type":"message_stop"}`,
			``,
			`event: ping`,
			`data: {"type":"ping"}`,
			``,
		}, "\n")
	})
	defer srv.Close()

	ch, err := New(cfg(srv.URL)).Stream(context.Background(), llm.Request{History: history()})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	evs := collect(ch)
	if len(evs) != 3 {
		t.Fatalf("应 3 个事件,得到 %d: %+v", len(evs), evs)
	}
	if evs[0].Kind != llm.EventThinkingDelta || evs[0].Text != "让我想想" {
		t.Errorf("事件0 不符: %+v", evs[0])
	}
	if evs[1].Kind != llm.EventTextDelta || evs[1].Text != "你好" {
		t.Errorf("事件1 不符: %+v", evs[1])
	}
	d := evs[2]
	if d.Kind != llm.EventDone {
		t.Fatalf("事件2 应为 Done: %+v", d)
	}
	if d.Usage.InputTokens != 10 || d.Usage.OutputTokens != 42 || d.Usage.CachedTokens != 5 {
		t.Errorf("usage 不符: %+v", d.Usage)
	}
	if d.Message == nil || len(d.Message.Blocks) != 2 ||
		d.Message.Blocks[0].Kind != llm.BlockThinking || d.Message.Blocks[0].Text != "让我想想" ||
		d.Message.Blocks[1].Kind != llm.BlockText || d.Message.Blocks[1].Text != "你好" {
		t.Errorf("聚合消息不符: %+v", d.Message)
	}

	// 请求体断言
	if gotBody["stream"] != true {
		t.Errorf("stream 应为 true")
	}
	th, _ := gotBody["thinking"].(map[string]any)
	if th == nil || th["type"] != "enabled" || th["budget_tokens"] != float64(4096) {
		t.Errorf("thinking 配置不符: %+v", gotBody["thinking"])
	}
	if gotBody["max_tokens"] != float64(4096+8192) {
		t.Errorf("max_tokens 应为 budget+8192: %v", gotBody["max_tokens"])
	}
	msgs, _ := gotBody["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("应 3 条消息: %v", msgs)
	}
	// 第二条(assistant)内容不应包含旧思考块
	b2, _ := json.Marshal(msgs[1])
	if strings.Contains(string(b2), "旧思考") {
		t.Errorf("历史中不应包含思考块: %s", b2)
	}
}

func TestStreamHTTPError(t *testing.T) {
	srv := sseServer(t, func(r *http.Request) (int, string) {
		return 401, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`
	})
	defer srv.Close()

	ch, err := New(cfg(srv.URL)).Stream(context.Background(), llm.Request{History: history()})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	evs := collect(ch)
	if len(evs) != 1 || evs[0].Kind != llm.EventError {
		t.Fatalf("应单个 Error 事件: %+v", evs)
	}
	if evs[0].Err == nil || !strings.Contains(evs[0].Err.Error(), "401") {
		t.Errorf("错误应含 401: %v", evs[0].Err)
	}
}

func TestStreamErrorEvent(t *testing.T) {
	srv := sseServer(t, func(r *http.Request) (int, string) {
		return 200, strings.Join([]string{
			`event: error`,
			`data: {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`,
			``,
		}, "\n")
	})
	defer srv.Close()

	ch, _ := New(cfg(srv.URL)).Stream(context.Background(), llm.Request{History: history()})
	evs := collect(ch)
	if len(evs) < 1 || evs[0].Kind != llm.EventError || !strings.Contains(evs[0].Err.Error(), "Overloaded") {
		t.Fatalf("应 Error 事件含 Overloaded: %+v", evs)
	}
}

func TestStreamEmptyHistory(t *testing.T) {
	_, err := New(cfg("http://x")).Stream(context.Background(), llm.Request{})
	if err == nil || !strings.Contains(err.Error(), "历史为空") {
		t.Fatalf("空历史应报错: %v", err)
	}
}

func TestThinkingDisabled(t *testing.T) {
	var gotBody map[string]any
	srv := sseServer(t, func(r *http.Request) (int, string) {
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &gotBody)
		return 200, strings.Join([]string{
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`,
			``,
			`data: {"type":"message_stop"}`,
			``,
		}, "\n")
	})
	defer srv.Close()

	c := cfg(srv.URL)
	c.Thinking = config.Thinking{}
	ch, err := New(c).Stream(context.Background(), llm.Request{History: history()})
	if err != nil {
		t.Fatal(err)
	}
	collect(ch)
	if _, exists := gotBody["thinking"]; exists {
		t.Errorf("未开启思考时不应有 thinking 字段: %v", gotBody["thinking"])
	}
	if gotBody["max_tokens"] != float64(8192) {
		t.Errorf("默认 max_tokens 应为 8192: %v", gotBody["max_tokens"])
	}
}
