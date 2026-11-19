package logx

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestInitAndRotate(t *testing.T) {
	dir := t.TempDir()
	if err := Init(dir, "debug"); err != nil {
		t.Fatalf("Init: %v", err)
	}
	Usage().Info("会话开始", "model", "test")
	Dev().Debug("sse", "data", "hello")

	for _, name := range []string{"eicode.log", "dev.log"} {
		p := filepath.Join(dir, "logs", name)
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("读 %s: %v", name, err)
		}
		if len(b) == 0 {
			t.Fatalf("%s 应有内容", name)
		}
	}

	// 写超限内容触发轮转
	w, err := newRotatingWriter(filepath.Join(dir, "logs", "eicode.log"))
	if err != nil {
		t.Fatal(err)
	}
	big := bytes.Repeat([]byte("x"), maxLogSize+1)
	if _, err := w.Write(big); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("y")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "logs", "eicode.log.1")); err != nil {
		t.Fatalf("轮转文件 .1 应存在: %v", err)
	}
}

func TestInitOffLevel(t *testing.T) {
	dir := t.TempDir()
	if err := Init(dir, "off"); err != nil {
		t.Fatalf("Init: %v", err)
	}
	Dev().Debug("不应写入")
	if _, err := os.Stat(filepath.Join(dir, "logs", devFileName)); err == nil {
		t.Fatalf("off 级别不应创建 dev.log")
	}
}
