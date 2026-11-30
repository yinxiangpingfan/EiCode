package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"eicode/internal/compact"
	"eicode/internal/llm"
	"eicode/internal/tool"
)

// scriptedProvider 按请求特征分流:摘要请求(System 为摘要 Prompt、无工具)返回脚本摘要;
// 普通请求按序返回 rounds。
type scriptedProvider struct {
	rounds    [][]llm.Event
	idx       int
	summaries []string // 摘要请求依次返回的文本
	sumIdx    int
	sumErrs   []error // 摘要请求依次返回的错误(优先于 summaries)
	reqs      []llm.Request
	overflowN int // 普通请求前 N 次返回超限错误
	overErr   error
}

func (p *scriptedProvider) Name() string { return "scripted" }

func (p *scriptedProvider) Stream(ctx context.Context, req llm.Request) (<-chan llm.Event, error) {
	p.reqs = append(p.reqs, req)
	ch := make(chan llm.Event, 4)
	if len(req.Tools) == 0 && strings.HasPrefix(req.System, "You are performing a CONTEXT COMPACTION") {
		if p.sumIdx < len(p.sumErrs) && p.sumErrs[p.sumIdx] != nil {
			err := p.sumErrs[p.sumIdx]
			p.sumIdx++
			ch <- llm.Event{Kind: llm.EventError, Err: err}
			close(ch)
			return ch, nil
		}
		var text string
		if p.sumIdx < len(p.summaries) {
			text = p.summaries[p.sumIdx]
		}
		p.sumIdx++
		m := llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: text}}}
		ch <- llm.Event{Kind: llm.EventDone, Message: &m, Usage: llm.Usage{InputTokens: 100, OutputTokens: 50}}
		close(ch)
		return ch, nil
	}
	if p.overflowN > 0 {
		p.overflowN--
		ch <- llm.Event{Kind: llm.EventError, Err: p.overErr}
		close(ch)
		return ch, nil
	}
	if p.idx >= len(p.rounds) {
		return nil, context.Canceled
	}
	evs := p.rounds[p.idx]
	p.idx++
	for _, e := range evs {
		if e.Kind == llm.EventDone && e.Usage.InputTokens == 10 {
			// 真实场景里主请求 usage 反映真实上下文大小;测试里按历史规模给出,便于下一轮估算
			e.Usage.InputTokens = uint64(compact.EstimateHistory(req.History))
		}
		ch <- e
	}
	close(ch)
	return ch, nil
}

func longHistory(n int) []llm.Message {
	h := []llm.Message{{Role: llm.RoleUser, Origin: llm.OriginEnv, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "<env>x</env>"}}}}
	for i := 0; i < n; i++ {
		h = append(h,
			llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: strings.Repeat("用户问题", 200)}}},
			llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: strings.Repeat("回答内容", 400)}}},
		)
	}
	return h
}

// 自动压缩:历史估算超过阈值时,请求前先调一次摘要,再发主请求;事件流含 EventCompact。
func TestAutoCompactBeforeRequest(t *testing.T) {
	tools, _ := tool.Builtin(t.TempDir())
	fp := &scriptedProvider{
		rounds:    [][]llm.Event{{doneMsg(llm.Block{Kind: llm.BlockText, Text: "ok"})}},
		summaries: []string{"<analysis>x</analysis><summary>\n1. Primary Request: 测试\n</summary>"},
	}
	a := New(fp, tools, nil)
	a.EnableCompaction(CompactConfig{Model: "unknown", ContextWindow: 20_000, MaxOutput: 4_000}) // 阈值 20000-4000-20000<0 → 5000
	hist := longHistory(40)                                                                      // 远超阈值
	hist = append(hist, llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "继续"}}})
	var gotCompact *Event
	var done Event
	for ev := range a.Run(context.Background(), hist, RunOpts{}) {
		if ev.Kind == EventCompact {
			e := ev
			gotCompact = &e
		}
		if ev.Kind == EventTurnDone {
			done = ev
		}
	}
	if gotCompact == nil || gotCompact.Compact == nil || !gotCompact.Compact.OK {
		t.Fatalf("应触发自动压缩: %+v", gotCompact)
	}
	if gotCompact.Compact.Trigger != compact.TriggerAuto {
		t.Fatalf("触发方式: %v", gotCompact.Compact.Trigger)
	}
	// 主请求历史应已压缩:含摘要消息、边界提示,且用户「继续」仍在
	var mainReq *llm.Request
	for i := range fp.reqs {
		if len(fp.reqs[i].Tools) > 0 {
			mainReq = &fp.reqs[i]
			break
		}
	}
	if mainReq == nil {
		t.Fatal("应有主请求")
	}
	var texts []string
	for _, m := range mainReq.History {
		texts = append(texts, m.Text())
	}
	joined := strings.Join(texts, "\n")
	if !strings.Contains(joined, "Primary Request") || !strings.Contains(joined, "re-read them with the read tool") {
		t.Fatalf("主请求历史应含摘要与边界提示:\n%.300s", joined)
	}
	if mainReq.History[0].Origin != llm.OriginEnv {
		t.Fatal("环境快照应置顶")
	}
	if len(mainReq.History) >= len(hist) {
		t.Fatalf("压缩后历史应变短: %d vs %d", len(mainReq.History), len(hist))
	}
	if done.Kind != EventTurnDone || done.End != EndDone {
		t.Fatalf("应正常完成: %+v", done)
	}
}

// 未达阈值不触发压缩。
func TestNoCompactBelowThreshold(t *testing.T) {
	tools, _ := tool.Builtin(t.TempDir())
	fp := &scriptedProvider{rounds: [][]llm.Event{{doneMsg(llm.Block{Kind: llm.BlockText, Text: "ok"})}}}
	a := New(fp, tools, nil)
	a.EnableCompaction(CompactConfig{Model: "unknown"})
	hist := []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "hi"}}}}
	for ev := range a.Run(context.Background(), hist, RunOpts{}) {
		if ev.Kind == EventCompact {
			t.Fatal("未达阈值不应压缩")
		}
	}
	if fp.sumIdx != 0 {
		t.Fatal("不应发起摘要请求")
	}
}

// 响应式兜底:API 报超限 → 紧急压缩 → 重试同一请求成功。
func TestReactiveCompactOnOverflow(t *testing.T) {
	tools, _ := tool.Builtin(t.TempDir())
	fp := &scriptedProvider{
		rounds:    [][]llm.Event{{doneMsg(llm.Block{Kind: llm.BlockText, Text: "recovered"})}},
		summaries: []string{"<summary>1. Primary Request: x</summary>"},
		overflowN: 1,
		overErr:   errString("anthropic: prompt_too_long: too long"),
	}
	a := New(fp, tools, nil)
	a.EnableCompaction(CompactConfig{Model: "unknown"})
	hist := longHistory(10)
	hist = append(hist, llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "go"}}})
	var compactEvents []*Event
	var done Event
	for ev := range a.Run(context.Background(), hist, RunOpts{}) {
		if ev.Kind == EventCompact {
			e := ev
			compactEvents = append(compactEvents, &e)
		}
		if ev.Kind == EventTurnDone {
			done = ev
		}
	}
	if len(compactEvents) != 1 || compactEvents[0].Compact.Trigger != compact.TriggerOverflow {
		t.Fatalf("应有一次超限紧急压缩: %+v", compactEvents)
	}
	if done.End != EndDone || done.Message == nil || done.Message.Text() != "recovered" {
		t.Fatalf("重试应成功: %+v", done)
	}
	// 普通请求共两次:首次超限,重试成功
	if n := countMainReqs(fp.reqs); n != 2 {
		t.Fatalf("主请求应 2 次: %d", n)
	}
}

// 熔断:自动压缩连续失败 3 次后不再自动触发;手动压缩成功后恢复。
func TestBreakerTripsAndManualResets(t *testing.T) {
	tools, _ := tool.Builtin(t.TempDir())
	okTurn := doneMsg(llm.Block{Kind: llm.BlockText, Text: "ok"})
	fp := &scriptedProvider{
		rounds:  [][]llm.Event{{okTurn}, {okTurn}, {okTurn}, {okTurn}, {okTurn}},
		sumErrs: []error{errString("boom"), errString("boom"), errString("boom"), errString("boom")},
	}
	a := New(fp, tools, nil)
	a.EnableCompaction(CompactConfig{Model: "unknown", ContextWindow: 20_000, MaxOutput: 4_000})
	hist := longHistory(40)
	hist = append(hist, llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "q"}}})

	run := func() {
		for ev := range a.Run(context.Background(), hist, RunOpts{}) {
			if ev.Kind == EventTurnDone {
				break
			}
		}
	}
	// 跑 3 轮,每轮自动压缩失败一次
	for i := 0; i < 3; i++ {
		run()
	}
	if !a.Compactor().Breaker().Tripped() {
		t.Fatalf("连续 3 次失败后应熔断(sumIdx=%d)", fp.sumIdx)
	}
	// 第 4 轮:不再自动触发摘要
	before := fp.sumIdx
	run()
	if fp.sumIdx != before {
		t.Fatal("熔断后不应再自动触发摘要")
	}
	// 手动压缩成功 → 恢复
	fp.sumErrs = nil
	fp.summaries = []string{"<summary>ok</summary>"}
	fp.sumIdx = 0
	_, res, ok := a.cmp.CompactNow(context.Background(), hist, "")
	if !ok || !res.OK {
		t.Fatalf("手动压缩应成功: %+v", res)
	}
	if a.Compactor().Breaker().Tripped() {
		t.Fatal("手动成功后应恢复自动触发")
	}
}

type errString string

func (e errString) Error() string { return string(e) }

func countMainReqs(reqs []llm.Request) int {
	n := 0
	for _, r := range reqs {
		if len(r.Tools) > 0 {
			n++
		}
	}
	return n
}

// 手动压缩入口:事件流以 EventCompactDone 终止。
func TestManualCompactStream(t *testing.T) {
	tools, _ := tool.Builtin(t.TempDir())
	fp := &scriptedProvider{summaries: []string{"<summary>\n1. Primary Request: 手动\n</summary>"}}
	a := New(fp, tools, nil)
	a.EnableCompaction(CompactConfig{Model: "unknown"})
	var evs []Event
	for ev := range a.Compact(context.Background(), longHistory(30), "") {
		evs = append(evs, ev)
	}
	if len(evs) != 1 || evs[0].Kind != EventCompactDone || evs[0].Compact == nil || !evs[0].Compact.OK {
		t.Fatalf("手动压缩事件: %+v", evs)
	}
	if evs[0].Compact.Trigger != compact.TriggerManual {
		t.Fatalf("触发方式: %v", evs[0].Compact.Trigger)
	}
	// 压缩消息序列:摘要 → 边界提示
	msgs := evs[0].Compact.Messages
	if len(msgs) < 2 || !strings.Contains(msgs[0].Text(), "<summary>") || !strings.Contains(msgs[1].Text(), "re-read them") {
		t.Fatalf("压缩消息序列: %+v", msgs)
	}
	for _, m := range msgs {
		if m.Origin != llm.OriginReminder {
			t.Fatal("压缩消息应为 reminder 来源")
		}
	}
}

// 压缩后的保留近期原文里,本轮用户输入仍在,且工具配对完整。
func TestCompactKeepsCurrentTurnUserInput(t *testing.T) {
	tools, _ := tool.Builtin(t.TempDir())
	fp := &scriptedProvider{
		rounds:    [][]llm.Event{{doneMsg(llm.Block{Kind: llm.BlockText, Text: "ok"})}},
		summaries: []string{"<summary>x</summary>"},
	}
	a := New(fp, tools, nil)
	a.EnableCompaction(CompactConfig{Model: "unknown", ContextWindow: 20_000, MaxOutput: 4_000})
	hist := longHistory(40)
	hist = append(hist,
		llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "CURRENT-QUESTION"}}},
	)
	var done Event
	for ev := range a.Run(context.Background(), hist, RunOpts{}) {
		if ev.Kind == EventTurnDone {
			done = ev
		}
	}
	// TurnDone.Turn 从本轮用户输入起算
	if len(done.Turn) == 0 || done.Turn[0].Text() != "CURRENT-QUESTION" {
		t.Fatalf("本轮用户输入应在 Turn 首条: %+v", done.Turn)
	}
	// 历史里不能有孤立 tool_result
	for i, m := range done.History {
		if i == 0 {
			continue
		}
		for _, b := range m.Blocks {
			if b.Kind == llm.BlockToolResult {
				prev := done.History[i-1]
				if prev.Role != llm.RoleAssistant {
					t.Fatalf("位置 %d 的 tool_result 前一条应为 assistant", i)
				}
			}
		}
	}
}

// L1 决策冻结模式的核心承诺:请求视图里是短预览,但持久化历史(Turn/History)里仍是工具原文;
// 且同一组结果的视图在后续轮次逐字节相同(前缀缓存稳定)。
func TestL1ViewOnlyRequestHistoryKeepsOriginal(t *testing.T) {
	cwd := t.TempDir()
	r := tool.NewRegistry(cwd)
	big := strings.Repeat("x", 30<<10) // 单个不超工具层 50KB;同一条消息里两个合计 60KB > L1 预算 40KB
	if err := r.Register(tool.Tool{
		Name: "big", Description: "big", Schema: json.RawMessage(`{"type":"object"}`), ReadOnly: true, CanParallel: true,
		Validate: func(json.RawMessage) error { return nil },
		Execute:  func(context.Context, json.RawMessage) (tool.Output, error) { return tool.Output{Content: big}, nil },
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(tool.Tool{
		Name: "small", Description: "small", Schema: json.RawMessage(`{"type":"object"}`), ReadOnly: true,
		Validate: func(json.RawMessage) error { return nil },
		Execute:  func(context.Context, json.RawMessage) (tool.Output, error) { return tool.Output{Content: "tiny"}, nil },
	}); err != nil {
		t.Fatal(err)
	}
	okTurn := doneMsg(llm.Block{Kind: llm.BlockText, Text: "ok"})
	fp := &scriptedProvider{rounds: [][]llm.Event{
		// 同一次响应里并行调用两次:两个结果落在同一条 user 消息里 → 触发单消息合计预算
		{doneMsg(
			llm.Block{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{ID: "b1", Name: "big", Input: json.RawMessage(`{}`)}},
			llm.Block{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{ID: "b2", Name: "big", Input: json.RawMessage(`{}`)}},
		)},
		// 再调一次(小结果):让后续还有带「大结果」历史的请求,用于比较视图是否逐字节相同
		{doneMsg(llm.Block{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{ID: "s1", Name: "small", Input: json.RawMessage(`{}`)}})},
		{okTurn}, {okTurn},
	}}
	a := New(fp, r, nil)
	a.EnableCompaction(CompactConfig{Model: "unknown", SpillDir: t.TempDir()})
	a.Compactor().SetToolResultBudget(40 << 10)
	var done Event
	for ev := range a.Run(context.Background(), []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "go"}}}}, RunOpts{}) {
		if ev.Kind == EventTurnDone {
			done = ev
		}
	}
	if done.End != EndDone {
		t.Fatalf("应完成: %+v", done)
	}
	// 持久化历史:两个工具结果都是原文
	var orig int
	for _, m := range done.History {
		for _, b := range m.Blocks {
			if b.ToolResult != nil && b.ToolResult.Name == "big" && b.ToolResult.Content == big {
				orig++
			}
		}
	}
	if orig != 2 {
		t.Fatalf("持久历史应保留 2 份工具原文: %d", orig)
	}
	// 拿到工具结果后的那次请求:视图里恰好一个被替换为短预览(60K→一个 3K 预览后合计 33K < 40K)
	var views []string
	for _, rq := range fp.reqs {
		if len(rq.Tools) == 0 || len(rq.History) < 3 {
			continue
		}
		var cur []string
		for _, m := range rq.History {
			for _, b := range m.Blocks {
				if b.Kind == llm.BlockToolResult && b.ToolResult.Name == "big" {
					cur = append(cur, b.ToolResult.Content)
				}
			}
		}
		if len(cur) == 2 {
			views = append(views, strings.Join(cur, "\x00"))
		}
	}
	if len(views) == 0 {
		t.Fatal("应有带工具结果的请求")
	}
	spilled := strings.Count(views[0], "bytes omitted")
	if spilled != 1 {
		t.Fatalf("视图应恰好替换 1 个结果: %d", spilled)
	}
	// 多轮逐字节冻结由 compact 包 TestL1DecisionFrozenAcrossTurns 覆盖
}

var _ = json.RawMessage{}
var _ = time.Second

// A compaction during a tool loop may retire part of the current turn from the
// model context, but nothing from the turn that is saved to the transcript.
func TestMidTurnCompactPreservesRawTurn(t *testing.T) {
	registry := tool.NewRegistry(t.TempDir())
	const size = 31 << 10
	content := strings.Repeat("x", size)
	if err := registry.Register(tool.Tool{Name: "fixture", Validate: func(json.RawMessage) error { return nil },
		Execute: func(context.Context, json.RawMessage) (tool.Output, error) {
			return tool.Output{Content: content}, nil
		}}); err != nil {
		t.Fatal(err)
	}
	p := &scriptedProvider{summaries: []string{"<summary>archived</summary>"}}
	for _, id := range []string{"first", "second", "third", "fourth"} {
		ev := doneMsg(useBlock(id, "fixture", `{}`))
		if id == "fourth" {
			ev.Usage.InputTokens = 160_000
		}
		p.rounds = append(p.rounds, []llm.Event{ev})
	}
	p.rounds = append(p.rounds, []llm.Event{doneMsg(llm.Block{Kind: llm.BlockText, Text: "done"})})
	a := New(p, registry, nil)
	a.EnableCompaction(CompactConfig{})
	var checkpoint *compact.Result
	var done Event
	for ev := range a.Run(context.Background(), userMsg("ORIGINAL_USER_INPUT"), RunOpts{}) {
		switch ev.Kind {
		case EventCompact:
			checkpoint = ev.Compact
		case EventTurnDone:
			done = ev
		}
	}
	if done.End != EndDone || checkpoint == nil || checkpoint.KeptFrom != 3 {
		t.Fatalf("want a cut after the first tool exchange, got checkpoint %v, end %v", checkpoint != nil, done.End)
	}
	if len(done.Turn) != 10 || done.Turn[0].Text() != "ORIGINAL_USER_INPUT" || done.Turn[9].Text() != "done" {
		t.Fatal("raw turn lost messages during the checkpoint")
	}
	for i := 1; i < 9; i += 2 {
		u, r := done.Turn[i].Blocks[0].ToolUse, done.Turn[i+1].Blocks[0].ToolResult
		if u == nil || r == nil || u.ID != r.ToolID || r.Content != content {
			t.Fatalf("raw tool pair %d was altered", i)
		}
	}
	for _, m := range p.reqs[len(p.reqs)-1].History {
		if m.Text() == "ORIGINAL_USER_INPUT" {
			t.Fatal("model context still contains the compacted raw user message")
		}
	}
}

// 手动压缩的压缩说明(/compact <说明>):附进这一次摘要请求;无参或全空白说明与默认请求字节一致;
// 摘要自身超限降级重试时每次都携带;说明不进入正式摘要或压缩消息;自动压缩走默认指令不携带。
func TestManualCompactFocus(t *testing.T) {
	sumReqs := func(p *scriptedProvider) []llm.Request {
		var out []llm.Request
		for _, r := range p.reqs {
			if len(r.Tools) == 0 && strings.HasPrefix(r.System, "You are performing a CONTEXT COMPACTION") {
				out = append(out, r)
			}
		}
		return out
	}
	tools, _ := tool.Builtin(t.TempDir())
	newAgent := func(fp *scriptedProvider) *Agent {
		a := New(fp, tools, nil)
		a.EnableCompaction(CompactConfig{Model: "unknown"})
		return a
	}
	body := func(r llm.Request) string { return r.History[0].Text() }

	// 无参:关闭思考、不带 focus。
	fp := &scriptedProvider{summaries: []string{"<summary>\n1. Primary Request: 默认\n</summary>"}}
	for range newAgent(fp).Compact(context.Background(), longHistory(30), "") {
	}
	base := sumReqs(fp)
	if len(base) != 1 || strings.Contains(body(base[0]), "<focus>") || base[0].Thinking != nil || len(base[0].Tools) != 0 {
		t.Fatalf("无参手动压缩: %+v", base)
	}

	// 全空白说明 = 默认(字节一致)。
	fp2 := &scriptedProvider{summaries: []string{"<summary>\n1. Primary Request: 默认\n</summary>"}}
	for range newAgent(fp2).Compact(context.Background(), longHistory(30), "  \n ") {
	}
	if got := sumReqs(fp2); len(got) != 1 || body(got[0]) != body(base[0]) {
		t.Fatal("全空白说明应与无参请求一致")
	}

	// 多行说明:原样携带(保留内部换行),不进入正式摘要或压缩消息。
	fp3 := &scriptedProvider{summaries: []string{"<summary>\n1. Primary Request: 侧重点\n</summary>"}}
	focus := "重点保留数据库迁移决策\n和待办"
	var done Event
	for ev := range newAgent(fp3).Compact(context.Background(), longHistory(30), focus) {
		done = ev
	}
	if reqs := sumReqs(fp3); len(reqs) != 1 || !strings.Contains(body(reqs[0]), "<focus>\n"+focus+"\n</focus>") {
		t.Fatalf("摘要请求应原样携带多行说明:\n%s", body(reqs[0]))
	}
	if done.Compact == nil || !done.Compact.OK || strings.Contains(done.Compact.Summary, focus) {
		t.Fatalf("说明不应进入正式摘要: %+v", done)
	}
	for _, m := range done.Compact.Messages {
		if strings.Contains(m.Text(), focus) {
			t.Fatal("说明不应进入压缩消息")
		}
	}

	// 摘要自身超限 → 丢弃最旧轮次重试:重试请求也携带同一段说明,并最终成功。
	fp4 := &scriptedProvider{
		sumErrs:   []error{errString("prompt_too_long: too long")},
		summaries: []string{"", "<summary>\n1. Primary Request: 重试后\n</summary>"},
	}
	var done4 Event
	for ev := range newAgent(fp4).Compact(context.Background(), longHistory(30), "只看部署步骤") {
		done4 = ev
	}
	reqs4 := sumReqs(fp4)
	if len(reqs4) < 2 || done4.Compact == nil || !done4.Compact.OK {
		t.Fatalf("超限后应降级重试并成功: reqs=%d done=%+v", len(reqs4), done4)
	}
	for i, r := range reqs4 {
		if !strings.Contains(body(r), "只看部署步骤") {
			t.Fatalf("第 %d 次摘要请求应携带说明", i)
		}
	}

	// 旧段为空:不发起摘要请求,报没有可压缩的旧历史。
	fp5 := &scriptedProvider{summaries: []string{"<summary>x</summary>"}}
	short := []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "hi"}}}}
	var done5 Event
	for ev := range newAgent(fp5).Compact(context.Background(), short, "说明") {
		done5 = ev
	}
	if done5.Compact != nil || done5.Err == nil || len(sumReqs(fp5)) != 0 {
		t.Fatalf("旧段为空不应请求摘要: %+v", done5)
	}

	// 自动压缩走默认指令:说明不参与。
	okTurn := doneMsg(llm.Block{Kind: llm.BlockText, Text: "ok"})
	fp6 := &scriptedProvider{
		rounds:    [][]llm.Event{{okTurn}},
		summaries: []string{"<summary>\n1. Primary Request: 自动\n</summary>"},
	}
	a6 := New(fp6, tools, nil)
	a6.EnableCompaction(CompactConfig{Model: "unknown", ContextWindow: 20_000, MaxOutput: 4_000})
	hist := longHistory(40)
	hist = append(hist, llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "q"}}})
	var auto int
	for ev := range a6.Run(context.Background(), hist, RunOpts{}) {
		if ev.Kind == EventCompact {
			auto++
		}
	}
	reqs6 := sumReqs(fp6)
	if auto != 1 || len(reqs6) != 1 || strings.Contains(body(reqs6[0]), "<focus>") {
		t.Fatalf("自动压缩不应携带 focus: auto=%d reqs=%d", auto, len(reqs6))
	}
}
