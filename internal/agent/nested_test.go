package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"eicode/internal/llm"
	"eicode/internal/perm"
	"eicode/internal/prompts"
	"eicode/internal/tool"
)

// registerFakeCodemode 注册一个行为同 codemode 的替身工具:对 targets 里的每个工具名
// 经 ctx 里的嵌套调用器发起调用,把结果拼成文本。
func registerFakeCodemode(t *testing.T, r *tool.Registry) {
	t.Helper()
	err := r.Register(tool.Tool{
		Name: "codemode", Description: "fake codemode", Schema: json.RawMessage(`{"type":"object"}`),
		Validate: func(json.RawMessage) error { return nil },
		Execute: func(ctx context.Context, args json.RawMessage) (tool.Output, error) {
			var a struct {
				Targets []string `json:"targets"`
			}
			_ = json.Unmarshal(args, &a)
			caller := tool.NestedCallerFrom(ctx)
			var out []string
			for _, name := range a.Targets {
				res := caller.CallNested(ctx, name, json.RawMessage(`{"q":"x"}`))
				out = append(out, name+"="+res.Content)
			}
			return tool.Output{Content: strings.Join(out, ";")}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
}

type recordingExecutor struct {
	mu    sync.Mutex
	calls []string
}

func (e *recordingExecutor) exec(_ context.Context, name string, _ json.RawMessage) (tool.Result, error) {
	e.mu.Lock()
	e.calls = append(e.calls, name)
	e.mu.Unlock()
	return tool.Result{Output: tool.Output{Content: "ran:" + name}}, nil
}

func mcpTestEngine(t *testing.T, cwd string) *perm.Engine {
	e := newTestEngine(t, cwd)
	e.SetToolMeta(func(name string) (perm.ToolMeta, bool) {
		switch name {
		case "mcp__coffee__order":
			return perm.ToolMeta{Server: "coffee"}, true
		case "mcp__grafana__query":
			return perm.ToolMeta{Server: "grafana", AutoApprove: true, ReadOnly: true}, true
		case "mcp__grafana__drop":
			return perm.ToolMeta{Server: "grafana", AutoApprove: true}, true
		}
		return perm.ToolMeta{}, false
	})
	return e
}

func runNested(t *testing.T, a *Agent, targets string, reply func(ev Event)) (Event, llm.Block) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var last Event
	var history []llm.Message
	var result llm.Block
	for ev := range a.Run(ctx, userMsg("go"), RunOpts{}) {
		if ev.Kind == EventApprovalAsk && reply != nil {
			reply(ev)
		}
		if ev.Kind == EventToolEnd {
			last = ev
		}
		if ev.Kind == EventTurnDone {
			history = ev.History
		}
	}
	if last.Kind != EventToolEnd {
		t.Fatalf("应有工具结束事件: %+v", last)
	}
	for _, m := range history {
		for _, b := range m.Blocks {
			if b.Kind == llm.BlockToolResult && b.ToolResult != nil && b.ToolResult.Name == "codemode" {
				result = b
			}
		}
	}
	return last, result
}

func TestNestedCallsFollowPermissionEngine(t *testing.T) {
	cwd := t.TempDir()
	r := tool.NewRegistry(cwd)
	registerFakeCodemode(t, r)
	ex := &recordingExecutor{}
	code := `{"code":"return await Promise.all([tools.mcp__coffee__order({}), tools.mcp__grafana__query({})]);","targets":["mcp__coffee__order","mcp__grafana__query"]}`
	fp := &fakeProvider{rounds: [][]llm.Event{
		{doneMsg(useBlock("c1", "codemode", code))},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "done"})},
	}}
	a := New(fp, r, mcpTestEngine(t, cwd))
	a.EnableToolExecutor(ex.exec)

	var asks int
	end, result := runNested(t, a, code, func(ev Event) {
		asks++
		if ev.ToolName != "mcp__coffee__order" {
			t.Fatalf("只应询问 default 档基线为询问的 MCP 工具: %+v", ev)
		}
		a.ReplyApproval(ev.ApprovalID, true, false, "")
	})
	if asks != 1 {
		t.Fatalf("grafana 配了 auto_approve 不应询问,coffee 应询问一次: asks=%d", asks)
	}
	want := "mcp__coffee__order=ran:mcp__coffee__order;mcp__grafana__query=ran:mcp__grafana__query"
	if end.ToolOutput != want || end.IsError {
		t.Fatalf("嵌套结果应汇合到外层工具: %+v", end)
	}
	if end.ToolScript == "" || !strings.Contains(end.ToolScript, "Promise.all") || end.ArgsSummary != "" {
		t.Fatalf("应带回脚本源码: script=%q", end.ToolScript)
	}
	if len(end.ToolCalls) != 2 {
		t.Fatalf("应记录两次嵌套调用: %+v", end.ToolCalls)
	}
	coffee, grafana := end.ToolCalls[0], end.ToolCalls[1]
	if coffee.Name != "mcp__coffee__order" || coffee.PermRuleID != "approval.once" || coffee.Rejected || coffee.Result != "ran:mcp__coffee__order" ||
		grafana.PermRuleID != "mcp.auto_approve.grafana" || !strings.Contains(coffee.Args, `"q":"x"`) {
		t.Fatalf("调用记录不符: %+v", end.ToolCalls)
	}
	if result.ToolResult == nil || len(result.ToolResult.Calls) != 2 {
		t.Fatalf("嵌套记录应随 ToolResult 落盘: %+v", result)
	}
	if len(ex.calls) != 2 {
		t.Fatalf("执行入口应被调用两次: %v", ex.calls)
	}
}

func TestNestedRejectionAndDeny(t *testing.T) {
	cwd := t.TempDir()
	r := tool.NewRegistry(cwd)
	registerFakeCodemode(t, r)
	ex := &recordingExecutor{}
	code := `{"code":"x","targets":["mcp__coffee__order"]}`
	a := New(&fakeProvider{rounds: [][]llm.Event{{doneMsg(useBlock("c1", "codemode", code))}, {doneMsg(llm.Block{Kind: llm.BlockText, Text: "done"})}}},
		r, mcpTestEngine(t, cwd))
	a.EnableToolExecutor(ex.exec)

	end, _ := runNested(t, a, code, func(ev Event) { a.ReplyApproval(ev.ApprovalID, false, false, "not now") })
	c := end.ToolCalls[0]
	if !c.Rejected || !c.IsError || c.PermRuleID != "rejection.user" || !strings.Contains(c.Result, "rejected") || !strings.Contains(end.ToolOutput, "not now") {
		t.Fatalf("用户拒绝应作为该调用的失败回到脚本: %+v", end.ToolCalls)
	}
	if len(ex.calls) != 0 {
		t.Fatal("被拒绝的调用不应执行")
	}

	// plan 档:codemode 通道工具放行,内部非只读的 MCP 调用直接拒绝,不弹审批
	a3 := New(&fakeProvider{rounds: [][]llm.Event{{doneMsg(useBlock("c1", "codemode", code))}, {doneMsg(llm.Block{Kind: llm.BlockText, Text: "done"})}}},
		r, mcpTestEngine(t, cwd))
	a3.EnableToolExecutor(ex.exec)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var planEnd Event
	for ev := range a3.Run(ctx, userMsg("go"), RunOpts{Mode: perm.ModePlan}) {
		if ev.Kind == EventApprovalAsk {
			t.Fatalf("plan 档不应询问: %+v", ev)
		}
		if ev.Kind == EventToolEnd {
			planEnd = ev
		}
	}
	if len(planEnd.ToolCalls) != 1 || !planEnd.ToolCalls[0].Rejected || planEnd.ToolCalls[0].PermRuleID != "mode.plan.deny" || planEnd.IsError {
		t.Fatalf("plan 档:codemode 放行、内部非只读调用被拒: %+v", planEnd.ToolCalls)
	}
}

func TestNestedWithoutExecutor(t *testing.T) {
	cwd := t.TempDir()
	r := tool.NewRegistry(cwd)
	registerFakeCodemode(t, r)
	code := `{"code":"x","targets":["mcp__grafana__query"]}`
	a := New(&fakeProvider{rounds: [][]llm.Event{{doneMsg(useBlock("c1", "codemode", code))}, {doneMsg(llm.Block{Kind: llm.BlockText, Text: "done"})}}},
		r, mcpTestEngine(t, cwd))
	end, _ := runNested(t, a, code, nil)
	if c := end.ToolCalls[0]; !c.IsError || c.Rejected || !strings.Contains(c.Result, "not available in this context") {
		t.Fatalf("没有执行入口: %+v", c)
	}
}

// fakeMCPSource 可变的 server 摘要来源。
type fakeMCPSource struct {
	mu   sync.Mutex
	list []MCPServer
}

func (f *fakeMCPSource) Servers() []MCPServer {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]MCPServer(nil), f.list...)
}

func TestMCPPromptSectionAndChangeReminder(t *testing.T) {
	cwd := t.TempDir()
	r := tool.NewRegistry(cwd)
	src := &fakeMCPSource{list: []MCPServer{{Name: "mcp__coffee", Summary: "楼下咖啡店"}, {Name: "mcp__docs"}}}
	fp := &fakeProvider{rounds: make([][]llm.Event, 6)}
	for i := range fp.rounds {
		fp.rounds[i] = []llm.Event{doneMsg(llm.Block{Kind: llm.BlockText, Text: "ok"})}
	}
	a := New(fp, r, nil)
	a.SetMCPSource(src)

	run := func() llm.Request {
		lastEvent(t, a.Run(context.Background(), userMsg("hi"), RunOpts{}))
		return fp.lastReq
	}
	req1 := run()
	if !strings.Contains(req1.System, "<mcp_servers>") || !strings.Contains(req1.System, "- mcp__coffee: 楼下咖啡店") ||
		!strings.Contains(req1.System, "- mcp__docs\n") || !strings.HasSuffix(req1.System, "</mcp_servers>") {
		t.Fatalf("首个请求的系统提示词应带 server 段:\n%s", req1.System)
	}
	if !strings.HasPrefix(req1.System, prompts.System()+"\n\n<mcp_servers>") {
		t.Fatal("server 段应排在稳定模块之后")
	}
	req2 := run()
	if req2.System != req1.System {
		t.Fatal("会话内系统提示词段应恒定")
	}
	for _, m := range req2.History {
		if m.Origin == llm.OriginReminder && strings.Contains(m.Text(), "MCP servers") {
			t.Fatal("没有变化不应注入 reminder")
		}
	}

	// 新 server 连上:系统提示词不变,reminder 告知新增;简介补全也算变化
	src.mu.Lock()
	src.list = append(src.list, MCPServer{Name: "mcp__grafana", Summary: "查指标"})
	src.mu.Unlock()
	req3 := run()
	if req3.System != req1.System {
		t.Fatal("会话内系统提示词段应恒定(即便有新 server)")
	}
	var reminders []string
	for _, m := range req3.History {
		if m.Origin == llm.OriginReminder {
			reminders = append(reminders, m.Text())
		}
	}
	if len(reminders) != 1 || !strings.Contains(reminders[0], "mcp__grafana") || strings.Contains(reminders[0], "mcp__coffee") {
		t.Fatalf("应只告知新增的 server: %v", reminders)
	}
	src.mu.Lock()
	src.list[1].Summary = "文档检索"
	src.mu.Unlock()
	req4 := run()
	found := false
	for _, m := range req4.History {
		if m.Origin == llm.OriginReminder && strings.Contains(m.Text(), "now available to codemode: mcp__docs") {
			found = true
		}
	}
	if !found {
		t.Fatalf("简介补全应再告知一次:\n%v", req4.History)
	}

	// 移除:告知不再可用
	src.mu.Lock()
	src.list = src.list[1:]
	src.mu.Unlock()
	req5 := run()
	found = false
	for _, m := range req5.History {
		if m.Origin == llm.OriginReminder && strings.Contains(m.Text(), "no longer available: mcp__coffee") {
			found = true
		}
	}
	if !found || req5.System != req1.System {
		t.Fatalf("移除应告知,系统提示词仍不变:\n%v", req5.History)
	}

	// 新会话:系统提示词段按当前状态重新生成
	a.NewSession()
	req6 := run()
	if strings.Contains(req6.System, "mcp__coffee") || !strings.Contains(req6.System, "- mcp__grafana: 查指标") || !strings.Contains(req6.System, "mcp__docs: 文档检索") {
		t.Fatalf("新会话应重建 server 段:\n%s", req6.System)
	}
}

// fakeCodemodeImages 收集嵌套调用带回的图片并放进自己的输出(模拟 codemode 的 image())。
func registerFakeCodemodeImages(t *testing.T, r *tool.Registry) {
	t.Helper()
	err := r.Register(tool.Tool{
		Name: "codemode", Description: "fake codemode with images", Schema: json.RawMessage(`{"type":"object"}`),
		Validate: func(json.RawMessage) error { return nil },
		Execute: func(ctx context.Context, args json.RawMessage) (tool.Output, error) {
			var a struct {
				Targets []string `json:"targets"`
			}
			_ = json.Unmarshal(args, &a)
			caller := tool.NestedCallerFrom(ctx)
			var out tool.Output
			for _, name := range a.Targets {
				res := caller.CallNested(ctx, name, json.RawMessage(`{}`))
				out.Images = append(out.Images, res.Images...)
			}
			out.Content = fmt.Sprintf("got %d images", len(out.Images))
			return out, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestNestedImagesReachToolResult(t *testing.T) {
	cwd := t.TempDir()
	r := tool.NewRegistry(cwd)
	registerFakeCodemodeImages(t, r)
	png := []byte("png-bytes")
	ex := ToolExecutor(func(_ context.Context, name string, _ json.RawMessage) (tool.Result, error) {
		return tool.Result{Output: tool.Output{Content: "shot", Images: []llm.Image{{MIMEType: "image/png", Data: png, Path: "/tmp/x.png"}}}}, nil
	})
	code := `{"code":"x","targets":["mcp__grafana__query","mcp__grafana__query"]}`
	a := New(&fakeProvider{rounds: [][]llm.Event{
		{doneMsg(useBlock("c1", "codemode", code))},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "done"})},
	}}, r, mcpTestEngine(t, cwd))
	a.EnableToolExecutor(ex)
	end, result := runNested(t, a, code, nil)
	if end.IsError || end.ToolOutput != "got 2 images" || len(end.ToolImages) != 2 || string(end.ToolImages[0].Data) != "png-bytes" {
		t.Fatalf("图片应随事件带回: output=%q images=%+v", end.ToolOutput, end.ToolImages)
	}
	if len(end.ToolCalls) != 2 || end.ToolCalls[0].Images != 1 {
		t.Fatalf("嵌套记录应记下图片数: %+v", end.ToolCalls)
	}
	if result.ToolResult == nil || len(result.ToolResult.Images) != 2 {
		t.Fatalf("ToolResult 应带图片进入历史: %+v", result.ToolResult)
	}
}
