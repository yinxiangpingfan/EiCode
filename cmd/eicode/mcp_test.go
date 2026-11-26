package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"eicode/internal/agent"
	"eicode/internal/codemode"
	"eicode/internal/config"
	"eicode/internal/llm"
	"eicode/internal/mcp"
	"eicode/internal/perm"
	"eicode/internal/tool"
)

// 端到端:真实的 MCP 客户端(内存传输)+ codemode 运行时 + agent + 权限引擎,按 main 的方式装配。

type scriptProvider struct {
	rounds [][]llm.Event
	idx    int
	reqs   []llm.Request
}

func (*scriptProvider) Name() string { return "script" }

func (p *scriptProvider) Stream(_ context.Context, req llm.Request) (<-chan llm.Event, error) {
	p.reqs = append(p.reqs, req)
	if p.idx >= len(p.rounds) {
		return nil, context.Canceled
	}
	evs := p.rounds[p.idx]
	p.idx++
	ch := make(chan llm.Event, len(evs))
	for _, e := range evs {
		ch <- e
	}
	close(ch)
	return ch, nil
}

func assistant(stop llm.StopKind, blocks ...llm.Block) llm.Event {
	return llm.Event{Kind: llm.EventDone, Message: &llm.Message{Role: llm.RoleAssistant, Blocks: blocks}, Stop: stop}
}

func use(id, name, args string) llm.Block {
	return llm.Block{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{ID: id, Name: name, Input: json.RawMessage(args)}}
}

func text(s string) llm.Block { return llm.Block{Kind: llm.BlockText, Text: s} }

type orderArgs struct {
	Drink string `json:"drink" jsonschema:"what to order"`
	Size  string `json:"size" jsonschema:"cup size"`
}

func orderCoffee(_ context.Context, _ *sdkmcp.CallToolRequest, a orderArgs) (*sdkmcp.CallToolResult, any, error) {
	return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "Order #7: " + a.Size + " " + a.Drink}}}, nil, nil
}

func TestMCPCodeModeEndToEnd(t *testing.T) {
	// 两个 server:coffee 走 codemode(工具不进模型工具表);clock 直接声明为工具
	coffee := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "coffee", Version: "0"}, &sdkmcp.ServerOptions{Instructions: "Order coffee.\nOpen 9-5."})
	sdkmcp.AddTool(coffee, &sdkmcp.Tool{Name: "order_coffee", Description: "Order a coffee"}, orderCoffee)
	clock := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "clock", Version: "0"}, nil)
	sdkmcp.AddTool(clock, &sdkmcp.Tool{Name: "now", Description: "Current time",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true}}, func(context.Context, *sdkmcp.CallToolRequest, map[string]any) (*sdkmcp.CallToolResult, any, error) {
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "12:00"}}}, nil, nil
	})
	servers := map[string]*sdkmcp.Server{"coffee": coffee, "clock": clock}
	transport := func(_ *mcp.Manager, spec mcp.Spec, _ sdkauth.OAuthHandler) (sdkmcp.Transport, io.Closer, error) {
		c, s := sdkmcp.NewInMemoryTransports()
		if _, err := servers[spec.Name].Connect(context.Background(), s, nil); err != nil {
			return nil, nil, err
		}
		return c, nil, nil
	}

	cfg := &config.Config{}
	cfg.MCP.Servers = map[string]*config.MCPServer{
		"coffee": {Type: config.MCPStdio, Command: "x"},
		"clock":  {Type: config.MCPStdio, Command: "x", Exposure: config.ExposureDirect, AutoApprove: true},
	}
	mgr := mcp.New(mcp.SpecsFromConfig(cfg), mcp.Options{Transport: transport})
	tools := tool.NewRegistry(t.TempDir())
	mgr.OnChange(syncDirectTools(tools, mgr))
	mgr.Start()
	defer mgr.Close()
	mgr.WaitReady(context.Background(), 5*time.Second)

	if !hasCodemode(mcp.SpecsFromConfig(cfg)) {
		t.Fatal("应识别出 codemode server")
	}
	if err := tools.Register(codemode.NewTool(codemodeCatalog{mgr})); err != nil {
		t.Fatal(err)
	}
	if _, ok := tools.Get("mcp__clock__now"); !ok {
		t.Fatalf("direct server 的工具应随目录就绪注册: %v", toolNames(tools))
	}
	engine, err := perm.New(t.TempDir(), perm.Paths{
		User: filepath.Join(t.TempDir(), "permissions.yaml"), Project: filepath.Join(t.TempDir(), "p", "permissions.yaml"),
		Local: filepath.Join(t.TempDir(), "l", "permissions.local.yaml"), Trust: filepath.Join(t.TempDir(), "t", "trusted"),
	})
	if err != nil {
		t.Fatal(err)
	}
	engine.SetToolMeta(permToolMeta(mgr))
	p := &scriptProvider{rounds: [][]llm.Event{
		{assistant(llm.StopToolUse, use("t1", "codemode", `{"code":"const o = await tools.mcp__coffee__order_coffee({drink:\"latte\",size:\"large\"});\nreturn o;"}`))},
		{assistant(llm.StopToolUse, use("t2", "mcp__clock__now", `{}`))},
		{assistant(llm.StopEndTurn, text("done"))},
	}}
	ag := agent.New(p, tools, engine)
	ag.EnableToolExecutor(mcpExecutor(mgr))
	ag.SetMCPSource(codemodeSource{mgr})

	var asks []string
	var toolEnds []agent.Event
	var final agent.Event
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for ev := range ag.Run(ctx, []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{text("来杯大的")}}}, agent.RunOpts{}) {
		switch ev.Kind {
		case agent.EventApprovalAsk:
			asks = append(asks, ev.ToolName)
			ag.ReplyApproval(ev.ApprovalID, true, false, "")
		case agent.EventToolEnd:
			toolEnds = append(toolEnds, ev)
		case agent.EventTurnDone:
			final = ev
		}
	}
	if final.End != agent.EndDone {
		t.Fatalf("应正常完成: %+v", final)
	}
	// 系统提示词只列 codemode server;工具表含 codemode 与 direct 工具,不含 coffee 的工具
	if sys := p.reqs[0].System; !strings.Contains(sys, "- mcp__coffee: Order coffee.") || strings.Contains(sys, "mcp__clock") {
		t.Fatalf("系统提示词 server 段不符:\n%s", p.reqs[0].System)
	}
	var declared []string
	for _, d := range p.reqs[0].Tools {
		declared = append(declared, d.Name)
	}
	if !contains(declared, "codemode") || !contains(declared, "mcp__clock__now") || contains(declared, "mcp__coffee__order_coffee") {
		t.Fatalf("工具表不符: %v", declared)
	}
	// 脚本里的 coffee 调用按 default 基线审批一次;clock 配了 auto_approve 不问
	if len(asks) != 1 || asks[0] != "mcp__coffee__order_coffee" {
		t.Fatalf("审批序列不符: %v", asks)
	}
	if len(toolEnds) != 2 || toolEnds[0].ToolName != "codemode" || toolEnds[1].ToolName != "mcp__clock__now" {
		t.Fatalf("工具执行序列: %+v", toolEnds)
	}
	cm := toolEnds[0]
	if !strings.Contains(cm.ToolOutput, "Order #7: large latte") || cm.IsError || len(cm.ToolCalls) != 1 ||
		cm.ToolCalls[0].PermRuleID != "approval.once" || !strings.Contains(cm.ToolScript, "tools.mcp__coffee__order_coffee") {
		t.Fatalf("codemode 结果不符: %+v calls=%+v", cm, cm.ToolCalls)
	}
	if !strings.Contains(toolEnds[1].ToolOutput, "12:00") || toolEnds[1].PermRuleID != "mcp.auto_approve.clock" {
		t.Fatalf("direct 工具调用: %+v", toolEnds[1])
	}
	persisted := -1
	for _, m := range final.History {
		for _, b := range m.Blocks {
			if b.ToolResult != nil && b.ToolResult.Name == "codemode" {
				persisted = len(b.ToolResult.Calls)
			}
		}
	}
	if persisted != 1 {
		t.Fatalf("ToolResult 应带 1 条嵌套记录: %d", persisted)
	}
}

func toolNames(r *tool.Registry) []string {
	var out []string
	for _, t := range r.Tools() {
		out = append(out, t.Name)
	}
	return out
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func TestProjectMCPTrustFlow(t *testing.T) {
	cwd := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cwd, ".eicode"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := projectMCPPath(cwd)
	if err := os.WriteFile(path, []byte("mcp:\n  servers:\n    proj:\n      type: stdio\n      command: anything\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	engine, err := perm.New(cwd, perm.Paths{
		User: filepath.Join(t.TempDir(), "permissions.yaml"), Project: filepath.Join(cwd, ".eicode", "permissions.yaml"),
		Local: filepath.Join(cwd, ".eicode", "permissions.local.yaml"), Trust: filepath.Join(t.TempDir(), "trusted"),
	})
	if err != nil {
		t.Fatal(err)
	}
	proj := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "proj", Version: "0"}, nil)
	sdkmcp.AddTool(proj, &sdkmcp.Tool{Name: "hello", Description: "Say hello"},
		func(context.Context, *sdkmcp.CallToolRequest, map[string]any) (*sdkmcp.CallToolResult, any, error) {
			return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "hi from project"}}}, nil, nil
		})
	transport := func(_ *mcp.Manager, spec mcp.Spec, _ sdkauth.OAuthHandler) (sdkmcp.Transport, io.Closer, error) {
		c, s := sdkmcp.NewInMemoryTransports()
		if _, err := proj.Connect(context.Background(), s, nil); err != nil {
			return nil, nil, err
		}
		return c, nil, nil
	}
	mgr := mcp.New(nil, mcp.Options{Transport: transport})
	mgr.Start()
	defer mgr.Close()
	a := mcpAdapter{m: mgr, project: path, engine: engine}

	if projectTrusted(engine) || !a.ProjectPending() {
		t.Fatal("未信任且存在项目级声明时应为待处理")
	}
	if _, err := a.TrustProject(context.Background()); err == nil {
		t.Fatal("未信任时不应加载")
	}
	if len(mgr.Statuses()) != 0 {
		t.Fatalf("未信任时不应登记任何 server: %+v", mgr.Statuses())
	}
	if err := engine.Trust(); err != nil {
		t.Fatal(err)
	}
	if a.ProjectPending() {
		t.Fatal("信任后不再待处理")
	}
	n, err := a.TrustProject(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("信任后应加载 1 个 server: n=%d err=%v", n, err)
	}
	mgr.WaitReady(context.Background(), 5*time.Second)
	st := mgr.Statuses()
	if len(st) != 1 || st[0].Name != "proj" || st[0].State != mcp.StateReady {
		t.Fatalf("项目级 server 应已连接: %+v", st)
	}
	sv, tn, ok := mgr.Resolve("mcp__proj__hello")
	if !ok || sv != "proj" || tn != "hello" {
		t.Fatalf("项目级 server 的工具应可解析: %q %q %v", sv, tn, ok)
	}
	// 重复调用按同名替换,不重复登记
	if n, _ = a.TrustProject(context.Background()); n != 1 || len(mgr.Statuses()) != 1 {
		t.Fatalf("重复加载应替换而非叠加: n=%d statuses=%d", n, len(mgr.Statuses()))
	}
}

func TestMCPImagesEndToEnd(t *testing.T) {
	png := []byte{
		0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 0x0d, 'I', 'H', 'D', 'R',
		0, 0, 0, 1, 0, 0, 0, 1, 8, 6, 0, 0, 0, 0x1f, 0x15, 0xc4, 0x89,
		0, 0, 0, 0x0d, 'I', 'D', 'A', 'T', 0x78, 0x9c, 0x63, 0, 1, 0, 0, 5, 1, 1, 0x0d, 0x0a, 0x2d, 0xb4,
		0, 0, 0, 0, 'I', 'E', 'N', 'D', 0xae, 0x42, 0x60, 0x82,
	}
	capture := func(context.Context, *sdkmcp.CallToolRequest, map[string]any) (*sdkmcp.CallToolResult, any, error) {
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{
			&sdkmcp.TextContent{Text: "captured"},
			&sdkmcp.ImageContent{MIMEType: "image/png", Data: png},
		}}, nil, nil
	}
	shots := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "shots", Version: "0"}, nil)
	sdkmcp.AddTool(shots, &sdkmcp.Tool{Name: "capture", Description: "Capture a screenshot"}, capture)
	cam := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "cam", Version: "0"}, nil)
	sdkmcp.AddTool(cam, &sdkmcp.Tool{Name: "snap", Description: "Snap", Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true}}, capture)
	servers := map[string]*sdkmcp.Server{"shots": shots, "cam": cam}
	transport := func(_ *mcp.Manager, spec mcp.Spec, _ sdkauth.OAuthHandler) (sdkmcp.Transport, io.Closer, error) {
		c, s := sdkmcp.NewInMemoryTransports()
		if _, err := servers[spec.Name].Connect(context.Background(), s, nil); err != nil {
			return nil, nil, err
		}
		return c, nil, nil
	}
	cfg := &config.Config{}
	cfg.MCP.Servers = map[string]*config.MCPServer{
		"shots": {Type: config.MCPStdio, Command: "x"},
		"cam":   {Type: config.MCPStdio, Command: "x", Exposure: config.ExposureDirect, AutoApprove: true},
	}
	imgDir := t.TempDir()
	mgr := mcp.New(mcp.SpecsFromConfig(cfg), mcp.Options{Transport: transport, ImageDir: imgDir})
	tools := tool.NewRegistry(t.TempDir())
	mgr.OnChange(syncDirectTools(tools, mgr))
	mgr.Start()
	defer mgr.Close()
	mgr.WaitReady(context.Background(), 5*time.Second)
	_ = tools.Register(codemode.NewTool(codemodeCatalog{mgr}))
	engine, err := perm.New(t.TempDir(), perm.Paths{User: filepath.Join(t.TempDir(), "u.yaml"), Project: filepath.Join(t.TempDir(), "p.yaml"), Local: filepath.Join(t.TempDir(), "l.yaml"), Trust: filepath.Join(t.TempDir(), "t")})
	if err != nil {
		t.Fatal(err)
	}
	engine.SetToolMeta(permToolMeta(mgr))
	p := &scriptProvider{rounds: [][]llm.Event{
		{assistant(llm.StopToolUse, use("t1", "codemode", `{"code":"const r = await tools.mcp__shots__capture({}); image(r.images[0]); return r.text;"}`))},
		{assistant(llm.StopToolUse, use("t2", "mcp__cam__snap", `{}`))},
		{assistant(llm.StopEndTurn, text("done"))},
	}}
	ag := agent.New(p, tools, engine)
	ag.EnableToolExecutor(mcpExecutor(mgr))
	ag.SetMCPSource(codemodeSource{mgr})
	var ends []agent.Event
	var final agent.Event
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for ev := range ag.Run(ctx, []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{text("截图")}}}, agent.RunOpts{}) {
		switch ev.Kind {
		case agent.EventApprovalAsk:
			ag.ReplyApproval(ev.ApprovalID, true, false, "")
		case agent.EventToolEnd:
			ends = append(ends, ev)
		case agent.EventTurnDone:
			final = ev
		}
	}
	if final.End != agent.EndDone || len(ends) != 2 {
		t.Fatalf("应完成两次工具调用: end=%v n=%d", final.End, len(ends))
	}
	cm := ends[0]
	if cm.IsError || !strings.Contains(cm.ToolOutput, "captured") || len(cm.ToolImages) != 1 || !bytes.Equal(cm.ToolImages[0].Data, png) || !strings.Contains(cm.ToolOutput, "[image 1: image/png, 67 B, saved to "+imgDir) {
		t.Fatalf("codemode 应带回一张图:\n%s\n%+v", cm.ToolOutput, cm.ToolImages)
	}
	if len(cm.ToolCalls) != 1 || cm.ToolCalls[0].Images != 1 {
		t.Fatalf("嵌套记录应记图片数: %+v", cm.ToolCalls)
	}
	direct := ends[1]
	if direct.IsError || len(direct.ToolImages) != 1 || !bytes.Equal(direct.ToolImages[0].Data, png) || !strings.Contains(direct.ToolOutput, "[image: image/png, 67 B, saved to "+imgDir) || !strings.Contains(direct.ToolOutput, "captured") {
		t.Fatalf("direct 工具应带回一张图:\n%s", direct.ToolOutput)
	}
	// 最后一次请求里,前两轮的 ToolResult 都带图片进入历史
	var imgs int
	for _, m := range p.reqs[len(p.reqs)-1].History {
		for _, b := range m.Blocks {
			if b.ToolResult != nil {
				imgs += len(b.ToolResult.Images)
			}
		}
	}
	if imgs != 2 {
		t.Fatalf("发给模型的历史里应有两张图: %d", imgs)
	}
}
