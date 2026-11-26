package perm

import (
	"encoding/json"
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

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestTrustedMarker(t *testing.T) {
	cwd, paths := testPaths(t)
	writeLayer(t, paths.Project, "rules:\n  - {tool: read, pattern: '*', effect: allow}\n")
	e, _ := New(cwd, paths)
	if e.Trusted() || !e.NeedTrust() {
		t.Fatal("未写标记前应为未信任")
	}
	if err := e.Trust(); err != nil {
		t.Fatal(err)
	}
	if !e.Trusted() || e.NeedTrust() {
		t.Fatal("Trust 后应为已信任")
	}
}
