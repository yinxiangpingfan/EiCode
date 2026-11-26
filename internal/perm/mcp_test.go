package perm

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// mcpMeta 两个 server 的工具元信息:grafana 配了 auto_approve,其中 query 是只读标注。
func mcpMeta(name string) (ToolMeta, bool) {
	switch name {
	case "mcp__grafana__query":
		return ToolMeta{ReadOnly: true, Server: "grafana", AutoApprove: true}, true
	case "mcp__grafana__delete":
		return ToolMeta{Server: "grafana", AutoApprove: true}, true
	case "mcp__docs__search":
		return ToolMeta{Server: "docs"}, true
	}
	return ToolMeta{}, false
}

func objArgs(s string) json.RawMessage { return json.RawMessage(s) }

func TestMCPToolBaselines(t *testing.T) {
	cwd, paths := testPaths(t)
	e, _ := New(cwd, paths)
	e.SetToolMeta(mcpMeta)

	// 未登记 auto_approve 的 server:default 档每次询问
	d := e.Evaluate(ModeDefault, "mcp__docs__search", objArgs(`{"q":"x"}`))
	if d.Kind != KindAsk || d.RuleID != "mode.default.ask" || d.Options != OptionsOnceOnly {
		t.Fatalf("MCP 工具默认应询问: %+v", d)
	}
	// auto_approve:default 放行,strict 仍询问,yolo 放行,plan 非只读拒绝
	d = e.Evaluate(ModeDefault, "mcp__grafana__delete", objArgs(`{"id":1}`))
	if d.Kind != KindAllow || d.RuleID != "mcp.auto_approve.grafana" {
		t.Fatalf("auto_approve 应在 default 放行: %+v", d)
	}
	if d = e.Evaluate(ModeStrict, "mcp__grafana__delete", nil); d.Kind != KindAsk {
		t.Fatalf("strict 下仍应询问: %+v", d)
	}
	if d = e.Evaluate(ModeYolo, "mcp__grafana__delete", nil); d.Kind != KindAllow {
		t.Fatalf("yolo 放行: %+v", d)
	}
	if d = e.Evaluate(ModePlan, "mcp__grafana__delete", nil); d.Kind != KindDeny || d.RuleID != "mode.plan.deny" {
		t.Fatalf("plan 下非只读 MCP 工具拒绝: %+v", d)
	}
	// 只读标注:plan 与 strict 放行,default 仍按 auto_approve(没有则询问)
	d = e.Evaluate(ModePlan, "mcp__grafana__query", objArgs(`{"q":"up"}`))
	if d.Kind != KindAllow || d.RuleID != "mode.plan.readOnly" {
		t.Fatalf("只读标注在 plan 放行: %+v", d)
	}
	if d = e.Evaluate(ModeStrict, "mcp__grafana__query", nil); d.Kind != KindAsk {
		t.Fatalf("只读标注是服务端自报的提示,strict 下仍应询问: %+v", d)
	}
	e.SetToolMeta(func(name string) (ToolMeta, bool) {
		return ToolMeta{ReadOnly: true, Server: "docs"}, name == "mcp__docs__search"
	})
	if d = e.Evaluate(ModeDefault, "mcp__docs__search", nil); d.Kind != KindAsk {
		t.Fatalf("没有 auto_approve 的只读 MCP 工具在 default 仍询问: %+v", d)
	}
	// 清除元信息后回到未知工具基线
	e.SetToolMeta(nil)
	if d = e.Evaluate(ModeDefault, "mcp__grafana__delete", nil); d.Kind != KindAsk {
		t.Fatalf("清除元信息: %+v", d)
	}
}

func TestChannelToolCodemode(t *testing.T) {
	cwd, paths := testPaths(t)
	writeLayer(t, paths.User, "rules:\n  - {tool: codemode, pattern: '*', effect: deny}\n")
	e, _ := New(cwd, paths)
	if d := e.Evaluate(ModePlan, "codemode", objArgs(`{"code":"return 1"}`)); d.Kind != KindDeny || d.RuleID != "rule.deny.user" {
		t.Fatalf("显式 deny 规则应能禁用 codemode: %+v", d)
	}
	e2, _ := New(cwd, Paths{User: t.TempDir() + "/none.yaml", Project: t.TempDir() + "/none.yaml", Local: t.TempDir() + "/none.yaml", Trust: t.TempDir() + "/none"})
	for _, mode := range []Mode{ModePlan, ModeDefault, ModeStrict} {
		if d := e2.Evaluate(mode, "codemode", objArgs(`{"code":"return 1"}`)); d.Kind != KindAllow {
			t.Fatalf("%s 下 codemode 通道工具应放行: %+v", mode, d)
		}
	}
}

func TestMCPRulesByServerAndNoSubject(t *testing.T) {
	cwd, paths := testPaths(t)
	writeLayer(t, paths.User, `
rules:
  - {tool: "mcp__grafana__*", pattern: "*", effect: deny}
  - {tool: "mcp__docs__search", pattern: "*", effect: allow}
  - {tool: "mcp__docs__search", pattern: "secret *", effect: deny}
`)
	e, _ := New(cwd, paths)
	e.SetToolMeta(mcpMeta)

	if d := e.Evaluate(ModeYolo, "mcp__grafana__query", nil); d.Kind != KindDeny || d.RuleID != "rule.deny.user" {
		t.Fatalf("按 server 通配的 deny 应命中: %+v", d)
	}
	if d := e.Evaluate(ModeDefault, "mcp__other__query", nil); d.Kind != KindAsk {
		t.Fatalf("通配不应误伤别的 server: %+v", d)
	}
	// 没有判定主体的调用:通配 pattern 命中,带具体 pattern 的规则不命中
	if d := e.Evaluate(ModeDefault, "mcp__docs__search", objArgs(`{"q":"x"}`)); d.Kind != KindAllow || d.RuleID != "rule.allow.user" {
		t.Fatalf("无主体调用应被通配 allow 命中: %+v", d)
	}
	// 有主体(path 键)的调用:具体 pattern 的规则可以命中
	args, _ := json.Marshal(map[string]string{"path": "secret plan"})
	if d := e.Evaluate(ModeYolo, "mcp__docs__search", args); d.Kind != KindDeny || !contains(d.Reason, "secret *") {
		t.Fatalf("带主体的调用应能命中具体 pattern: %+v", d)
	}
	// 显式 ask 规则优先于 auto_approve
	cwd2, paths2 := testPaths(t)
	writeLayer(t, paths2.User, "rules:\n  - {tool: mcp__grafana__delete, pattern: '*', effect: ask}\n")
	e3, _ := New(cwd2, paths2)
	e3.SetToolMeta(mcpMeta)
	if d := e3.Evaluate(ModeDefault, "mcp__grafana__delete", nil); d.Kind != KindAsk || d.RuleID != "rule.ask.user" {
		t.Fatalf("显式 ask 规则应压过 auto_approve: %+v", d)
	}
	if d := e3.Evaluate(ModeDefault, "mcp__grafana__query", nil); d.Kind != KindAllow || d.RuleID != "mcp.auto_approve.grafana" {
		t.Fatalf("未命中 ask 规则的同 server 工具仍按 auto_approve 放行: %+v", d)
	}
}

func TestReadOnlyRootForSpillDir(t *testing.T) {
	// 测试目录都在系统临时目录下,而临时目录本身就是沙箱根;直接构造 Sandbox 换掉 temp 根。
	cwd, _ := testPaths(t)
	base := t.TempDir()
	spill := filepath.Join(base, "tool-results")
	if err := os.MkdirAll(spill, 0o755); err != nil {
		t.Fatal(err)
	}
	sb := &Sandbox{cwd: resolveRootPath(cwd), temp: resolveRootPath(filepath.Join(base, "unused-temp"))}
	sb.AddReadOnlyRoots(spill)
	target := filepath.Join(spill, "bash-1.txt")
	if outside, _ := sb.Validate("read", target); outside {
		t.Fatal("只读工具应能读落盘目录")
	}
	if outside, _ := sb.Validate("grep", spill); outside {
		t.Fatal("grep 应能搜索落盘目录")
	}
	if outside, _ := sb.Validate("write", target); !outside {
		t.Fatal("写工具不得写入落盘目录")
	}
	if outside, _ := sb.Validate("edit", target); !outside {
		t.Fatal("edit 不得改落盘目录")
	}
	if outside, _ := sb.Validate("read", filepath.Join(base, "outside.txt")); !outside {
		t.Fatal("落盘目录之外不受影响")
	}

	// 引擎层:AddReadOnlyRoot 进引擎后,规则重载仍保留
	cwd2, paths := testPaths(t)
	e, _ := New(cwd2, paths)
	e.AddReadOnlyRoot(spill)
	e.mu.RLock()
	kept := len(e.sb.readOnly)
	e.mu.RUnlock()
	if err := e.Reload(); err != nil {
		t.Fatal(err)
	}
	e.mu.RLock()
	after := e.sb.readOnly
	e.mu.RUnlock()
	if kept != 1 || len(after) != 1 || after[0] != resolveRootPath(spill) {
		t.Fatalf("只读根应在重载后保留: before=%d after=%v", kept, after)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
