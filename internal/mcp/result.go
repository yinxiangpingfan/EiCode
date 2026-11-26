package mcp

import (
	"encoding/json"
	"fmt"
	"strings"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// callResult 把 tools/call 的应答映射为文本结果:文本块拼接;图片、音频与二进制资源
// 以占位符表示(工具结果只承载文本);没有文本块时输出 structuredContent 的 JSON;
// isError 透传为失败。直连工具与脚本内调用共用。
func callResult(res *sdkmcp.CallToolResult) Result {
	var parts []string
	for _, c := range res.Content {
		switch v := c.(type) {
		case *sdkmcp.TextContent:
			if v.Text != "" {
				parts = append(parts, v.Text)
			}
		case *sdkmcp.ImageContent:
			parts = append(parts, fmt.Sprintf("[image: %s, %s 未展示]", mimeOr(v.MIMEType, "image"), humanSize(len(v.Data))))
		case *sdkmcp.AudioContent:
			parts = append(parts, fmt.Sprintf("[audio: %s, %s 未展示]", mimeOr(v.MIMEType, "audio"), humanSize(len(v.Data))))
		case *sdkmcp.EmbeddedResource:
			if v.Resource == nil {
				continue
			}
			r := v.Resource
			switch {
			case r.Text != "":
				parts = append(parts, r.Text)
			case len(r.Blob) > 0:
				parts = append(parts, fmt.Sprintf("[resource: %s (%s, %s) 未展示]", r.URI, mimeOr(r.MIMEType, "binary"), humanSize(len(r.Blob))))
			default:
				parts = append(parts, "[resource: "+r.URI+"]")
			}
		case *sdkmcp.ResourceLink:
			link := "[resource link: " + v.URI
			if v.Name != "" || v.Title != "" {
				link += " · " + v.Title + v.Name
			}
			parts = append(parts, link+"]")
		default:
			parts = append(parts, fmt.Sprintf("[%T 内容未展示]", c))
		}
	}
	text := strings.Join(parts, "\n")
	if text == "" && res.StructuredContent != nil {
		if b, err := json.MarshalIndent(res.StructuredContent, "", "  "); err == nil {
			text = string(b)
		}
	}
	return Result{Text: text, IsError: res.IsError}
}

func mimeOr(mime, fallback string) string {
	if mime == "" {
		return fallback
	}
	return mime
}

func humanSize(n int) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
