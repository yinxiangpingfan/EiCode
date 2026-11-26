package openaichat

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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
	tr := &llm.ToolResult{ToolID: "call_1", Name: "shot", Content: "screenshot taken"}
	if withImage {
		tr.Images = []llm.Image{{MIMEType: "image/png", Data: png1x1}}
	}
	return []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "截图"}}},
		{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{ID: "call_1", Name: "shot", Input: json.RawMessage(`{}`)}}}},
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

func TestToolResultImagesEncodedAsParts(t *testing.T) {
	for _, withImage := range []bool{false, true} {
		var body map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			json.Unmarshal(b, &body)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(chatDone))
		}))
		ch, err := New(cfgChat(srv.URL)).Stream(context.Background(), llm.Request{History: imageHistory(withImage)})
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		for range ch {
		}
		srv.Close()
		content := dig(t, body, "messages", 2, "content")
		if !withImage {
			if s, ok := content.(string); !ok || s != "screenshot taken" {
				t.Fatalf("没有图片时应是纯文本: %#v", content)
			}
			continue
		}
		if role := dig(t, body, "messages", 2, "role"); role != "tool" {
			t.Fatalf("角色: %v", role)
		}
		if typ := dig(t, content, 0, "type"); typ != "text" {
			t.Fatalf("首片段应为文本: %#v", content)
		}
		if typ := dig(t, content, 1, "type"); typ != "image_url" {
			t.Fatalf("次片段应为 image_url: %#v", content)
		}
		if url := dig(t, content, 1, "image_url", "url"); url != "data:image/png;base64,"+base64.StdEncoding.EncodeToString(png1x1) {
			t.Fatalf("data URL 不符: %v", url)
		}
	}
}
