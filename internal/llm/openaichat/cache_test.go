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

func cfgChat(base string) *config.Config {
	return &config.Config{Provider: config.ProviderOpenAI, Model: "gpt-test", BaseURL: base, APIKey: "sk-test"}
}

const chatDone = "data: {\"choices\":[{\"delta\":{\"content\":\"好\"},\"finish_reason\":\"stop\"}]}\n\ndata: {\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":8,\"prompt_tokens_details\":{\"cached_tokens\":64}}}\n\ndata: [DONE]\n\n"

// prompt_cache_key 传会话 id;usage 口径:输入总量已含缓存命中。
func TestPromptCacheKeyAndUsage(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, chatDone)
	}))
	defer srv.Close()

	ch, err := New(cfgChat(srv.URL)).Stream(context.Background(), llm.Request{History: history(), CacheKey: "sess-9"})
	if err != nil {
		t.Fatal(err)
	}
	evs := collect(ch)
	if got, ok := gotBody["prompt_cache_key"].(string); !ok || got != "sess-9" {
		t.Fatalf("prompt_cache_key 应传会话 id: %+v", gotBody["prompt_cache_key"])
	}
	if len(evs) < 2 {
		t.Fatalf("事件不足: %+v", evs)
	}
	d := evs[len(evs)-1]
	if d.Kind != llm.EventDone {
		t.Fatalf("末事件应为 Done: %+v", d)
	}
	if d.Usage.InputTokens != 100 || d.Usage.CachedTokens != 64 || d.Usage.CacheWriteTokens != 0 {
		t.Fatalf("usage 口径(prompt_tokens 已含缓存): %+v", d.Usage)
	}
}

// 未设置 CacheKey 时不发送该字段(兼容端点)。
func TestNoCacheKeyOmitted(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, chatDone)
	}))
	defer srv.Close()

	ch, err := New(cfgChat(srv.URL)).Stream(context.Background(), llm.Request{History: history()})
	if err != nil {
		t.Fatal(err)
	}
	collect(ch)
	if _, has := gotBody["prompt_cache_key"]; has {
		t.Fatal("空 CacheKey 不应发送 prompt_cache_key")
	}
}
