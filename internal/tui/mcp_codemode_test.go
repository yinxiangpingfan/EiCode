package tui

import (
	"encoding/json"
	"strings"
	"testing"

	"eicode/internal/agent"
	"eicode/internal/llm"
	"eicode/internal/store"
	"eicode/internal/tool"
)

const codemodeArgs = `{"code":"const o = await tools.mcp__coffee__order_coffee({drink:\"latte\"});\\nreturn o;"}`

var codemodeCalls = []llm.NestedCall{
	{Name: "mcp__coffee__order_coffee", Args: `{"drink":"latte"}`, Result: "Order #7: latte\nthanks", PermRuleID: "approval.once", ElapsedMS: 320},
	{Name: "mcp__grafana__drop", Result: "the user rejected this action", IsError: true, Rejected: true, PermRuleID: "rejection.user"},
}

func TestCodemodeRowShowsScriptAndNestedCalls(t *testing.T) {
	for _, restored := range []bool{false, true} {
		c := New(nil, &store.Session{}, nil, 0)
		if restored {
			c.session.History = []llm.Message{
				{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{ID: "1", Name: "codemode", Input: json.RawMessage(codemodeArgs)}}}},
				{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockToolResult, ToolResult: &llm.ToolResult{ToolID: "1", Name: "codemode", Content: "Script completed\nOutput:\nOrder #7: latte", Calls: codemodeCalls}}}},
			}
			c.LoadHistory()
		} else {
			c.onEvent(agent.Event{Kind: agent.EventToolStart, ToolID: "1", ToolName: "codemode", ToolArgs: codemodeArgs, ArgsSummary: "const o = await tools.mcp__coffee__order_coffee({drink:\"latte\"}); …"})
			c.onEvent(agent.Event{Kind: agent.EventToolEnd, ToolID: "1", ToolName: "codemode", ToolOutput: "Script completed\nOutput:\nOrder #7: latte", ToolCalls: codemodeCalls, ElapsedMS: 1200})
		}
		frame := drawTranscript(&c.chat, 110, 30)
		if !strings.Contains(frame, "codemode") || !strings.Contains(frame, "调用 2 个工具") || strings.Contains(frame, "return o;") {
			t.Fatalf("restored=%v 折叠行应显示调用数且不含脚本:\n%s", restored, frame)
		}
		clickRow(t, c, toggleTool)
		frame = drawTranscript(&c.chat, 110, 30)
		for _, want := range []string{
			"脚本", "await tools.mcp__coffee__order_coffee", "调用",
			"✓ mcp__coffee__order_coffee 0.3s", "‹approval.once›", `{"drink":"latte"}`, "→  Order #7: latte",
			"⊘ mcp__grafana__drop", "‹rejection.user›", "the user rejected this action",
			"结果", "Script completed",
		} {
			if !strings.Contains(frame, want) {
				t.Fatalf("restored=%v 展开详情缺少 %q:\n%s", restored, want, frame)
			}
		}
		if strings.Contains(frame, "thanks") {
			t.Fatalf("嵌套调用的结果只显示首行:\n%s", frame)
		}
	}
}

func TestNewSessionResetsMCPPromptSection(t *testing.T) {
	// agent 为 nil 时 /new 不应崩溃;有 agent 时调用 NewSession(此处只验证不崩且状态更新)
	c := New(nil, &store.Session{}, nil, 0)
	c.command("/new")
	if !strings.Contains(c.status.Get(), "已开启新会话") {
		t.Fatalf("状态: %q", c.status.Get())
	}
	c2 := New(agent.New(nil, tool.NewRegistry(t.TempDir()), nil), &store.Session{}, nil, 0)
	c2.command("/new")
	if !strings.Contains(c2.status.Get(), "已开启新会话") {
		t.Fatalf("状态: %q", c2.status.Get())
	}
}
