package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// bigTool 返回 n 字节输出的工具。
func bigTool(n int) Tool {
	return Tool{
		Name: "big.one", Description: "big", Schema: json.RawMessage(`{"type":"object"}`),
		Validate: func(json.RawMessage) error { return nil },
		Execute: func(context.Context, json.RawMessage) (Output, error) {
			return Output{Content: strings.Repeat("x", n)}, nil
		},
	}
}

func TestSpillWritesFullOutputAndKeepsPath(t *testing.T) {
	cwd := t.TempDir()
	r, err := Builtin(cwd)
	if err != nil {
		t.Fatal(err)
	}
	// 超出阈值 4096 字节:头 2 KiB + 尾 1 KiB 之外省略 54576-3072=51504 字节
	total := MaxResultBytes + 4096
	omitted := total - (2 << 10) - (1 << 10)
	if err := r.Register(bigTool(total)); err != nil {
		t.Fatal(err)
	}
	// 未配置落盘目录:纯截断,沿用原标记
	res := r.Execute(context.Background(), "big.one", json.RawMessage(`{}`))
	if res.Spill != "" || !strings.Contains(res.Content, fmt.Sprintf("truncated %d bytes", omitted)) {
		t.Fatalf("未配置目录应纯截断: spill=%q", res.Spill)
	}

	dir := filepath.Join(t.TempDir(), "tool-results")
	r.SetSpillDir(dir)
	res = r.Execute(context.Background(), "big.one", json.RawMessage(`{}`))
	if res.Spill == "" || !strings.HasPrefix(res.Spill, dir) || !strings.Contains(res.Spill, "big_one-") {
		t.Fatalf("应落盘到目录下、文件名带工具名: %q", res.Spill)
	}
	if len(res.Content) >= 4<<10 || !strings.Contains(res.Content, fmt.Sprintf("%d bytes omitted", omitted)) ||
		!strings.Contains(res.Content, "is saved to "+res.Spill) || !strings.Contains(res.Content, "read tool") {
		t.Fatalf("回灌应只留短预览(头 2 KiB + 尾 1 KiB)并给路径与续读提示:\n%s", res.Content[len(res.Content)-600:])
	}
	full, err := os.ReadFile(res.Spill)
	if err != nil || len(full) != total || string(full) != strings.Repeat("x", total) {
		t.Fatalf("文件应包含完整输出: %v %d", err, len(full))
	}
	if info, _ := os.Stat(res.Spill); info.Mode().Perm() != 0o600 {
		t.Fatalf("文件权限应为 0600: %v", info.Mode())
	}
	// 小结果不落盘、不改写
	if err := r.Register(func() Tool { t := bigTool(10); t.Name = "small"; return t }()); err != nil {
		t.Fatal(err)
	}
	if res := r.Execute(context.Background(), "small", json.RawMessage(`{}`)); res.Spill != "" || res.Content != strings.Repeat("x", 10) {
		t.Fatalf("小结果不应落盘: %+v", res)
	}
	// 模型能用 read 读回落盘文件(沙箱放行由 perm 负责,这里只验证工具层能读)
	if out, err := r.Get("read"); err == false {
		_ = out
	}
	res2 := r.Execute(context.Background(), "read", mustJSON(t, map[string]any{"path": res.Spill}))
	if res2.IsError || !strings.Contains(res2.Content, "xxxx") {
		t.Fatalf("read 应能读落盘文件: %+v", res2)
	}
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
