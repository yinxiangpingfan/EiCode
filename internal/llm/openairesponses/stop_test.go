// stop_test.go instructions 传递与 response.incomplete 截断测试。
package openairesponses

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

func respCfg(base string) *config.Config {
	return &config.Config{
		Provider: config.ProviderOpenAIResponses, Model: "gpt-test",
		BaseURL: base, APIKey: "sk-test",
	}
}

func respHistory() []llm.Message {
	return []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "这一问"}}},
	}
}

func TestInstructionsPassedNatively(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n")
		w.(http.Flusher).Flush()
	}))
	defer srv.Close()
	ch, err := New(respCfg(srv.URL)).Stream(context.Background(), llm.Request{
		History: respHistory(),
		System:  "You are EiCode in plan mode.",
	})
	if err != nil {
		t.Fatal(err)
	}
	for range ch {
	}
	if got, _ := gotBody["instructions"].(string); got != "You are EiCode in plan mode." {
		t.Fatalf("instructions 字段: %v", gotBody["instructions"])
	}
}

// TestIncompleteIsTruncated response.completed 带工具调用不算显式结束;
// response.incomplete 才是服务商报告的截断,交付部分消息 + StopTruncated。
func TestIncompleteIsTruncated(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		payload := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"半段\"}\n\n" +
			"data: {\"type\":\"response.incomplete\",\"response\":{\"incomplete_details\":{\"reason\":\"max_output_tokens\"}}}\n\n"
		io.WriteString(w, payload)
		w.(http.Flusher).Flush()
	}))
	defer srv.Close()
	ch, err := New(respCfg(srv.URL)).Stream(context.Background(), llm.Request{History: respHistory()})
	if err != nil {
		t.Fatal(err)
	}
	var last llm.Event
	for ev := range ch {
		last = ev
	}
	if last.Kind != llm.EventDone || last.Stop != llm.StopTruncated || last.StopReason != "max_output_tokens" {
		t.Fatalf("应交付截断信号与原因: %+v", last)
	}
	if last.Message == nil || last.Message.Text() != "半段" {
		t.Fatalf("应保留部分消息: %+v", last.Message)
	}
}

func TestMaxOutputTokensPassed(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n")
		w.(http.Flusher).Flush()
	}))
	defer srv.Close()

	cfg := respCfg(srv.URL)
	cfg.MaxOutputTokens = 24000
	ch, err := New(cfg).Stream(context.Background(), llm.Request{History: respHistory()})
	if err != nil {
		t.Fatal(err)
	}
	for range ch {
	}
	if gotBody["max_output_tokens"] != float64(24000) {
		t.Fatalf("cfg max_output_tokens 应为 24000: %v", gotBody["max_output_tokens"])
	}

	gotBody = nil
	ch, err = New(cfg).Stream(context.Background(), llm.Request{History: respHistory(), MaxTokens: 32000})
	if err != nil {
		t.Fatal(err)
	}
	for range ch {
	}
	if gotBody["max_output_tokens"] != float64(32000) {
		t.Fatalf("req.MaxTokens 应优先于 cfg: %v", gotBody["max_output_tokens"])
	}
}
