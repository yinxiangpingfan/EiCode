package tui

import (
	"context"
	"strings"
	"testing"

	"eicode/internal/agent"
	"eicode/internal/llm"
)

type fakeHooks struct {
	sums []HookStatus
	errs []string
	runs chan HookRun
	seen []string // 收到的会话开始
	sess func(sessionID, source string)
}

func (f *fakeHooks) Summaries() []HookStatus { return f.sums }
func (f *fakeHooks) LoadErrors() []string    { return f.errs }
func (f *fakeHooks) Updates() <-chan HookRun { return f.runs }

// /hooks:两层状态、规则数、加载错误;未装配时提示未启用。
func TestHooksReport(t *testing.T) {
	c, _ := chatFixture(t)
	c.command("/hooks")
	if rep := lastNotice(c); !strings.Contains(rep, "未启用") {
		t.Fatalf("未装配应提示未启用: %q", rep)
	}
	fh := &fakeHooks{sums: []HookStatus{
		{Name: "user", Path: "/u/hooks.yaml", Rules: 3, State: "已加载"},
		{Name: "project", Path: "/p/.eicode/hooks.yaml", Rules: 0, State: "未载入(文件存在,项目未信任而被忽略)", Err: "x", Ignored: true},
	}, errs: []string{"/u/hooks.yaml:3: 规则 a: 未知事件"}}
	c.SetHooks(fh)
	c.command("/hooks")
	rep := lastNotice(c)
	for _, want := range []string{"user     3 条规则 · 已加载", "project  0 条规则", "未信任而被忽略", "/p/.eicode/hooks.yaml", "错误: x", "修改 hooks.yaml 后重启或 /trust 重载"} {
		if !strings.Contains(rep, want) {
			t.Errorf("报告应含 %q: %q", want, rep)
		}
	}
	if !strings.Contains(rep, "pre/post_tool_use") {
		t.Errorf("报告应列出事件: %q", rep)
	}
}

// EventHook 与 HookController.Updates 都画一行;点击展开看输出。
func TestHookLines(t *testing.T) {
	c, _ := chatFixture(t)
	fh := &fakeHooks{runs: make(chan HookRun, 4)}
	c.SetHooks(fh)
	c.onEvent(agent.Event{Kind: agent.EventHook, HookRuleID: "no-rm-rf", HookEvent: "pre_tool_use", HookActions: "command", HookStatus: "denied", ElapsedMS: 12})
	c.addHookRun(HookRun{RuleID: "startup", Event: "session_start", Actions: "inject", Status: "ok", Output: "会话开始", ElapsedMS: 3})
	c.addHookRun(HookRun{RuleID: "cb", Event: "stop", Actions: "http", Status: "failed", Output: "连接被拒绝"})
	entries := c.chat.entries
	if len(entries) != 3 || entries[0].Hook == nil || entries[0].Hook.ID != "no-rm-rf" || entries[0].Hook.Status != "denied" {
		t.Fatalf("应有三条 hook 行: %+v", entries)
	}
	// 渲染:一行摘要,状态着色;展开后显示输出
	rows := c.chat.renderEntry(entries[0], 80)
	if len(rows) != 1 || !strings.Contains(rows[0].text, "⚙ hook no-rm-rf · pre_tool_use · command · 已拒绝") {
		t.Errorf("hook 行: %+v", rows)
	}
	if rows[0].action != toggleHook {
		t.Errorf("hook 行应可点击展开: %+v", rows[0])
	}
	rows = c.chat.renderEntry(entries[1], 80)
	if len(rows) != 1 || !strings.Contains(rows[0].text, "ok 0.0s") {
		t.Errorf("折叠时不显示输出: %+v", rows)
	}
	c.toggle(1, toggleHook)
	if rows = c.chat.renderEntry(entries[1], 80); len(rows) != 2 || !strings.Contains(rows[1].text, "会话开始") {
		t.Errorf("展开后应显示输出: %+v", rows)
	}
	rows = c.chat.renderEntry(entries[2], 80)
	if !strings.Contains(rows[0].text, "失败") {
		t.Errorf("失败状态: %+v", rows[0])
	}
}

// 会话开始回调:草稿首次发送前 new,普通轮次不回调。
func TestSessionHook(t *testing.T) {
	c, p := chatFixture(t)
	var seen []string
	c.SetSessionHook(func(id, source string) { seen = append(seen, id+"/"+source) })
	user := llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "hi"}}}
	c.onTurnPrepared(preparedTurn{ctx: context.Background(), user: user, history: []llm.Message{user}, draft: true})
	if len(seen) != 1 || seen[0] != c.session.ID+"/new" {
		t.Fatalf("草稿首次发送应回调 new: %v", seen)
	}
	<-p.requests
	for range c.turn {
	}
	c.finishStream()
	seen = nil
	c.onTurnPrepared(preparedTurn{ctx: context.Background(), user: user, history: []llm.Message{user}})
	if len(seen) != 0 {
		t.Fatalf("普通轮次不应回调: %v", seen)
	}
	<-p.requests
	for range c.turn {
	}
	c.finishStream()
}
