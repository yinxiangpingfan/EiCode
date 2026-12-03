package tool

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestRegistrySetCwdSwitchesAllToolsWithoutChdir(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	if err := os.WriteFile(filepath.Join(dirA, "a.txt"), []byte("from-A\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirB, "b.txt"), []byte("from-B\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	procCwdBefore, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	reg, err := Builtin(dirA)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// 在 dirA 中读 a.txt
	res := reg.Execute(ctx, "read", json.RawMessage(`{"path":"a.txt"}`))
	if res.IsError || !strings.Contains(res.Content, "from-A") {
		t.Fatalf("read in dirA = %+v", res)
	}

	// 切换到 dirB
	reg.SetCwd(dirB)
	if reg.Cwd() != dirB {
		t.Fatalf("Cwd() = %q, want %q", reg.Cwd(), dirB)
	}

	// 进程 cwd 未被修改
	procCwdAfter, _ := os.Getwd()
	if procCwdAfter != procCwdBefore {
		t.Fatalf("os.Getwd changed from %q to %q", procCwdBefore, procCwdAfter)
	}

	// read / write / glob / grep / bash / ExecutePlanBash 全部命中 dirB
	res = reg.Execute(ctx, "read", json.RawMessage(`{"path":"b.txt"}`))
	if res.IsError || !strings.Contains(res.Content, "from-B") {
		t.Fatalf("read in dirB = %+v", res)
	}
	res = reg.Execute(ctx, "write", json.RawMessage(`{"path":"created.txt","content":"hello-B\n"}`))
	if res.IsError {
		t.Fatalf("write in dirB = %+v", res)
	}
	if _, err := os.Stat(filepath.Join(dirB, "created.txt")); err != nil {
		t.Fatalf("created.txt should exist in dirB: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dirA, "created.txt")); !os.IsNotExist(err) {
		t.Fatalf("created.txt should NOT exist in dirA")
	}
	res = reg.Execute(ctx, "glob", json.RawMessage(`{"pattern":"*.txt"}`))
	if res.IsError || !strings.Contains(res.Content, "b.txt") || strings.Contains(res.Content, "a.txt") {
		t.Fatalf("glob in dirB = %+v", res)
	}
	res = reg.Execute(ctx, "grep", json.RawMessage(`{"pattern":"from-B"}`))
	if res.IsError || !strings.Contains(res.Content, "b.txt") {
		t.Fatalf("grep in dirB = %+v", res)
	}
	res = reg.Execute(ctx, "bash", json.RawMessage(`{"command":"pwd"}`))
	realB, _ := filepath.EvalSymlinks(dirB)
	if res.IsError || !strings.Contains(res.Content, filepath.Base(realB)) {
		t.Fatalf("bash pwd in dirB = %+v", res)
	}
	res = reg.ExecutePlanBash(ctx, json.RawMessage(`{"command":"pwd"}`))
	if res.IsError || !strings.Contains(res.Content, filepath.Base(realB)) {
		t.Fatalf("ExecutePlanBash pwd in dirB = %+v", res)
	}

	// 并发读写 Cwd 无数据竞争
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				reg.SetCwd(dirA)
				_ = reg.Cwd()
				reg.SetCwd(dirB)
			}
		}()
	}
	wg.Wait()
}
