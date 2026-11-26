package mcp

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"eicode/internal/tool"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// 图片上限:每张 ≤ 5 MB(解码后)、每次结果 ≤ 20 张且总量 ≤ 16 MB;超出的以文字占位符表示。
const (
	MaxImageBytes      = 5 << 20
	MaxImagesPerResult = 20
	MaxImageTotalBytes = 16 << 20
)

// callResult 把 tools/call 的应答映射为结果:文本块拼接;图片解码后进入 Images 并写一份
// 临时副本,文本里对每张图有一行带路径的占位说明;音频与二进制资源以占位符表示;
// 没有文本块时输出 structuredContent 的 JSON;isError 透传为失败。直连工具与脚本内调用共用。
func callResult(res *sdkmcp.CallToolResult, imageDir string) Result {
	var parts []string
	var images []tool.Image
	total := 0
	for _, c := range res.Content {
		switch v := c.(type) {
		case *sdkmcp.TextContent:
			if v.Text != "" {
				parts = append(parts, v.Text)
			}
		case *sdkmcp.ImageContent:
			img, line, ok := decodeImage(v, imageDir, len(images), total)
			if ok {
				images = append(images, img)
				total += len(img.Data)
			}
			parts = append(parts, line)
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
	return Result{Text: text, Images: images, IsError: res.IsError}
}

// decodeImage 解码一张图片并写临时副本;超限时返回占位行而不产出图片。
func decodeImage(v *sdkmcp.ImageContent, imageDir string, index, totalSoFar int) (tool.Image, string, bool) {
	mime := mimeOr(v.MIMEType, "image")
	data, err := base64.StdEncoding.DecodeString(string(v.Data))
	omit := ""
	switch {
	case err != nil:
		omit = "invalid base64"
	case len(data) > MaxImageBytes:
		omit = fmt.Sprintf("%s exceeds the %s limit", humanSize(len(data)), humanSize(MaxImageBytes))
	case index >= MaxImagesPerResult:
		omit = fmt.Sprintf("more than %d images in one result", MaxImagesPerResult)
	case totalSoFar+len(data) > MaxImageTotalBytes:
		omit = fmt.Sprintf("images exceed the %s total limit", humanSize(MaxImageTotalBytes))
	}
	if omit != "" {
		return tool.Image{}, fmt.Sprintf("[image omitted: %s]", omit), false
	}
	img := tool.Image{MIMEType: mime, Data: data}
	if path, err := writeImage(imageDir, mime, index, data); err == nil {
		img.Path = path
	}
	if img.Path != "" {
		return img, fmt.Sprintf("[image: %s, %s, saved to %s]", mime, humanSize(len(data)), img.Path), true
	}
	return img, fmt.Sprintf("[image: %s, %s]", mime, humanSize(len(data))), true
}

// writeImage 把图片写到 <imageDir>/<纳秒时间戳>-<序号>.<ext>(0600);目录不存在则创建。
func writeImage(dir, mime string, index int, data []byte) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	ext := map[string]string{"image/png": "png", "image/jpeg": "jpg", "image/gif": "gif", "image/webp": "webp"}[mime]
	if ext == "" {
		ext = "img"
	}
	path := filepath.Join(dir, fmt.Sprintf("%d-%d.%s", time.Now().UnixNano(), index, ext))
	return path, os.WriteFile(path, data, 0o600)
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
