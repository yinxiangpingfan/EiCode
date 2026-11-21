// Package agent 拥有 EiCode 的 ReAct 循环与工具执行调度:
// 流式请求 → Done 见工具调用 → 分批执行(连续可并行才并发)→ 结果按原序回灌 → 再请求,
// 直到模型不再调用工具、轮数预算触顶、上层取消/截止或请求/协议错误。
// 对 TUI 只暴露事件 channel,不暴露 Provider;循环契约权威见本目录 SPEC.md。
package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"eicode/internal/envsnap"
	"eicode/internal/llm"
	"eicode/internal/logx"
	"eicode/internal/prompts"
	"eicode/internal/tool"
)

// DefaultMaxModelCalls 每次用户请求的模型调用上限默认值(YAML max_model_calls 可调)。
const DefaultMaxModelCalls = 100

// EventKind 对上层(TUI)的事件种类。
type EventKind int

const (
	EventUser          EventKind = iota // 轮首用户消息(供非 TUI 消费者;TUI 已自行渲染)
	EventThinkingDelta                  // 思考增量(透传)
	EventTextDelta                      // 正文增量(透传)
	EventToolStart                      // 工具开始执行
	EventToolEnd                        // 工具执行结束
	EventTurnDone                       // 唯一终止事件:携带终止原因,此后 channel 关闭
)

// EndReason 终止原因。
type EndReason int

const (
	EndDone          EndReason = iota // 正常完成(模型不再调用工具)
	EndCapped                         // 触顶:预算内最后一次模型调用已用于收尾
	EndCanceled                       // 上层取消(context.Canceled)
	EndDeadline                       // 上层截止时间到期
	EndRequestError                   // 模型请求错误
	EndProtocolError                  // 响应异常(结束信号与工具调用冲突/服务商截断)
)

func (r EndReason) String() string {
	switch r {
	case EndCapped:
		return "capped"
	case EndCanceled:
		return "canceled"
	case EndDeadline:
		return "deadline"
	case EndRequestError:
		return "request_error"
	case EndProtocolError:
		return "protocol_error"
	}
	return "done"
}

// Event agent 对外事件。工具事件带 ToolID:并发执行时各行独立更新。
type Event struct {
	Kind EventKind
	Text string // delta 文本 / User 消息文本

	ToolID        string // ToolStart/ToolEnd
	ToolName      string
	ArgsSummary   string // ToolStart:参数摘要
	ToolArgs      string // ToolStart: complete arguments for the detail view
	ResultSummary string // ToolEnd:结果摘要
	ToolOutput    string // ToolEnd: multiline result as returned by the registry
	ToolDiff      string // ToolEnd: optional local edit diff
	IsError       bool   // ToolEnd:是否工具错误
	ElapsedMS     int64  // ToolEnd

	Message *llm.Message  // User/TurnDone:消息
	Turn    []llm.Message // TurnDone:本轮新增的消息(含首轮用户输入,供落盘)
	History []llm.Message // TurnDone:完整会话历史
	Usage   llm.Usage     // TurnDone:整轮累计
	End     EndReason     // TurnDone:终止原因
	Err     error         // TurnDone(请求/协议错误):错误详情
}

// RunOpts 一次 Run 的模式与预算;Run 开始时固定,期间不变。
type RunOpts struct {
	Mode          tool.Mode // 默认 ModeBuild
	MaxModelCalls int       // <=0 用 DefaultMaxModelCalls
	PlanTurns     int       // Plan 模式内(含本轮)的第几个用户轮,1 起;<=0 按 1 处理
	CacheKey      string    // 会话 id:anthropic 顶层 cache_control 自动缓存;OpenAI 系 prompt_cache_key
	GitWatch      bool      // 开启 git 变更探测与补发
}

// Agent ReAct 循环执行器。
type Agent struct {
	provider llm.Provider
	tools    *tool.Registry
	git      *gitWatcher
}

// New 构造 agent;provider 与 tools 由 cmd 层装配。
func New(provider llm.Provider, tools *tool.Registry) *Agent {
	return &Agent{provider: provider, tools: tools, git: newGitWatcher(false)}
}

// EnableGitWatch 开启 git 变更探测(首次探测只建立基线)。
func (a *Agent) EnableGitWatch() { a.git.setEnabled(true) }

// SetGitBaseline 以给定状态初始化 git 基线(新会话用环境快照时的状态;
// 缺省时首次探测建立基线,不补发)。
func (a *Agent) SetGitBaseline(g envsnap.GitState) { a.git.setBaseline(g) }

// Run 跑完整一轮:history 末条应为用户输入。
// 事件流以携带终止原因的 TurnDone 结束并关闭;ctx 取消 = 停止派发后续工作,
// 已完成与可确认的结果照常回灌并落盘。
func (a *Agent) Run(ctx context.Context, history []llm.Message, opts RunOpts) <-chan Event {
	if opts.MaxModelCalls <= 0 {
		opts.MaxModelCalls = DefaultMaxModelCalls
	}
	if opts.PlanTurns <= 0 {
		opts.PlanTurns = 1
	}
	a.git.setEnabled(opts.GitWatch)
	ch := make(chan Event, 64)
	r := &runner{a: a, ch: ch, mode: opts.Mode, budget: opts.MaxModelCalls,
		planTurns: opts.PlanTurns, cacheKey: opts.CacheKey, sys: prompts.System()}
	go func() {
		defer close(ch)
		r.loop(ctx, append([]llm.Message(nil), history...))
	}()
	return ch
}

// runner 一轮循环的状态。
type runner struct {
	a         *Agent
	ch        chan Event
	mode      tool.Mode
	budget    int
	planTurns int    // Plan 模式内用户轮次(1 起)
	cacheKey  string // 会话 id,随每个请求发送
	sys       string // 稳定系统提示词(与模式无关)

	total llm.Usage

	orphan atomic.Bool // 消费者失联:丢弃后续事件,避免 goroutine 泄漏
}

// send 事件发送;消费者失联(超时)后直接丢弃。
// 终止事件也走这里:正常路径 TUI 必消费到关闭。
func (r *runner) send(ev Event) {
	if r.orphan.Load() {
		return
	}
	select {
	case r.ch <- ev:
	case <-time.After(2 * time.Second):
		r.orphan.Store(true)
	}
}

func (r *runner) loop(ctx context.Context, hist []llm.Message) {
	base := len(hist) - 1 // 本轮首条(用户输入)在历史中的下标
	if base >= 0 {
		r.send(Event{Kind: EventUser, Message: &hist[base], Text: hist[base].Text()})
	}
	// 轮首注入:补充消息(Plan 节奏/git 变更)紧随用户输入,持久入历史。
	hist = r.injectTurnNotices(hist)

	sawTools := false
	for calls := 0; calls < r.budget; calls++ {
		if reason, canceled := endReasonForContext(ctx, nil); canceled {
			r.finish(reason, nil, hist, base)
			return
		}
		final := calls == r.budget-1
		if final && sawTools { // 触顶收尾:补充消息注入收尾指令 + 不提供工具
			hist = append(hist, reminderMessage(prompts.Reminder(prompts.NoticeWrapUp)))
		}
		req := llm.Request{History: hist, System: r.sys, CacheKey: r.cacheKey}
		if !final {
			req.Tools = r.a.tools.SpecsFor(r.mode)
		}

		done, streamErr, err := r.streamOnce(ctx, req)
		if err != nil || streamErr != nil {
			e := err
			if e == nil {
				e = streamErr
			}
			if reason, ctxErr := endReasonForContext(ctx, e); ctxErr {
				r.finish(reason, nil, hist, base)
				return
			}
			r.finish(EndRequestError, e, hist, base)
			return
		}
		m := done.Message
		if m == nil {
			if reason, canceled := endReasonForContext(ctx, nil); canceled {
				r.finish(reason, nil, hist, base)
			} else {
				r.finish(EndProtocolError, fmt.Errorf("流结束但没有聚合消息"), hist, base)
			}
			return
		}
		r.total.InputTokens += done.Usage.InputTokens
		r.total.OutputTokens += done.Usage.OutputTokens
		r.total.CachedTokens += done.Usage.CachedTokens
		r.total.CacheWriteTokens += done.Usage.CacheWriteTokens
		r.total.ElapsedMS += done.Usage.ElapsedMS

		if done.Partial || (done.Stop == llm.StopTruncated && ctx.Err() != nil) {
			if reason, canceled := endReasonForContext(ctx, nil); canceled {
				r.finish(reason, nil, appendAssistantText(hist, m), base)
			} else {
				r.finish(EndProtocolError, fmt.Errorf("流在没有完成信号时结束"), hist, base)
			}
			return
		}

		var uses []llm.ToolUse
		for _, b := range m.Blocks {
			if b.Kind == llm.BlockToolUse && b.ToolUse != nil {
				uses = append(uses, *b.ToolUse)
			}
		}

		switch {
		case done.Stop == llm.StopTruncated:
			r.finish(EndProtocolError, fmt.Errorf("模型响应被截断"), hist, base)
			return
		case done.Stop == llm.StopEndTurn && len(uses) > 0:
			r.finish(EndProtocolError, fmt.Errorf("模型同时给出结束信号与工具调用"), hist, base)
			return
		case final && len(uses) > 0:
			r.finish(EndCapped, nil, appendAssistantText(hist, m), base)
			return
		}

		hist = append(hist, *m)
		if len(uses) == 0 {
			if final && sawTools {
				r.finish(EndCapped, nil, hist, base)
			} else {
				r.finish(EndDone, nil, hist, base)
			}
			return
		}

		sawTools = true
		results, stopped := r.runBatches(ctx, uses)
		hist = append(hist, llm.Message{Role: llm.RoleUser, Blocks: results})
		if stopped {
			if reason, ctxErr := endReasonForContext(ctx, ctx.Err()); ctxErr {
				r.finish(reason, nil, hist, base)
				return
			}
		}
	}
	// 不可达:预算末次(calls == budget-1)各分支均 return
	r.finish(EndCapped, nil, hist, base)
}

// streamOnce 消费一次模型流:透传增量,返回聚合完成事件与流内错误。
func (r *runner) streamOnce(ctx context.Context, req llm.Request) (llm.Event, error, error) {
	stream, err := r.a.provider.Stream(ctx, req)
	if err != nil {
		return llm.Event{}, nil, err
	}
	var done llm.Event
	var streamErr error
	for ev := range stream {
		switch ev.Kind {
		case llm.EventThinkingDelta:
			r.send(Event{Kind: EventThinkingDelta, Text: ev.Text})
		case llm.EventTextDelta:
			r.send(Event{Kind: EventTextDelta, Text: ev.Text})
		case llm.EventError:
			streamErr = ev.Err
		case llm.EventDone:
			done = ev
		}
	}
	return done, streamErr, nil
}

// runBatches 分批执行:连续 CanParallel 的调用组成并发批,
// 不可并行的调用独占一批;上一批完成后才开始下一批。
// 返回按原调用顺序的结果块;stopped = 因取消/截止提前停止。
func (r *runner) runBatches(ctx context.Context, uses []llm.ToolUse) ([]llm.Block, bool) {
	results := make([]llm.Block, len(uses))
	started := make([]bool, len(uses))
	stopped := false
	for _, batch := range r.batches(uses) {
		if ctx.Err() != nil {
			stopped = true
			break
		}
		if len(batch) == 1 {
			i := batch[0]
			started[i] = true
			results[i] = r.execOne(ctx, uses[i])
		} else {
			var wg sync.WaitGroup
			for _, i := range batch {
				started[i] = true
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					results[i] = r.execOne(ctx, uses[i])
				}(i)
			}
			wg.Wait()
		}
		if ctx.Err() != nil {
			stopped = true
			break
		}
	}
	if stopped {
		for i := range uses {
			if !started[i] {
				results[i] = resultBlock(uses[i], prompts.ToolNotDispatched, true)
			}
		}
	}
	return results, stopped
}

// batches 按原调用顺序切批:连续可并行的成批,不可并行的独占。
func (r *runner) batches(uses []llm.ToolUse) [][]int {
	var out [][]int
	for i := 0; i < len(uses); {
		if t, ok := r.a.tools.Get(uses[i].Name); ok && t.CanParallel {
			j := i
			for j < len(uses) {
				t, ok := r.a.tools.Get(uses[j].Name)
				if !ok || !t.CanParallel {
					break
				}
				j++
			}
			batch := make([]int, 0, j-i)
			for k := i; k < j; k++ {
				batch = append(batch, k)
			}
			out = append(out, batch)
			i = j
			continue
		}
		out = append(out, []int{i})
		i++
	}
	return out
}

// execOne 执行单个工具调用,发 ToolStart/ToolEnd 事件,返回 ToolResult 块。
func (r *runner) execOne(ctx context.Context, u llm.ToolUse) llm.Block {
	r.send(Event{
		Kind: EventToolStart, ToolID: u.ID, ToolName: u.Name,
		ArgsSummary: summarizeArgs(u.Input), ToolArgs: string(u.Input),
	})
	start := time.Now()
	res := r.a.tools.Execute(ctx, r.mode, u.Name, u.Input)
	elapsed := time.Since(start).Milliseconds()
	logx.Dev().Info("tool", "name", u.Name, "id", u.ID, "ms", elapsed, "is_error", res.IsError)
	r.send(Event{
		Kind: EventToolEnd, ToolID: u.ID, ToolName: u.Name,
		ResultSummary: summarizeResult(res.Content), ToolOutput: res.Content, ToolDiff: res.Diff,
		IsError: res.IsError, ElapsedMS: elapsed,
	})
	b := resultBlock(u, res.Content, res.IsError)
	b.ToolResult.Diff = res.Diff
	return b
}

// resultBlock 构造回灌用的 ToolResult 块。
func resultBlock(u llm.ToolUse, content string, isError bool) llm.Block {
	return llm.Block{
		Kind:       llm.BlockToolResult,
		ToolResult: &llm.ToolResult{ToolID: u.ID, Name: u.Name, Content: content, IsError: isError},
	}
}

// finish 发送终止事件。
func (r *runner) finish(end EndReason, err error, hist []llm.Message, base int) {
	var msg *llm.Message
	if n := len(hist); n > 0 && hist[n-1].Role == llm.RoleAssistant {
		msg = &hist[n-1]
	}
	ev := Event{
		Kind: EventTurnDone, Message: msg, Turn: hist[max(base, 0):], History: hist,
		Usage: r.total, End: end, Err: err,
	}
	r.send(ev)
}

// endReasonForContext 结合 ctx 实际状态与错误判断是否取消/截止类终止。
func endReasonForContext(ctx context.Context, err error) (EndReason, bool) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			return EndDeadline, true
		}
		return EndCanceled, true
	}
	if err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		if errors.Is(err, context.DeadlineExceeded) {
			return EndDeadline, true
		}
		return EndCanceled, true
	}
	return EndDone, false
}

func appendAssistantText(hist []llm.Message, m *llm.Message) []llm.Message {
	if text := m.Text(); text != "" {
		hist = append(hist, llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: text}}})
	}
	return hist
}

// summarizeArgs 参数摘要(压缩空白,截断)。
func summarizeArgs(in []byte) string {
	s := strings.Join(strings.Fields(string(in)), " ")
	if len(s) > 160 {
		s = s[:160] + "…"
	}
	return s
}

// summarizeResult 结果摘要(单行化,截断)。
func summarizeResult(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	r := []rune(s)
	if len(r) > 120 {
		s = string(r[:120]) + "…"
	}
	if s == "" {
		s = "(空)"
	}
	return s
}
