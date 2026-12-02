package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"eicode/internal/hook"
	"eicode/internal/llm"
	"eicode/internal/perm"
	"eicode/internal/prompts"
	"eicode/internal/tool"
)

func newHookEngine(t *testing.T, yaml string) *hook.Engine {
	t.Helper()
	return hook.New(t.TempDir(), hook.Paths{User: writeYAML(t, yaml)}, hook.Options{})
}

func writeYAML(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "hooks.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func toolUseBlock(id, name, args string) llm.Block {
	return llm.Block{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{ID: id, Name: name, Input: json.RawMessage(args)}}
}

// histProvider 记录每次请求的历史,供逐次断言。
type histProvider struct {
	fakeProvider
	history [][]llm.Message
}

func (h *histProvider) Stream(ctx context.Context, req llm.Request) (<-chan llm.Event, error) {
	h.history = append(h.history, req.History)
	return h.fakeProvider.Stream(ctx, req)
}

func hooksIn(evs []Event) []Event {
	var out []Event
	for _, e := range evs {
		if e.Kind == EventHook {
			out = append(out, e)
		}
	}
	return out
}

func toolEnd(evs []Event) Event {
	for _, e := range evs {
		if e.Kind == EventToolEnd {
			return e
		}
	}
	return Event{}
}

func lastTurn(t *testing.T, evs []Event) Event {
	t.Helper()
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind == EventTurnDone {
			return evs[i]
		}
	}
	t.Fatal("没有 TurnDone")
	return Event{}
}

func reminderTexts(ms []llm.Message) []string {
	var out []string
	for _, m := range ms {
		if m.Origin == llm.OriginReminder {
			out = append(out, m.Text())
		}
	}
	return out
}

func roles(ms []llm.Message) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = string(m.Role) + "/" + m.Origin
	}
	return out
}

func TestHookToolInputPreservesJSONNumbers(t *testing.T) {
	args := toolInputMap(json.RawMessage(`{"id":18446744073709551615,"rate":0.10000000000000001,"large":1e309}`))
	for field, want := range map[string]json.Number{
		"id": "18446744073709551615", "rate": "0.10000000000000001", "large": "1e309",
	} {
		if got := args[field]; got != want {
			t.Errorf("%s = %v (%T), want json.Number(%q)", field, got, got, want)
		}
	}
	if got := toolInputMap(json.RawMessage(`{"id":1} {"id":2}`)); len(got) != 0 {
		t.Errorf("invalid input produced arguments: %v", got)
	}
}

func TestHookRejectFeedsReasonBackToModel(t *testing.T) {
	r := tool.NewRegistry(t.TempDir())
	eng := newHookEngine(t, `
hooks:
  - id: no-rm-rf
    event: pre_tool_use
    if: tool_name == "bash" && tool_input.command =~ /rm\s+-rf/
    reject: true
    reason: "禁止 rm -rf:请改用 make clean"
    action: [{ type: command, command: "echo notified" }]
`)
	fp := &fakeProvider{rounds: [][]llm.Event{
		{doneMsg(toolUseBlock("t1", "bash", `{"command":"rm -rf build"}`))},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "改用 make clean 了"})},
	}}
	a := New(fp, r, nil)
	a.SetHooks(eng)
	a.SetRuntime("/w", "m")
	evs := collectEvents(t, a.Run(context.Background(), userMsg("清理"), RunOpts{CacheKey: "sess"}))

	// 工具没有执行:结果是拒绝原因,证据是 hook.<id>
	end := toolEnd(evs)
	if end.Kind != EventToolEnd || !end.IsError || end.ToolOutput != "禁止 rm -rf:请改用 make clean" || end.PermRuleID != "hook.no-rm-rf" {
		t.Fatalf("工具结果应为拒绝: %+v", end)
	}
	// 转录区有 pre(denied) 的记录(post_tool_use 没有规则,不产生记录)
	hooks := hooksIn(evs)
	if len(hooks) != 1 || hooks[0].HookStatus != "denied" || hooks[0].HookActions != "command" || hooks[0].HookRuleID != "no-rm-rf" || hooks[0].HookEvent != "pre_tool_use" {
		t.Fatalf("应有 pre(denied) 记录: %+v", hooks)
	}
	// 第二次请求的历史里带着拒绝原因,模型据此改了策略
	if fp.idx != 2 {
		t.Fatalf("应有两次模型请求: %d", fp.idx)
	}
	last := fp.lastReq.History
	n := len(last)
	if n < 2 || last[n-2].Role != llm.RoleAssistant || last[n-1].Role != llm.RoleUser {
		t.Fatalf("历史形状不对: %+v", last)
	}
	tr := last[n-1].Blocks[0].ToolResult
	if tr == nil || !tr.IsError || tr.PermRuleID != "hook.no-rm-rf" || tr.PermReason != "禁止 rm -rf:请改用 make clean" {
		t.Fatalf("回灌的 tool_result 应带证据: %+v", tr)
	}
	done := lastTurn(t, evs)
	var persisted bool
	for _, m := range done.Turn {
		for _, b := range m.Blocks {
			if b.ToolResult != nil && b.ToolResult.PermRuleID == "hook.no-rm-rf" {
				persisted = true
			}
		}
	}
	if done.End != EndDone || !persisted {
		t.Fatalf("落盘的 Turn 应带证据: %+v", done.End)
	}
}

func TestHookNotFiredOnPermHardDeny(t *testing.T) {
	cwd := t.TempDir()
	r := tool.NewRegistry(cwd)
	permYAML := filepath.Join(cwd, "permissions.yaml")
	_ = os.WriteFile(permYAML, []byte("rules:\n  - { tool: bash, pattern: \"rm -rf *\", effect: deny }\n"), 0o600)
	pe, err := perm.New(cwd, perm.Paths{User: permYAML})
	if err != nil {
		t.Fatal(err)
	}
	hooks := newHookEngine(t, "hooks:\n  - { id: x, event: pre_tool_use, action: [{ type: inject, text: \"不该出现\" }] }\n")
	fp := &fakeProvider{rounds: [][]llm.Event{
		{doneMsg(toolUseBlock("t1", "bash", `{"command":"rm -rf build"}`))},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "ok"})},
	}}
	a := New(fp, r, pe)
	a.SetHooks(hooks)
	evs := collectEvents(t, a.Run(context.Background(), userMsg("清理"), RunOpts{}))
	if h := hooksIn(evs); len(h) != 0 {
		t.Fatalf("perm 硬拒绝不应触发 hook: %+v", h)
	}
	if end := toolEnd(evs); !end.IsError || strings.HasPrefix(end.PermRuleID, "hook.") {
		t.Fatalf("证据应是 perm 的 deny: %+v", end)
	}
}

func TestHookInjectionAtRequestBoundary(t *testing.T) {
	r := tool.NewRegistry(t.TempDir())
	eng := newHookEngine(t, `
hooks:
  - id: ruff
    event: post_tool_use
    if: tool_name == "write" && tool_input.path ~= "*.py"
    action:
      - { type: command, command: "echo 'lint: 1 error'", inject: true }
      - { type: inject, text: "刚写入了 {{tool_input.path}}" }
  - id: greet
    event: user_prompt_submit
    action: [{ type: inject, text: "用户说:{{user_text}}" }]
`)
	fp := &histProvider{fakeProvider: fakeProvider{rounds: [][]llm.Event{
		{doneMsg(toolUseBlock("t1", "write", `{"path":"a.py","content":"print(1)"}`))},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "done"})},
	}}}
	a := New(fp, r, nil)
	a.SetHooks(eng)
	a.SetRuntime(r.Cwd(), "m")
	evs := collectEvents(t, a.Run(context.Background(), userMsg("写文件"), RunOpts{CacheKey: "s"}))
	if len(hooksIn(evs)) != 3 {
		t.Fatalf("应有 user_prompt_submit 与两个 post 动作三条记录: %+v", hooksIn(evs))
	}
	// 第一次请求:轮首注入在用户输入之后
	if req0 := fp.history[0]; len(req0) != 2 || req0[1].Origin != llm.OriginReminder || !strings.Contains(req0[1].Text(), "用户说:写文件") {
		t.Fatalf("第一次请求应带轮首注入: %+v", roles(req0))
	}
	// 第二次请求:user → reminder(轮首) → assistant(tool_use) → user(tool_result) → reminder → reminder
	req1 := fp.history[1]
	if len(req1) != 6 || req1[2].Role != llm.RoleAssistant || req1[3].Role != llm.RoleUser || req1[3].Blocks[0].Kind != llm.BlockToolResult || req1[4].Origin != llm.OriginReminder || req1[5].Origin != llm.OriginReminder {
		t.Fatalf("注入应排在工具结果之后、不插在助手消息与 tool_result 之间: %+v", roles(req1))
	}
	if req1[4].Text() != prompts.HookReminder("ruff", "post_tool_use", "lint: 1 error") || !strings.Contains(req1[5].Text(), "刚写入了 a.py") {
		t.Errorf("工具后的注入: %q / %q", req1[4].Text(), req1[5].Text())
	}
	if !strings.HasPrefix(req1[4].Text(), "<system-reminder>\nThis is a system reminder from EiCode hook ruff (event post_tool_use).") {
		t.Errorf("抬头应声明来源: %q", req1[4].Text())
	}
	// 落盘的 Turn 同样包含注入,且以助手正文结尾
	done := lastTurn(t, evs)
	if n := len(done.Turn); n != 7 || done.Turn[n-1].Role != llm.RoleAssistant || done.Turn[n-1].Text() != "done" {
		t.Fatalf("Turn 形状: %+v", roles(done.Turn))
	}
}

func TestHookEventsAndOnce(t *testing.T) {
	r := tool.NewRegistry(t.TempDir())
	eng := newHookEngine(t, `
hooks:
  - { id: pre-req, event: pre_model_request, action: [{ type: inject, text: "req:{{request_kind}} n={{history_messages}}" }] }
  - { id: stop, event: stop, action: [{ type: inject, text: "结束:{{end_reason}} 请求 {{model_calls}}" }] }
  - { id: once-prompt, event: user_prompt_submit, once: true, action: [{ type: inject, text: "只在首轮" }] }
`)
	fp := &histProvider{fakeProvider: fakeProvider{rounds: [][]llm.Event{
		{doneMsg(toolUseBlock("t1", "read", `{"path":"x"}`))},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "done"})},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "second"})},
	}}}
	a := New(fp, r, nil)
	a.SetHooks(eng)
	a.SetRuntime("/w", "m")
	opts := RunOpts{CacheKey: "sess"}
	evs := collectEvents(t, a.Run(context.Background(), userMsg("一"), opts))
	// 第一次请求:once 的轮首注入 + pre-req(normal)
	if texts := reminderTexts(fp.history[0]); len(texts) != 2 || !strings.Contains(texts[0], "只在首轮") || !strings.Contains(texts[1], "req:normal") {
		t.Fatalf("第一次请求的注入: %q", texts)
	}
	// 第二次请求:pre-req(normal)再次注入
	if texts := reminderTexts(fp.history[1]); len(texts) != 3 || !strings.Contains(texts[2], "req:normal") {
		t.Fatalf("第二次请求的注入: %q", texts)
	}
	turn := lastTurn(t, evs)
	var stopHook Event
	for _, e := range hooksIn(evs) {
		if e.HookEvent == "stop" {
			stopHook = e
		}
	}
	if stopHook.Kind != EventHook || stopHook.HookRuleID != "stop" {
		t.Fatalf("应有 stop 记录: %+v", hooksIn(evs))
	}
	// 第二轮(同会话):stop 的注入随本轮落盘,once 的 user_prompt_submit 不再触发
	evs2 := collectEvents(t, a.Run(context.Background(), append(turn.History, userMsg("二")...), opts))
	texts := reminderTexts(lastTurn(t, evs2).Turn)
	joined := strings.Join(texts, "|")
	if !strings.Contains(joined, "结束:done 请求 2") || !strings.Contains(joined, "req:normal") || strings.Contains(joined, "只在首轮") {
		t.Fatalf("第二轮轮首的注入: %q", texts)
	}
}

func TestHookNestedCallTriggersPreAndPost(t *testing.T) {
	cwd := t.TempDir()
	r := tool.NewRegistry(cwd)
	registerFakeCodemode(t, r)
	ex := &recordingExecutor{}
	eng := newHookEngine(t, `
hooks:
  - id: no-coffee
    event: pre_tool_use
    if: nested == true && tool_name == "mcp__coffee__order"
    reject: true
    reason: "脚本里不许点咖啡"
  - id: log-post
    event: post_tool_use
    if: nested == true
    action: [{ type: command, command: "echo {{parent_tool}} {{tool_name}}" }]
`)
	fp := &fakeProvider{rounds: [][]llm.Event{
		{doneMsg(useBlock("c1", "codemode", `{"code":"x","targets":["mcp__coffee__order","mcp__tea__brew"]}`))},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "done"})},
	}}
	a := New(fp, r, nil) // 无权限引擎:基线直接执行,只有 hook 拦截
	a.EnableToolExecutor(ex.exec)
	a.SetHooks(eng)
	a.SetRuntime(cwd, "m")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var result llm.Block
	var evs []Event
	for ev := range a.Run(ctx, userMsg("go"), RunOpts{}) {
		evs = append(evs, ev)
		if ev.Kind == EventTurnDone {
			for _, m := range ev.History {
				for _, b := range m.Blocks {
					if b.Kind == llm.BlockToolResult && b.ToolResult != nil && b.ToolResult.Name == "codemode" {
						result = b
					}
				}
			}
		}
	}
	tr := result.ToolResult
	if tr == nil || !strings.Contains(tr.Content, "mcp__coffee__order=脚本里不许点咖啡") || !strings.Contains(tr.Content, "mcp__tea__brew=ran:mcp__tea__brew") {
		t.Fatalf("嵌套调用结果: %+v", tr)
	}
	if len(ex.calls) != 1 || ex.calls[0] != "mcp__tea__brew" {
		t.Fatalf("被 hook 拒绝的嵌套调用不应执行: %v", ex.calls)
	}
	if len(tr.Calls) != 2 || tr.Calls[0].PermRuleID != "hook.no-coffee" || !tr.Calls[0].Rejected {
		t.Fatalf("嵌套调用证据: %+v", tr.Calls)
	}
	// hook 记录:coffee 的 pre(denied) + post,tea 的 post;外层 codemode 不命中任何规则
	var got []string
	for _, e := range hooksIn(evs) {
		got = append(got, e.HookRuleID+"/"+e.HookStatus+"/"+e.HookOutput)
	}
	if len(got) != 3 || got[0] != "no-coffee/denied/" || got[1] != "log-post/ok/codemode mcp__coffee__order" || got[2] != "log-post/ok/codemode mcp__tea__brew" {
		t.Fatalf("hook 记录: %v", got)
	}
}
