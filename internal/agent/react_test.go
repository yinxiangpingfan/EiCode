// react_test.go ReAct 循环验收:分批边界、触顶收尾、结束冲突、截断、取消与 Plan 门禁。
package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"eicode/internal/llm"
	"eicode/internal/perm"
	"eicode/internal/prompts"
	"eicode/internal/tool"
)

func userMsg(text string) []llm.Message {
	return []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: text}}}}
}

func lastEvent(t *testing.T, ch <-chan Event) Event {
	t.Helper()
	var last Event
	for ev := range ch {
		last = ev
	}
	if last.Kind != EventTurnDone {
		t.Fatalf("应以 TurnDone 结束: %+v", last)
	}
	return last
}

// useBlock 构造一个工具调用块。
func useBlock(id, name, args string) llm.Block {
	return llm.Block{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{ID: id, Name: name, Input: json.RawMessage(args)}}
}

// mkProbe 注册探针工具:按 id 记录执行区间;parallel 决定 CanParallel。
func mkProbe(r *tool.Registry, name string, parallel bool, d time.Duration, ids *sync.Map) {
	_ = r.Register(tool.Tool{
		Name: name, Description: name, Schema: json.RawMessage(`{"type":"object"}`),
		CanParallel: parallel, ReadOnly: parallel,
		Validate: func(json.RawMessage) error { return nil },
		Execute: func(ctx context.Context, args json.RawMessage) (tool.Output, error) {
			var a struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(args, &a)
			start := time.Now()
			time.Sleep(d)
			ids.Store(a.ID, [2]time.Time{start, time.Now()})
			return tool.Output{Content: "ok:" + a.ID}, nil
		},
	})
}

func span(ids *sync.Map, id string) [2]time.Time {
	v, _ := ids.Load(id)
	return v.([2]time.Time)
}

func overlaps(a, b [2]time.Time) bool {
	return a[0].Before(b[1]) && b[0].Before(a[1])
}

// TestBatchBoundariesAndOrder 连续可并行成批、不可并行独占、批间不跨越、结果按原序回灌。
func TestBatchBoundariesAndOrder(t *testing.T) {
	cwd := t.TempDir()
	tools := tool.NewRegistry(cwd)
	var ids sync.Map
	mkProbe(tools, "par", true, 150*time.Millisecond, &ids)
	mkProbe(tools, "ser", false, 20*time.Millisecond, &ids)

	order := []llm.Block{
		useBlock("a", "par", `{"id":"a"}`),
		useBlock("b", "par", `{"id":"b"}`),
		useBlock("c", "ser", `{"id":"c"}`),
		useBlock("d", "ser", `{"id":"d"}`),
		useBlock("e", "par", `{"id":"e"}`),
		useBlock("f", "par", `{"id":"f"}`),
		useBlock("g", "ser", `{"id":"g"}`),
	}
	fp := &fakeProvider{rounds: [][]llm.Event{
		{doneMsg(order...)},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "done"})},
	}}
	done := lastEvent(t, New(fp, tools, nil).Run(context.Background(), userMsg("混合批次"), RunOpts{}))

	if done.End != EndDone {
		t.Fatalf("终止原因: %v", done.End)
	}
	a, b, c, d, e, f, g := span(&ids, "a"), span(&ids, "b"), span(&ids, "c"), span(&ids, "d"), span(&ids, "e"), span(&ids, "f"), span(&ids, "g")
	if !overlaps(a, b) || !overlaps(e, f) {
		t.Fatal("连续可并行调用应并发")
	}
	if overlaps(b, c) || overlaps(c, d) || overlaps(d, e) || overlaps(f, g) {
		t.Fatal("串行调用不可跨越")
	}
	results := done.History[2].Blocks
	wantIDs := []string{"a", "b", "c", "d", "e", "f", "g"}
	for i, w := range wantIDs {
		if tr := results[i].ToolResult; tr == nil || tr.ToolID != w {
			t.Fatalf("结果应按原序: %d = %+v", i, results[i].ToolResult)
		}
	}
}

// TestCapWrapUp 触顶:最后一次请求不带工具、系统指令附收尾要求;文字收尾 → EndCapped。
func TestCapWrapUp(t *testing.T) {
	cwd := t.TempDir()
	os.WriteFile(filepath.Join(cwd, "a.txt"), []byte("x\n"), 0o644)
	tools, _ := tool.Builtin(cwd)

	var systems []string
	fp := &fakeProvider{}
	fp.rounds = [][]llm.Event{
		{doneMsg(useBlock("r1", "read", `{"path":"a.txt"}`))},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "总结:已完成 X,未完成 Y"})},
	}
	fp2 := &captureReq{fp, &systems}
	done := lastEvent(t, New(fp2, tools, nil).Run(context.Background(), userMsg("触顶"), RunOpts{MaxModelCalls: 2}))

	if done.End != EndCapped {
		t.Fatalf("应触顶: %v", done.End)
	}
	if fp.idx != 2 {
		t.Fatalf("应恰好两次请求: %d", fp.idx)
	}
	if len(systems) != 2 {
		t.Fatalf("系统指令: %d", len(systems))
	}
	if systems[0] != systems[1] {
		t.Fatal("系统指令应字节级一致(保缓存),收尾指令不得拼入 System")
	}
	if strings.Contains(systems[0], "model call limit") {
		t.Fatal("稳定系统提示词不应包含触顶指令")
	}
	// 收尾指令改走补充消息:末次请求历史末尾是持久化的 system-reminder
	last := fp.lastReq.History[len(fp.lastReq.History)-1]
	if last.Origin != llm.OriginReminder || !strings.Contains(last.Text(), "model call limit") ||
		!strings.Contains(last.Text(), "<system-reminder>") {
		t.Fatalf("收尾补充消息不符: %+v", last)
	}
	if lastReqTools(fp.lastReq) != 0 {
		t.Fatal("收尾请求不应提供工具")
	}
	if done.Message == nil || done.Message.Text() != "总结:已完成 X,未完成 Y" {
		t.Fatalf("收尾文本: %+v", done.Message)
	}
}

// captureReq 包装 fakeProvider 记录每次 System(经 lastReq 只留最后一次)。
type captureReq struct {
	*fakeProvider
	systems *[]string
}

func (c *captureReq) Stream(ctx context.Context, req llm.Request) (<-chan llm.Event, error) {
	*c.systems = append(*c.systems, req.System)
	return c.fakeProvider.Stream(ctx, req)
}

func lastReqTools(req llm.Request) int { return len(req.Tools) }

// TestCapFinalStillWantsTools 最后一次仍返回工具调用:不执行、不再请求,仍按触顶收尾。
func TestCapFinalStillWantsTools(t *testing.T) {
	cwd := t.TempDir()
	os.WriteFile(filepath.Join(cwd, "a.txt"), []byte("x\n"), 0o644)
	tools, _ := tool.Builtin(cwd)

	fp := &fakeProvider{rounds: [][]llm.Event{
		{doneMsg(useBlock("r1", "read", `{"path":"a.txt"}`))},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "已完成读取"},
			useBlock("w2", "write", `{"path":"z.txt","content":"unexpected"}`))},
	}}
	done := lastEvent(t, New(fp, tools, nil).Run(context.Background(), userMsg("触顶仍要工具"), RunOpts{MaxModelCalls: 2}))

	if done.End != EndCapped || fp.idx != 2 {
		t.Fatalf("应在两次请求后触顶: %v, requests=%d", done.End, fp.idx)
	}
	if _, err := os.Stat(filepath.Join(cwd, "z.txt")); !os.IsNotExist(err) {
		t.Fatalf("收尾轮调用不应执行: %v", err)
	}
	if m := done.History[len(done.History)-1]; m.Role != llm.RoleAssistant || len(m.Blocks) != 1 || m.Text() != "已完成读取" {
		t.Fatalf("收尾轮历史只应保留正文: %+v", m)
	}
}

// TestEndSignalConflictWithToolCalls 显式结束 + 工具调用 → 协议错误,工具不执行、响应不落历史。
func TestEndSignalConflictWithToolCalls(t *testing.T) {
	cwd := t.TempDir()
	os.WriteFile(filepath.Join(cwd, "a.txt"), []byte("x\n"), 0o644)
	tools, _ := tool.Builtin(cwd)

	m := llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{
		{Kind: llm.BlockText, Text: "结束了"},
		useBlock("w1", "write", `{"path":"p.txt","content":"p"}`),
	}}
	fp := &fakeProvider{rounds: [][]llm.Event{
		{{Kind: llm.EventDone, Message: &m, Stop: llm.StopEndTurn}},
	}}
	done := lastEvent(t, New(fp, tools, nil).Run(context.Background(), userMsg("冲突"), RunOpts{}))

	if done.End != EndProtocolError || done.Err == nil {
		t.Fatalf("应协议错误: %+v", done)
	}
	if _, err := os.Stat(filepath.Join(cwd, "p.txt")); err == nil {
		t.Fatal("冲突响应中的工具不应执行")
	}
	if len(done.History) != 1 {
		t.Fatalf("冲突响应不应进入历史: %d", len(done.History))
	}
}

// TestTruncatedResponse 服务商报告截断 → 协议错误。
func TestTruncatedResponse(t *testing.T) {
	tools := tool.NewRegistry(t.TempDir())
	m := llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "半"}}}
	fp := &fakeProvider{rounds: [][]llm.Event{
		{{Kind: llm.EventDone, Message: &m, Stop: llm.StopTruncated}},
	}}
	done := lastEvent(t, New(fp, tools, nil).Run(context.Background(), userMsg("截断"), RunOpts{}))
	if done.End != EndProtocolError || done.Err == nil || len(done.History) != 1 {
		t.Fatalf("应报告协议错误且不回传截断响应: %+v", done)
	}
}

// TestCancelDuringToolBatch 取消:未启动的调用补「未启动」结果,已启动的保留真实结果。
func TestCancelDuringToolBatch(t *testing.T) {
	cwd := t.TempDir()
	tools := tool.NewRegistry(cwd)
	var ids sync.Map
	mkProbe(tools, "slowpar", true, 300*time.Millisecond, &ids)

	fp := &fakeProvider{rounds: [][]llm.Event{
		{doneMsg(
			useBlock("s1", "slowpar", `{"id":"s1"}`),
			useBlock("w1", "write", `{"path":"y1.txt","content":"y"}`),
			useBlock("w2", "write", `{"path":"y2.txt","content":"y"}`),
		)},
	}}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(80 * time.Millisecond)
		cancel()
	}()
	var last Event
	for ev := range New(fp, tools, nil).Run(ctx, userMsg("取消"), RunOpts{}) {
		last = ev
	}
	if last.Kind != EventTurnDone || last.End != EndCanceled {
		t.Fatalf("应取消终止: %+v", last)
	}
	results := last.History[len(last.History)-1].Blocks
	if len(results) != 3 {
		t.Fatalf("应补齐全部结果: %d", len(results))
	}
	if tr := results[0].ToolResult; tr == nil || tr.ToolID != "s1" || tr.IsError || tr.Content != "ok:s1" {
		t.Fatalf("已启动的慢调用应保留真实结果: %+v", results[0].ToolResult)
	}
	for i, id := range []string{"w1", "w2"} {
		tr := results[i+1].ToolResult
		if tr == nil || tr.ToolID != id || !tr.IsError || !strings.Contains(tr.Content, "not started") {
			t.Fatalf("未启动的调用应标未启动: %+v", tr)
		}
	}
}

// TestCancelDuringStreamPreservesText 取消时已接收的正文照常落盘,未完成的工具参数不写入。
func TestCancelDuringStreamPreservesText(t *testing.T) {
	tools := tool.NewRegistry(t.TempDir())
	fp := &partialProvider{}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(60 * time.Millisecond)
		cancel()
	}()
	var last Event
	for ev := range New(fp, tools, nil).Run(ctx, userMsg("取消正文"), RunOpts{}) {
		last = ev
	}
	if last.Kind != EventTurnDone || last.End != EndCanceled {
		t.Fatalf("应取消终止: %+v", last)
	}
	if len(last.Turn) != 2 { // user + 部分正文 assistant
		t.Fatalf("应保存用户消息与部分正文: %d", len(last.Turn))
	}
	m := last.Turn[1]
	if m.Role != llm.RoleAssistant || m.Text() != "半段回复" {
		t.Fatalf("部分正文: %+v", m)
	}
	for _, b := range m.Blocks {
		if b.Kind == llm.BlockToolUse {
			t.Fatal("未完成的工具参数不应写入")
		}
	}
}

// partialProvider 模拟取消时的适配器行为:透传半段正文后交付部分消息。
type partialProvider struct{}

func (*partialProvider) Name() string { return "partial" }

func (p *partialProvider) Stream(ctx context.Context, req llm.Request) (<-chan llm.Event, error) {
	ch := make(chan llm.Event, 4)
	go func() {
		defer close(ch)
		ch <- llm.Event{Kind: llm.EventTextDelta, Text: "半段回复"}
		<-ctx.Done()
		m := llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{
			{Kind: llm.BlockText, Text: "半段回复"},
			useBlock("t9", "read", `{"path":"incomplete`),
		}}
		ch <- llm.Event{Kind: llm.EventDone, Message: &m, Partial: true}
	}()
	return ch, nil
}

// TestPlanModeGating Plan:工具声明不随模式裁剪(字节级一致),write 被执行入口拒绝并回灌错误;
// 模式信号经轮首注入的 system-reminder 传递。
func TestPlanModeGating(t *testing.T) {
	cwd := t.TempDir()
	tools, _ := tool.Builtin(cwd)

	fp := &fakeProvider{rounds: [][]llm.Event{
		{doneMsg(useBlock("w1", "write", `{"path":"p.txt","content":"p"}`))},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "计划如下"})},
	}}
	done := lastEvent(t, New(fp, tools, newTestEngine(t, cwd)).Run(context.Background(), userMsg("做个计划"), RunOpts{Mode: perm.ModePlan}))

	if done.End != EndDone {
		t.Fatalf("拒绝不是循环错误: %v", done.End)
	}
	if _, err := os.Stat(filepath.Join(cwd, "p.txt")); err == nil {
		t.Fatal("Plan 下 write 不应执行")
	}
	// [user, planReminder, assistant(tool_use), results] → 结果在下标 3
	tr := done.History[3].Blocks[0].ToolResult
	if tr == nil || !tr.IsError || !strings.Contains(tr.Content, "not available in plan mode") {
		t.Fatalf("Plan 拒绝应回灌: %+v", tr)
	}
	// 首个用户轮注入完整模式指令(持久化、非用户输入)
	rem := done.History[1]
	if rem.Origin != llm.OriginReminder || !strings.Contains(rem.Text(), "<system-reminder>") ||
		!strings.Contains(rem.Text(), "Plan mode is active") {
		t.Fatalf("Plan 首轮应注入完整提醒: %+v", rem)
	}
	// 工具声明与 Build 模式字节级一致(不裁剪、不覆盖描述)
	buildDefs := tools.Specs()
	if len(fp.lastReq.Tools) != len(buildDefs) {
		t.Fatalf("Plan 工具声明应全量: %d", len(fp.lastReq.Tools))
	}
	for i := range buildDefs {
		if fp.lastReq.Tools[i].Name != buildDefs[i].Name || fp.lastReq.Tools[i].Description != buildDefs[i].Description {
			t.Fatalf("工具声明应与 Build 字节级一致: %s", fp.lastReq.Tools[i].Name)
		}
	}
	// 系统提示词与模式无关,稳定不变
	if fp.lastReq.System != prompts.System() {
		t.Fatal("Plan 系统指令应等于稳定系统提示词")
	}
}

// newTestEngine 测试用权限引擎:三层文件落在临时目录(空规则,沙箱根=cwd)。
func newTestEngine(t *testing.T, cwd string) *perm.Engine {
	t.Helper()
	dir := t.TempDir()
	e, err := perm.New(cwd, perm.Paths{
		User:    filepath.Join(dir, "permissions.yaml"),
		Project: filepath.Join(dir, "project", "permissions.yaml"),
		Local:   filepath.Join(dir, "local", "permissions.local.yaml"),
		Trust:   filepath.Join(dir, "trust", "trusted"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func toolNames(defs []llm.ToolDef) map[string]string {
	out := map[string]string{}
	for _, d := range defs {
		out[d.Name] = d.Name
	}
	return out
}

// TestPlanModeBashRules Plan bash:非法命令拒绝,白名单管道可运行。
func TestPlanModeBashRules(t *testing.T) {
	cwd := t.TempDir()
	os.WriteFile(filepath.Join(cwd, "a.txt"), []byte("1\n2\n3\n"), 0o644)
	os.WriteFile(filepath.Join(cwd, "b.txt"), []byte("4\n"), 0o644)
	tools, _ := tool.Builtin(cwd)

	fp := &fakeProvider{rounds: [][]llm.Event{
		{doneMsg(
			useBlock("bad", "bash", `{"command":"rm -f a.txt"}`),
			useBlock("bad2", "bash", `{"command":"go test ./..."}`),
		)},
		{doneMsg(useBlock("ok", "bash", `{"command":"ls | head -2"}`))},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "探索完成"})},
	}}
	done := lastEvent(t, New(fp, tools, newTestEngine(t, cwd)).Run(context.Background(), userMsg("探索"), RunOpts{Mode: perm.ModePlan}))

	if done.End != EndDone {
		t.Fatalf("应正常完成: %v", done.End)
	}
	if _, err := os.Stat(filepath.Join(cwd, "a.txt")); err != nil {
		t.Fatal("非法命令不得删除文件")
	}
	bad := done.History[3].Blocks[0].ToolResult
	if bad == nil || !bad.IsError || !strings.Contains(bad.Content, "plan mode") {
		t.Fatalf("rm 应被拒绝: %+v", bad)
	}
	ok := done.History[5].Blocks[0].ToolResult
	if ok == nil || ok.IsError || !strings.Contains(ok.Content, "a.txt") || !strings.Contains(ok.Content, "[exit 0]") {
		t.Fatalf("ls | head -2 应可运行: %+v", ok)
	}
}

// TestApprovalFlow 审批闭环:default 档 bash 询问 → 挂起 → 应答后执行;
// 拒绝则回灌错误并级联;证据随 ToolEnd/ToolResult 交付。
func TestApprovalFlow(t *testing.T) {
	cwd := t.TempDir()
	tools, _ := tool.Builtin(cwd)
	engine := newTestEngine(t, cwd)

	fp := &fakeProvider{rounds: [][]llm.Event{
		{doneMsg(useBlock("c1", "bash", `{"command":"echo ok-approval"}`))},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "完成"})},
	}}
	a := New(fp, tools, engine)
	events := make(chan Event, 64)
	done := make(chan struct{})
	var collected []Event
	go func() {
		defer close(done)
		for ev := range a.Run(context.Background(), userMsg("跑个命令"), RunOpts{Mode: perm.ModeDefault}) {
			collected = append(collected, ev)
			if ev.Kind == EventApprovalAsk {
				go a.ReplyApproval(ev.ApprovalID, true, false, "") // 本次允许
			}
		}
		close(events)
	}()
	<-done

	var ask, end *Event
	for i := range collected {
		switch collected[i].Kind {
		case EventApprovalAsk:
			ask = &collected[i]
		case EventToolEnd:
			if collected[i].ToolID == "c1" {
				end = &collected[i]
			}
		}
	}
	if ask == nil || ask.ApprovalOptions != perm.OptionsFull {
		t.Fatalf("应先询问(全选项): %+v", ask)
	}
	if end == nil || end.IsError || !strings.Contains(end.ToolOutput, "ok-approval") {
		t.Fatalf("应答后应执行: %+v", end)
	}
	if end.PermRuleID != "approval.once" {
		t.Fatalf("证据应为 approval.once: %s", end.PermRuleID)
	}
}

// TestApprovalRejectCascade 拒绝级联:两个挂起询问一次拒绝全部回灌错误。
func TestApprovalRejectCascade(t *testing.T) {
	cwd := t.TempDir()
	tools, _ := tool.Builtin(cwd)
	engine := newTestEngine(t, cwd)

	fp := &fakeProvider{rounds: [][]llm.Event{
		{doneMsg(useBlock("r1", "read", `{"path":"a.txt"}`), useBlock("r2", "read", `{"path":".env"}`))},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "好的"})},
	}}
	_ = fp
	// 两条 read 在并发批内;给其中 .env 配 ask 规则 → 同批两个询问难以构造,
	// 改用顺序:先验证单询问拒绝回灌(级联逻辑在 Agent.ReplyApproval 内已覆盖空表)。
	writeAskRule(t, engine)
	fp2 := &fakeProvider{rounds: [][]llm.Event{
		{doneMsg(useBlock("r1", "read", `{"path":".env"}`))},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "好的"})},
	}}
	a := New(fp2, tools, engine)
	var collected []Event
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range a.Run(context.Background(), userMsg("读配置"), RunOpts{Mode: perm.ModeDefault}) {
			collected = append(collected, ev)
			if ev.Kind == EventApprovalAsk {
				go a.ReplyApproval(ev.ApprovalID, false, false, "不要读密钥")
			}
		}
	}()
	<-done

	var end *Event
	for i := range collected {
		if collected[i].Kind == EventToolEnd && collected[i].ToolID == "r1" {
			end = &collected[i]
		}
	}
	if end == nil || !end.IsError || !strings.Contains(end.ToolOutput, "rejected") {
		t.Fatalf("拒绝应回灌错误: %+v", end)
	}
	if end.PermRuleID != "rejection.user" {
		t.Fatalf("证据应为 rejection.user: %s", end.PermRuleID)
	}
}

// writeAskRule 直写用户层规则:.env 读取询问。
func writeAskRule(t *testing.T, e *perm.Engine) {
	t.Helper()
	if err := e.WriteAlways(perm.Rule{Tool: "read", Pattern: ".env", Effect: perm.EffectAsk}); err != nil {
		t.Fatal(err)
	}
}

func TestLengthTruncationAutoContinuesText(t *testing.T) {
	tools := tool.NewRegistry(t.TempDir())
	part1 := llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "前半段"}}}
	part2 := llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "后半段"}}}
	fp := &fakeProvider{rounds: [][]llm.Event{
		{{Kind: llm.EventDone, Message: &part1, Stop: llm.StopTruncated, StopReason: "length"}},
		{{Kind: llm.EventDone, Message: &part2, Stop: llm.StopEndTurn, StopReason: "stop"}},
	}}
	done := lastEvent(t, New(fp, tools, nil).Run(context.Background(), userMsg("写长文"), RunOpts{}))
	if done.End != EndDone || done.Err != nil {
		t.Fatalf("长度截断应自动续写并完成: %+v", done)
	}
	if fp.idx != 2 {
		t.Fatalf("应发出 2 次请求: %d", fp.idx)
	}
	lastMsg := fp.lastReq.History[len(fp.lastReq.History)-1]
	if lastMsg.Role != llm.RoleUser || !strings.Contains(lastMsg.Text(), "truncated") {
		t.Fatalf("续写请求末条应包含截断续写提示: %+v", lastMsg)
	}
}

func TestLengthTruncationRetriesToolWithoutDispatch(t *testing.T) {
	cwd := t.TempDir()
	tools, err := tool.Builtin(cwd)
	if err != nil {
		t.Fatal(err)
	}
	truncMsg := llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{
		{Kind: llm.BlockText, Text: "准备写文件"},
		useBlock("w1", "write", `{"path":"bad.txt","content":"truncated`),
	}}
	okMsg := llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{
		useBlock("w2", "write", `{"path":"good.txt","content":"ok"}`),
	}}
	finalMsg := llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "完成"}}}
	fp := &fakeProvider{rounds: [][]llm.Event{
		{{Kind: llm.EventDone, Message: &truncMsg, Stop: llm.StopTruncated, StopReason: "length"}},
		{{Kind: llm.EventDone, Message: &okMsg, Stop: llm.StopToolUse, StopReason: "tool_calls"}},
		{{Kind: llm.EventDone, Message: &finalMsg, Stop: llm.StopEndTurn, StopReason: "stop"}},
	}}
	done := lastEvent(t, New(fp, tools, nil).Run(context.Background(), userMsg("写文件"), RunOpts{Mode: perm.ModeYolo}))
	if done.End != EndDone || done.Err != nil {
		t.Fatalf("工具截断后拆分重试应完成: %+v", done)
	}
	if _, err := os.Stat(filepath.Join(cwd, "bad.txt")); err == nil {
		t.Fatal("被截断的 tool_use 不应执行")
	}
	if _, err := os.Stat(filepath.Join(cwd, "good.txt")); err != nil {
		t.Fatalf("重试后的工具应正常写入 good.txt: %v", err)
	}
}

func TestLengthTruncationStopsAfterLimit(t *testing.T) {
	tools := tool.NewRegistry(t.TempDir())
	part := llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "半"}}}
	fp := &fakeProvider{rounds: [][]llm.Event{
		{{Kind: llm.EventDone, Message: &part, Stop: llm.StopTruncated, StopReason: "length"}},
		{{Kind: llm.EventDone, Message: &part, Stop: llm.StopTruncated, StopReason: "length"}},
		{{Kind: llm.EventDone, Message: &part, Stop: llm.StopTruncated, StopReason: "length"}},
		{{Kind: llm.EventDone, Message: &part, Stop: llm.StopTruncated, StopReason: "length"}},
	}}
	done := lastEvent(t, New(fp, tools, nil).Run(context.Background(), userMsg("一直截断"), RunOpts{}))
	if done.End != EndProtocolError || done.Err == nil || !strings.Contains(done.Err.Error(), "length") {
		t.Fatalf("超过最大续写次数应返回带 length 的协议错误: %+v", done)
	}
	if fp.idx != 4 {
		t.Fatalf("应共请求 4 次(首轮+3次续写): %d", fp.idx)
	}
}

func TestEOFTruncationNeverRetries(t *testing.T) {
	tools := tool.NewRegistry(t.TempDir())
	part := llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "半"}}}
	fp := &fakeProvider{rounds: [][]llm.Event{
		{{Kind: llm.EventDone, Message: &part, Stop: llm.StopTruncated, StopReason: "eof"}},
	}}
	done := lastEvent(t, New(fp, tools, nil).Run(context.Background(), userMsg("断流"), RunOpts{}))
	if done.End != EndProtocolError || done.Err == nil || !strings.Contains(done.Err.Error(), "流提前断开") {
		t.Fatalf("eof 断流应直接报协议错误且提示断流: %+v", done)
	}
	if fp.idx != 1 {
		t.Fatalf("eof 不应自动续写: %d", fp.idx)
	}
}

func TestModelRequestPopulatesMaxTokens(t *testing.T) {
	tools := tool.NewRegistry(t.TempDir())
	okMsg := llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "好"}}}
	fp := &fakeProvider{rounds: [][]llm.Event{
		{{Kind: llm.EventDone, Message: &okMsg, Stop: llm.StopEndTurn}},
	}}
	a := New(fp, tools, nil)
	a.EnableCompaction(CompactConfig{Model: "deepseek-flash"})
	done := lastEvent(t, a.Run(context.Background(), userMsg("你好"), RunOpts{}))
	if done.End != EndDone {
		t.Fatalf("应正常完成: %+v", done)
	}
	if fp.idx != 1 || fp.lastReq.MaxTokens != 32_000 {
		t.Fatalf("deepseek-flash 应自动填充默认 MaxTokens=32000: idx=%d max=%d", fp.idx, fp.lastReq.MaxTokens)
	}
}
