// stop_test.go finish_reason 归一化与 system 消息传递测试。
package openaichat

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"eicode/internal/config"
	"eicode/internal/llm"
)

func chatCfg(base string) *config.Config {
	return &config.Config{
		Provider: config.ProviderOpenAI, Model: "gpt-test",
		BaseURL: base, APIKey: "sk-test",
	}
}

func chatHistory() []llm.Message {
	return []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "这一问"}}},
	}
}

func TestFinishReasonNormalization(t *testing.T) {
	cases := map[string]llm.StopKind{
		"stop":           llm.StopEndTurn,
		"length":         llm.StopTruncated,
		"content_filter": llm.StopTruncated,
		"tool_calls":     llm.StopToolUse,
		"function_call":  llm.StopToolUse,
		"":               llm.StopUnspecified,
	}
	for reason, want := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			payload := "data: {\"choices\":[{\"delta\":{\"content\":\"答\"},\"finish_reason\":null}]}\n\n"
			if reason != "" {
				payload += "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"" + reason + "\"}]}\n\n"
			}
			payload += "data: [DONE]\n\n"
			io.WriteString(w, payload)
			w.(http.Flusher).Flush()
		}))
		ch, err := New(chatCfg(srv.URL)).Stream(context.Background(), llm.Request{History: chatHistory()})
		if err != nil {
			t.Fatal(err)
		}
		var last llm.Event
		for ev := range ch {
			last = ev
		}
		if last.Kind != llm.EventDone {
			t.Fatalf("%s: 应 Done 结束: %+v", reason, last)
		}
		if last.Stop != want {
			t.Fatalf("%s: 期望 %v 得到 %v", reason, want, last.Stop)
		}
		if last.StopReason != reason {
			t.Fatalf("%s: StopReason 期望 %q 得到 %q", reason, reason, last.StopReason)
		}
		srv.Close()
	}
}

func TestMaxTokensPassed(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: [DONE]\n\n")
		w.(http.Flusher).Flush()
	}))
	defer srv.Close()

	cfg := chatCfg(srv.URL)
	cfg.MaxOutputTokens = 16384
	ch, err := New(cfg).Stream(context.Background(), llm.Request{History: chatHistory()})
	if err != nil {
		t.Fatal(err)
	}
	for range ch {
	}
	if gotBody["max_tokens"] != float64(16384) {
		t.Fatalf("cfg max_tokens 应为 16384: %v", gotBody["max_tokens"])
	}

	gotBody = nil
	ch, err = New(cfg).Stream(context.Background(), llm.Request{History: chatHistory(), MaxTokens: 32000})
	if err != nil {
		t.Fatal(err)
	}
	for range ch {
	}
	if gotBody["max_tokens"] != float64(32000) {
		t.Fatalf("req.MaxTokens 应优先于 cfg: %v", gotBody["max_tokens"])
	}
}

func TestSystemPassedAsFirstMessage(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: [DONE]\n\n")
		w.(http.Flusher).Flush()
	}))
	defer srv.Close()
	ch, err := New(chatCfg(srv.URL)).Stream(context.Background(), llm.Request{
		History: chatHistory(),
		System:  "You are EiCode in plan mode.",
	})
	if err != nil {
		t.Fatal(err)
	}
	for range ch {
	}
	msgs, _ := gotBody["messages"].([]any)
	if len(msgs) == 0 {
		t.Fatalf("messages 缺失: %v", gotBody)
	}
	first, _ := msgs[0].(map[string]any)
	if first["role"] != "system" || first["content"] != "You are EiCode in plan mode." {
		t.Fatalf("首条应为 system: %v", first)
	}
}
