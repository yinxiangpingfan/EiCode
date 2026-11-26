package anthropic

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"eicode/internal/llm"
)

// png1x1 一张 1x1 的透明 PNG。
var png1x1 = []byte{
	0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 0x0d, 'I', 'H', 'D', 'R',
	0, 0, 0, 1, 0, 0, 0, 1, 8, 6, 0, 0, 0, 0x1f, 0x15, 0xc4, 0x89,
	0, 0, 0, 0x0d, 'I', 'D', 'A', 'T', 0x78, 0x9c, 0x63, 0, 1, 0, 0, 5, 1, 1, 0x0d, 0x0a, 0x2d, 0xb4,
	0, 0, 0, 0, 'I', 'E', 'N', 'D', 0xae, 0x42, 0x60, 0x82,
}

// imageHistory 带工具结果的历史:助手调用 shot,工具返回文本(可选一张图)。
func imageHistory(withImage bool) []llm.Message {
	tr := &llm.ToolResult{ToolID: "toolu_1", Name: "shot", Content: "screenshot taken"}
	if withImage {
		tr.Images = []llm.Image{{MIMEType: "image/png", Data: png1x1}}
	}
	return []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "截图"}}},
		{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{ID: "toolu_1", Name: "shot", Input: json.RawMessage(`{}`)}}}},
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockToolResult, ToolResult: tr}}},
	}
}

// dig 按路径取解码后的 JSON(字符串键取对象字段,整数取数组下标)。
func dig(t *testing.T, v any, path ...any) any {
	t.Helper()
	for _, p := range path {
		switch key := p.(type) {
		case string:
			m, ok := v.(map[string]any)
			if !ok {
				t.Fatalf("path %v: 不是对象: %T", path, v)
			}
			v = m[key]
		case int:
			a, ok := v.([]any)
			if !ok || key >= len(a) {
				t.Fatalf("path %v: 不是数组或越界: %T", path, v)
			}
			v = a[key]
		}
	}
	return v
}

func TestToolResultImagesEncodedAsBlocks(t *testing.T) {
	for _, withImage := range []bool{false, true} {
		var body map[string]any
		srv := sseServer(t, func(r *http.Request) (int, string) {
			b, _ := io.ReadAll(r.Body)
			json.Unmarshal(b, &body)
			return 200, strings.Join([]string{
				`event: message_start`, `data: {"type":"message_start","message":{"usage":{"input_tokens":1}}}`, ``,
				`event: message_delta`, `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}}`, ``,
				`event: message_stop`, `data: {"type":"message_stop"}`, ``,
			}, "\n")
		})
		ch, err := New(cfg(srv.URL)).Stream(context.Background(), llm.Request{History: imageHistory(withImage)})
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		for range ch {
		}
		srv.Close()
		content := dig(t, body, "messages", 2, "content", 0, "content")
		if !withImage {
			if s, ok := content.(string); !ok || s != "screenshot taken" {
				t.Fatalf("没有图片时应是纯文本: %#v", content)
			}
			continue
		}
		if typ := dig(t, body, "messages", 2, "content", 0, "type"); typ != "tool_result" {
			t.Fatalf("块类型: %v", typ)
		}
		if typ := dig(t, content, 0, "type"); typ != "text" {
			t.Fatalf("首块应为文本: %#v", content)
		}
		if typ := dig(t, content, 1, "type"); typ != "image" {
			t.Fatalf("次块应为图片: %#v", content)
		}
		if mt := dig(t, content, 1, "source", "media_type"); mt != "image/png" ||
			dig(t, content, 1, "source", "data") != base64.StdEncoding.EncodeToString(png1x1) {
			t.Fatalf("图片源不符: %#v", dig(t, content, 1, "source"))
		}
	}
}
