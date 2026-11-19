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
	cases := []struct{ budget uint; want string }{
		{2048, "low"}, {4095, "low"}, {4096, "medium"}, {16383, "medium"}, {16384, "high"}, {32768, "high"},
	}
	for _, c := range cases {
		if got := effort(c.budget); got != c.want {
			t.Errorf("effort(%d) = %s, want %s", c.budget, got, c.want)
		}
	}
}
