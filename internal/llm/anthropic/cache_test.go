package anthropic

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"eicode/internal/llm"
)

const doneSSE = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10,\"cache_read_input_tokens\":5,\"cache_creation_input_tokens\":20}}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\"}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"好\"}}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":7}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"

// 顶层 cache_control(自动模式)必须随请求发送;usage 三项齐全,口径统一。
func TestTopLevelCacheControlAndUsage(t *testing.T) {
	var gotBody map[string]any
	srv := sseServer(t, func(r *http.Request) (int, string) {
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &gotBody)
		return 200, doneSSE
	})
	defer srv.Close()

	ch, err := New(cfg(srv.URL)).Stream(context.Background(), llm.Request{History: history(), CacheKey: "sess-7"})
	if err != nil {
		t.Fatal(err)
	}
	evs := collect(ch)
	if len(evs) != 2 || evs[1].Kind != llm.EventDone {
		t.Fatalf("事件不符: %+v", evs)
	}
	cc, ok := gotBody["cache_control"].(map[string]any)
	if !ok || cc["type"] != "ephemeral" {
		t.Fatalf("顶层 cache_control 缺失: %+v", gotBody["cache_control"])
	}
	// anthropic 无 prompt_cache_key;会话键只用于 OpenAI 系
	if _, has := gotBody["prompt_cache_key"]; has {
		t.Fatal("anthropic 不应发送 prompt_cache_key")
	}
	u := evs[1].Usage
	if u.InputTokens != 35 || u.CachedTokens != 5 || u.CacheWriteTokens != 20 {
		t.Fatalf("usage 口径(总量=10+5+20,读 5,写 20): %+v", u)
	}
}

// anthropic 请求拼书顺序:tools 在 system 前(协议决定),缓存前缀由内容稳定性保证。
func TestRequestShapeStable(t *testing.T) {
	var gotBody map[string]any
	srv := sseServer(t, func(r *http.Request) (int, string) {
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &gotBody)
		return 200, doneSSE
	})
	defer srv.Close()

	ch, err := New(cfg(srv.URL)).Stream(context.Background(), llm.Request{
		History: history(), System: "# Identity\n\nstable",
		Tools:   []llm.ToolDef{{Name: "read", Description: "d", Schema: json.RawMessage(`{"type":"object"}`)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	collect(ch)
	if _, ok := gotBody["system"].(string); !ok || !strings.HasPrefix(gotBody["system"].(string), "# Identity") {
		t.Fatalf("system 应原样传递: %+v", gotBody["system"])
	}
	tools, ok := gotBody["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("tools 应传递: %+v", gotBody["tools"])
	}
}
