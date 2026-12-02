package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"eicode/internal/hook"
	"eicode/internal/perm"
)

// 适配器把引擎的两层状态翻译成 /hooks 的文案;运行记录经 channel 送到 TUI。
func TestHooksAdapterStatesAndRuns(t *testing.T) {
	dir := t.TempDir()
	cwd := filepath.Join(dir, "proj")
	_ = os.MkdirAll(filepath.Join(cwd, ".eicode"), 0o755)
	userPath := filepath.Join(dir, "hooks.yaml")
	_ = os.WriteFile(userPath, []byte("hooks:\n  - { id: u, event: stop, action: [{ type: inject, text: \"x\" }] }\n  - { id: u2, event: stop, action: [{ type: command, command: \"echo hi\", async: true }] }\n"), 0o600)
	projPath := filepath.Join(cwd, ".eicode", "hooks.yaml")
	_ = os.WriteFile(projPath, []byte("hooks:\n  - { id: bad, event: nope }\n"), 0o600)
	trusted := false
	h := hook.New(cwd, hook.Paths{User: userPath, Project: projPath}, hook.Options{Trusted: func() bool { return trusted }})
	a := newHooksAdapter(h)
	sums := a.Summaries()
	if len(sums) != 2 || sums[0].State != "已加载" || sums[0].Rules != 2 || sums[1].State != "未载入(文件存在,项目未信任而被忽略)" {
		t.Fatalf("未信任时的状态: %+v", sums)
	}
	if errs := a.LoadErrors(); len(errs) != 0 {
		t.Fatalf("被忽略的坏文件不算加载错误: %v", errs)
	}
	trusted = true
	h.Reload()
	sums = a.Summaries()
	if sums[1].State != "未载入(解析或校验失败,整层不生效)" || !strings.Contains(sums[1].Err, "bad") {
		t.Fatalf("信任后坏文件应整层报错: %+v", sums[1])
	}
	// 同步动作的记录随 Outcome 返回(agent 经 EventHook 交给 TUI),不走 sink;异步完成的经 sink 到 updates
	out := h.Fire(context.Background(), hook.Stop, hook.Context{"session_id": "s"})
	if len(out.Runs) != 1 || out.Runs[0].RuleID != "u" || out.Runs[0].Status != "ok" {
		t.Fatalf("同步记录: %+v", out.Runs)
	}
	select {
	case r := <-a.Updates():
		if r.RuleID != "u2" || r.Status != "ok" || r.Event != "stop" || r.Output != "hi" {
			t.Fatalf("异步记录: %+v", r)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("应收到异步运行记录")
	}
	if rms := h.TakeReminders(context.Background()); len(rms) != 1 {
		t.Fatalf("注入应入队: %+v", rms)
	}
	// 文件不存在
	_ = os.Remove(userPath)
	h.Reload()
	if a.Summaries()[0].State != "未载入(文件不存在)" {
		t.Fatalf("删除文件后: %+v", a.Summaries()[0])
	}
}

func TestBuildHookEngineNilSafe(t *testing.T) {
	fireHook(nil, context.Background(), hook.AppStart, nil) // 不应 panic
	if h := buildHookEngine(t.TempDir(), t.TempDir(), (*perm.Engine)(nil)); h == nil {
		t.Skip("root 不可用")
	}
}
