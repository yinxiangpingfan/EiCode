// spillfile.go L1 落盘写入器:完整输出写入 <dir>/<tool>-<纳秒时间戳>.txt(0600)。
package compact

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// FileSpillWriter 把超限工具结果写到磁盘。
type FileSpillWriter struct{ dir string }

// NewFileSpillWriter 创建写入器;dir 为落盘目录。
func NewFileSpillWriter(dir string) *FileSpillWriter { return &FileSpillWriter{dir: dir} }

// WriteSpill 实现 SpillWriter;写盘失败返回空串(调用方退回纯截断)。
func (w *FileSpillWriter) WriteSpill(toolName, content string) string {
	if w.dir == "" {
		return ""
	}
	if err := os.MkdirAll(w.dir, 0o700); err != nil {
		return ""
	}
	name := fmt.Sprintf("%s-%d.txt", fileIdentifier(toolName), time.Now().UnixNano())
	path := filepath.Join(w.dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return ""
	}
	return path
}

// Dir 落盘目录。
func (w *FileSpillWriter) Dir() string { return w.dir }

// fileIdentifier 工具名里非 [A-Za-z0-9_-] 的字符换成 _(用于文件名)。
func fileIdentifier(name string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			return r
		}
		return '_'
	}, name)
}
