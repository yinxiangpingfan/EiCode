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

const respDone = "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"回复\"}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":11,\"output_tokens\":6,\"input_tokens_details\":{\"cached_tokens\":4}}}}\n\n"

// prompt_cache_key 传会话 id;usage 输入总量已含缓存命中。
func TestPromptCacheKeyAndUsage(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, respDone)
		w.(http.Flusher).Flush()
	}))
	defer srv.Close()

	c := &config.Config{BaseURL: srv.URL, APIKey: "sk-test", Model: "gpt-5"}
	ch, err := New(c).Stream(context.Background(), llm.Request{History: history(), CacheKey: "sess-3"})
	if err != nil {
		t.Fatal(err)
	}
	evs := collect(ch)
	if got, ok := gotBody["prompt_cache_key"].(string); !ok || got != "sess-3" {
		t.Fatalf("prompt_cache_key 应传会话 id: %+v", gotBody["prompt_cache_key"])
	}
	if len(evs) != 2 || evs[1].Kind != llm.EventDone {
		t.Fatalf("事件不符: %+v", evs)
	}
	u := evs[1].Usage
	if u.InputTokens != 11 || u.CachedTokens != 4 || u.CacheWriteTokens != 0 {
		t.Fatalf("usage 口径: %+v", u)
	}
	if !strings.Contains(respDone, "response.completed") {
		t.Fatal("样本自检")
	}
}
