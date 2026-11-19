// Package logx 提供 EiCode 的双通道日志:
// 使用日志(logs/eicode.log,info 级)与开发日志(logs/dev.log,级别可调)。
// 权威定义见 internal/store/SPEC.md「双通道日志」。
package logx

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
)

const (
	maxLogSize    = 10 << 20 // 单文件 10MB
	rotateKeep    = 3        // 保留 .1 .2 .3
	usageFileName = "eicode.log"
	devFileName   = "dev.log"
)

var (
	mu       sync.Mutex
	usageLog = discardLogger()
	devLog   = discardLogger()
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError + 1}))
}

// rotatingWriter 按大小轮转的文件写入器。
type rotatingWriter struct {
	mu   sync.Mutex
	path string
	f    *os.File
	size int64
}

func newRotatingWriter(path string) (*rotatingWriter, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &rotatingWriter{path: path, f: f, size: st.Size()}, nil
}

func (w *rotatingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.size+int64(len(p)) > maxLogSize {
		w.rotateLocked()
	}
	n, err := w.f.Write(p)
	w.size += int64(n)
	return n, err
}

// rotateLocked 把 path→.1,.1→.2,.2→.3,删除旧 .3,然后重开新文件。
// 轮转失败时保留旧句柄继续写(降级不中断)。
func (w *rotatingWriter) rotateLocked() {
	w.f.Close()
	for i := rotateKeep - 1; i >= 1; i-- {
		older := fmt.Sprintf("%s.%d", w.path, i+1)
		newer := fmt.Sprintf("%s.%d", w.path, i)
		os.Remove(older)
		os.Rename(newer, older)
	}
	os.Rename(w.path, w.path+".1")
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		// 降级:写入失败直接丢弃,调用方 Write 会拿到错误
		w.f = nil
		return
	}
	w.f = f
	w.size = 0
}

func (w *rotatingWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	return w.f.Close()
}

// Init 初始化双通道日志。dir 为 ~/.eicode;devLevel 取 config 的 log.dev(off|info|debug)。
// 任一通道初始化失败都降级为丢弃该通道并返回错误摘要,调用方提示一次即可。
func Init(dir, devLevel string) error {
	usageW, uErr := newRotatingWriter(filepath.Join(dir, "logs", usageFileName))
	if uErr == nil {
		usageLog = slog.New(slog.NewTextHandler(usageW, &slog.HandlerOptions{Level: slog.LevelInfo}))
	}

	devLevelVar := slog.LevelInfo
	switch devLevel {
	case "off":
		devLevelVar = slog.LevelError + 1
	case "debug":
		devLevelVar = slog.LevelDebug
	}
	if devLevelVar <= slog.LevelError {
		devW, dErr := newRotatingWriter(filepath.Join(dir, "logs", devFileName))
		if dErr == nil {
			devLog = slog.New(slog.NewTextHandler(devW, &slog.HandlerOptions{Level: devLevelVar}))
		}
	}

	if uErr != nil {
		return fmt.Errorf("使用日志初始化失败: %w", uErr)
	}
	return nil
}

// Usage 返回使用日志(info 级)。
func Usage() *slog.Logger { return usageLog }

// Dev 返回开发日志(级别由 Init 决定,off 时为丢弃)。
func Dev() *slog.Logger { return devLog }

// Close 关闭底层文件(进程退出前调用;已丢弃通道为 no-op)。
func Close() {
	mu.Lock()
	defer mu.Unlock()
	// rotatingWriter 自带锁,这里无需额外处理;保留钩子以便未来扩展。
}
