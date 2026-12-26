// Package agent 拥有 EiCode 的 ReAct 循环与工具执行调度:
// 流式请求 → Done 见工具调用 → 分批执行(连续可并行才并发)→ 结果按原序回灌 → 再请求,
// 直到模型不再调用工具、轮数预算触顶、上层取消/截止或请求/协议错误。
// 对 TUI 只暴露事件 channel,不暴露 Provider;循环契约权威见本目录 SPEC.md。
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"eicode/internal/compact"
	"eicode/internal/hook"
	"eicode/internal/llm"
	"eicode/internal/logx"
	"eicode/internal/perm"
	"eicode/internal/prompts"
	"eicode/internal/skill"
	"eicode/internal/tool"
)

// DefaultMaxModelCalls 每次用户请求的模型调用上限默认值(YAML max_model_calls 可调)。
const DefaultMaxModelCalls = 100

// EventKind 对上层(TUI)的事件种类。
type EventKind int

const (
	EventUser           EventKind = iota // 轮首用户消息(供非 TUI 消费者;TUI 已自行渲染)
	EventThinkingDelta                   // 思考增量(透传)
	EventTextDelta                       // 正文增量(透传)
	EventToolStart                       // 工具开始执行
	EventToolEnd                         // 工具执行结束
	EventApprovalAsk                     // 权限询问:等待用户应答(工具已挂起)
	EventApprovalDone                    // 权限询问已处理(once/always/reject/cancel/save_failed)
	EventCompactPending                  // 即将执行一次响应式紧急压缩(状态提示)
	EventCompact                         // 一次压缩完成(自动/响应式,随本轮事件流交付;上层持久化并画分割线)
	EventCompactDone                     // 手动压缩(/compact)的终止事件:此后 channel 关闭
	EventHook                            // 一次 hook 运行(规则 id、事件、动作、耗时、状态、输出摘要)
	EventTurnDone                        // 唯一终止事件:携带终止原因,此后 channel 关闭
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
	ArgsSummary   string           // ToolStart:参数摘要
	ToolArgs      string           // ToolStart: complete arguments for the detail view
	ResultSummary string           // ToolEnd:结果摘要
	ToolOutput    string           // ToolEnd: multiline result as returned by the registry
	ToolDiff      string           // ToolEnd: optional local edit diff
	ToolScript    string           // ToolEnd:codemode 的脚本源码
	ToolCalls     []llm.NestedCall // ToolEnd:codemode 内部的嵌套调用(按发生顺序)
	Spill         string           // ToolEnd:超限结果的完整输出落盘路径
	ToolImages    []llm.Image      // ToolEnd:工具结果里的图片(进模型;文本里有占位行)
	IsError       bool             // ToolEnd:是否工具错误
	ElapsedMS     int64            // ToolEnd
	PermRuleID    string           // ToolEnd/ApprovalAsk:生效判定(决策证据)
	PermReason    string           // ToolEnd/ApprovalAsk:判定原因

	ApprovalID      string       // ApprovalAsk/ApprovalDone
	ApprovalSummary string       // ApprovalAsk:主体摘要(命令/路径)
	ApprovalOptions perm.Options // ApprovalAsk:卡片选项集
	ApprovalChoice  string       // ApprovalDone:once/always/reject/cancel/save_failed

	Compact *compact.Result // Compact/CompactDone:压缩结果(Trigger/Summary/Dropped 等)

	HookRuleID  string // Hook
	HookEvent   string // Hook:事件名
	HookActions string // Hook:动作类型
	HookStatus  string // Hook:ok/failed/denied
	HookOutput  string // Hook:stdout/stderr 摘要

	Message *llm.Message  // User/TurnDone:消息
	Turn    []llm.Message // TurnDone:本轮新增的消息(含首轮用户输入,供落盘)
	History []llm.Message // TurnDone:有效模型历史(不应用 L1);Turn 才是新增的完整原文
	Usage   llm.Usage     // TurnDone:整轮累计
	End     EndReason     // TurnDone:终止原因
	Err     error         // TurnDone(请求/协议错误):错误详情
}

// RunOpts 一次 Run 的档位与预算;Run 开始时固定,期间不变。
type RunOpts struct {
	Mode                       perm.Mode // 默认 ModeDefault(perm.Engine 记录的用户级缺省由 TUI 传入)
	MaxModelCalls              int       // <=0 用 DefaultMaxModelCalls
	PlanTurns                  int       // plan 档内(含本轮)的第几个用户轮,1 起;<=0 按 1 处理
	CacheKey                   string    // 会话 id:anthropic 顶层 cache_control 自动缓存;OpenAI 系 prompt_cache_key
	GitWatch                   bool      // 开启 git 变更探测与补发
	Skill                      string    // Explicit skill to reload and scope this turn to.
	Automatic                  bool      // Task completion turn; cannot delegate further.
	RawOffset, SyntheticPrefix int       // 模型下标到原始历史的偏移，以及替换前缀长度
}

// approvalReply 一次审批询问的用户应答。
type approvalReply struct {
	allow    bool
	always   bool
	feedback string
	canceled bool
}

type approvalEnquiry struct {
	options perm.Options
	ch      chan approvalReply
}

// ToolExecutor 执行一个不在 Registry 里的远端工具(codemode 脚本里的嵌套调用):
// 返回文本结果;err 表示未能执行(传输/协议错误),工具自报的错误用 Result.IsError。
type ToolExecutor func(ctx context.Context, name string, args json.RawMessage) (tool.Result, error)

// MCPServer 摘要来源里的一行:命名空间(mcp__<server>)与一句话简介。
type MCPServer = prompts.MCPServer

// MCPSource 已就绪的 codemode server(每次需要时现取;由 cmd 用 mcp.Manager 适配)。
type MCPSource interface {
	Servers() []MCPServer
}

// ContextSource 会话级上下文来源(AGENTS.md 指令、记忆索引):每个模型请求前现取,
// 内容作为 Request.Prefix 紧跟 <env> 之后送入,不进入原始历史、不参与压缩与持久化。
// 返回的切片可复用底层缓冲,agent 只读。空切片 = 没有上下文。
type ContextSource interface {
	Context() []llm.Message
}

// Agent ReAct 循环执行器。
type Agent struct {
	provider llm.Provider
	tools    *tool.Registry
	perm     *perm.Engine
	git      *gitWatcher
	exec     ToolExecutor // 嵌套调用的执行入口(nil = 不支持,脚本内调用会被拒绝)
	mcp      MCPSource    // MCP server 摘要来源(nil = 没有 MCP)
	hooks    *hook.Engine // hook 规则引擎(nil = 未启用)
	cwd      string       // 会话 cwd(hook 上下文)
	model    string       // 模型名(hook 上下文)

	mcpMu          sync.Mutex
	mcpBuilt       bool              // 本次会话的系统提示词段已生成
	mcpSection     string            // <mcp_servers> 段(会话内恒定)
	mcpKnown       map[string]string // 已告知模型的 server → 简介
	mu             sync.Mutex        // 保护 ctxSrc、cwd、model、pendingNotices、skills
	ctxSrc         ContextSource     // 会话级上下文来源(nil = 无)
	pendingNotices []string          // 待注入的一次性运行时补充消息(如 Worktree 切换)
	skills         *skill.Catalog
	activeSkills   map[string]*skill.Definition
	skillEpoch     uint64
	approvalsMu    sync.Mutex
	approvals      map[string]*approvalEnquiry
	approvalSeq    atomic.Int64
	logsMu         sync.Mutex
	logs           map[string]*nestedLog // 工具调用 ID → 嵌套调用记录
	cmp            *compactState         // 上下文压缩状态(nil = 未启用)
	delegation     *delegation
	child          *childPolicy
}

// SetContextSource 注入会话级上下文来源(AGENTS.md 指令、记忆索引)。
func (a *Agent) SetContextSource(src ContextSource) {
	a.mu.Lock()
	a.ctxSrc = src
	a.mu.Unlock()
}

// ResetGitWatch 重置 git 变更观测基线（Worktree 切换或会话切换后调用）。
func (a *Agent) ResetGitWatch() {
	if a.git != nil {
		a.git.resetBaseline()
	}
}

// EnqueueNotice 追加一条待在下次模型请求边界以 <system-reminder> 注入的补充消息。
func (a *Agent) EnqueueNotice(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	a.mu.Lock()
	a.pendingNotices = append(a.pendingNotices, text)
	a.mu.Unlock()
}

// ClearNotices 清空尚未投递的待注入补充消息队列（供会话切换提交边界防止旧操作提醒串写）。
func (a *Agent) ClearNotices() {
	a.mu.Lock()
	a.pendingNotices = nil
	a.mu.Unlock()
}

func (a *Agent) drainNotices() []string {
	a.mu.Lock()
	if len(a.pendingNotices) == 0 {
		a.mu.Unlock()
		return nil
	}
	out := a.pendingNotices
	a.pendingNotices = nil
	a.mu.Unlock()
	return out
}

// contextPrefix 当前请求的会话级前缀;来源缺失时为空。
func (a *Agent) contextPrefix() []llm.Message {
	a.mu.Lock()
	src := a.ctxSrc
	a.mu.Unlock()
	if src == nil {
		return nil
	}
	msgs := slices.Clone(src.Context())
	for i := range msgs {
		msgs[i].Origin = llm.OriginContext
	}
	return msgs
}

// EnableToolExecutor 注入嵌套调用执行入口(codemode 脚本里的 tools.<name>())。
func (a *Agent) EnableToolExecutor(exec ToolExecutor) { a.exec = exec }

// SetMCPSource 注入 MCP server 摘要来源:会话首个请求前生成系统提示词段,
// 之后变化时经补充消息告知模型。
func (a *Agent) SetMCPSource(src MCPSource) {
	a.mcpMu.Lock()
	a.mcp = src
	a.mcpBuilt = false
	a.mcpMu.Unlock()
}

// NewSession 新会话:系统提示词里的 server 段在下一个请求前按当前状态重新生成;
// 压缩熔断状态一并重置。
func (a *Agent) NewSession() {
	a.mcpMu.Lock()
	a.mcpBuilt, a.mcpSection, a.mcpKnown = false, "", nil
	a.mcpMu.Unlock()
	a.mu.Lock()
	a.pendingNotices = nil
	a.clearSkillsLocked()
	a.mu.Unlock()
	a.git.resetBaseline()
	if a.cmp != nil {
		a.cmp.co.NewSession()
		a.cmp.reset()
	}
}

// systemPrompt 稳定系统提示词 + 会话级 <mcp_servers> 段(首个请求前生成一次,会话内恒定)。
func (a *Agent) systemPrompt() string {
	a.mcpMu.Lock()
	defer a.mcpMu.Unlock()
	if !a.mcpBuilt {
		var servers []MCPServer
		if a.mcp != nil {
			servers = a.mcp.Servers()
		}
		a.mcpSection = prompts.McpServersSection(servers)
		a.mcpKnown = map[string]string{}
		for _, s := range servers {
			a.mcpKnown[s.Name] = s.Summary
		}
		a.mcpBuilt = true
	}
	return prompts.System() + a.mcpSection
}

// mcpNotice 对比当前 server 集合与已告知的内容:新增/简介变化的记为新增,消失的记为移除;
// 无变化返回空串。
func (a *Agent) mcpNotice() string {
	if a.mcp == nil {
		return ""
	}
	a.mcpMu.Lock()
	defer a.mcpMu.Unlock()
	current := map[string]string{}
	for _, s := range a.mcp.Servers() {
		current[s.Name] = s.Summary
	}
	var added, removed []string
	for name, summary := range current {
		if known, ok := a.mcpKnown[name]; !ok || known != summary {
			added = append(added, name)
		}
	}
	for name := range a.mcpKnown {
		if _, ok := current[name]; !ok {
			removed = append(removed, name)
		}
	}
	if len(added) == 0 && len(removed) == 0 {
		return ""
	}
	sort.Strings(added)
	sort.Strings(removed)
	text := prompts.NoticeMcpServersChanged(added, removed)
	for _, n := range added {
		a.mcpKnown[n] = current[n]
	}
	for _, n := range removed {
		delete(a.mcpKnown, n)
	}
	return text
}

// New 构造 agent;provider、tools 与权限引擎由 cmd 层装配。
func New(provider llm.Provider, tools *tool.Registry, engine *perm.Engine) *Agent {
	return &Agent{
		provider: provider, tools: tools, perm: engine,
		git: newGitWatcher(false), approvals: map[string]*approvalEnquiry{},
	}
}

// ReplyApproval 应答一条权限询问。无效应答不消费请求。
// 拒绝会级联拒绝同轮其余挂起询问。
func (a *Agent) ReplyApproval(id string, allow, always bool, feedback string) {
	a.approvalsMu.Lock()
	q, ok := a.approvals[id]
	if !ok || (always && (!allow || q.options != perm.OptionsFull)) {
		a.approvalsMu.Unlock()
		return
	}
	delete(a.approvals, id)
	var cascade []*approvalEnquiry
	if !allow {
		for oid, oq := range a.approvals {
			cascade = append(cascade, oq)
			delete(a.approvals, oid)
		}
	}
	a.approvalsMu.Unlock()
	q.ch <- approvalReply{allow: allow, always: always, feedback: feedback}
	for _, oq := range cascade {
		oq.ch <- approvalReply{} // allow=false 级联拒绝
	}
}

func (a *Agent) registerApproval(id string, options perm.Options) chan approvalReply {
	ch := make(chan approvalReply, 1)
	a.approvalsMu.Lock()
	a.approvals[id] = &approvalEnquiry{options: options, ch: ch}
	a.approvalsMu.Unlock()
	return ch
}

func (a *Agent) unregisterApproval(id string) {
	a.approvalsMu.Lock()
	delete(a.approvals, id)
	a.approvalsMu.Unlock()
}

// EnableGitWatch 开启 git 变更探测。
func (a *Agent) EnableGitWatch() { a.git.setEnabled(true) }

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
	if opts.Mode == "" {
		opts.Mode = perm.ModeDefault
	}
	a.git.setEnabled(opts.GitWatch)
	ch := make(chan Event, 64)
	r := &runner{a: a, ch: ch, mode: opts.Mode, budget: opts.MaxModelCalls,
		planTurns: opts.PlanTurns, cacheKey: opts.CacheKey, sys: a.systemPrompt(), rawOffset: opts.RawOffset, prefixLen: opts.SyntheticPrefix,
		initialSkill: opts.Skill, automatic: opts.Automatic}
	a.mu.Lock()
	r.skillEpoch = a.skillEpoch
	a.mu.Unlock()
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
	mode      perm.Mode
	budget    int
	planTurns int    // plan 档内用户轮次(1 起)
	cacheKey  string // 会话 id,随每个请求发送
	sys       string // 稳定系统提示词(与档位无关)

	initialSkill string
	automatic    bool
	dispatch     llm.Request // snapshot of the request that produced the next tool batch
	skillEpoch   uint64
	skillScopes  []skillScope // Mutated only between batches or by the isolated loader.

	total                llm.Usage
	rawOffset, prefixLen int
	archivedTurn         []llm.Message
	requests             int // 本轮真实发出的模型请求数(含重试)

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
	if r.initialSkill != "" && ctx.Err() == nil {
		if r.runExplicitForkSkill(ctx, hist, base) {
			return
		}
		if err := r.activateSkill(ctx, r.initialSkill); err != nil {
			if reason, canceled := endReasonForContext(ctx, err); canceled {
				r.finish(reason, nil, hist, base)
			} else {
				r.finish(EndRequestError, err, hist, base)
			}
			return
		}
	}
	// 轮首注入:补充消息(Plan 节奏/git 变更)紧随用户输入,持久入历史。
	hist = r.injectTurnNotices(ctx, hist)
	// hook:user_prompt_submit;在途的启动期 hook 与本轮注入在首次请求边界排空。
	if base >= 0 && !r.automatic {
		r.turnStartHook(ctx, hist[base].Text())
	}
	hist = r.drainReminders(ctx, hist)

	sawTools := false
	truncRecoveries := 0
	const maxTruncationRecoveries = 3
	for calls := 0; calls < r.budget; calls++ {
		if reason, canceled := endReasonForContext(ctx, nil); canceled {
			r.finish(reason, nil, hist, base)
			return
		}
		final := calls == r.budget-1
		if final && sawTools { // 触顶收尾:补充消息注入收尾指令 + 不提供工具
			hist = append(hist, reminderMessage(prompts.Reminder(prompts.NoticeWrapUp)))
		}
		// hook:pre_model_request(normal/final);同步注入进入本次请求。
		kind := "normal"
		if final {
			kind = "final"
		}
		hist = r.requestHook(ctx, hist, kind)
		view := hist
		if cs := r.a.cmp; cs != nil {
			view = cs.co.ApplyL1At(hist, r.rawOffset)
			if cs.co.ShouldCompact(cs.estimate(view)) {
				before := cs.lastEstimate
				if res := cs.co.Compact(ctx, hist, compact.TriggerAuto, r.prefixLen); res.OK {
					hist = r.applyCompact(hist, &base, res)
					r.compactHook(ctx, string(res.Trigger), before, before-res.Dropped)
					hist = r.drainReminders(ctx, hist)
					view = cs.co.ApplyL1At(hist, r.rawOffset)
				}
			}
		}
		req := r.modelRequest(view, final)

		r.requests++
		done, streamErr, err := r.streamOnce(ctx, req)
		// 响应式兜底:API 报上下文超限 → 紧急压缩一次并重试本请求(单次请求最多重试一次)。
		if (err != nil || streamErr != nil) && r.a.cmp != nil {
			e := err
			if e == nil {
				e = streamErr
			}
			if compact.IsOverflowErr(e) && ctx.Err() == nil {
				r.send(Event{Kind: EventCompactPending})
				if res := r.a.cmp.co.Compact(ctx, hist, compact.TriggerOverflow, r.prefixLen); res.OK {
					hist = r.applyCompact(hist, &base, res)
					hist = r.requestHook(ctx, hist, "retry") // hook:pre_model_request(retry)
					req = r.modelRequest(r.a.cmp.co.ApplyL1At(hist, r.rawOffset), final)
					r.requests++
					done, streamErr, err = r.streamOnce(ctx, req)
				}
			}
		}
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
		if r.a.cmp != nil {
			r.a.cmp.observe(done.Usage, len(hist)) // 真实 InputTokens 作为后续估算基线
		}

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
			if isLengthTruncation(done.StopReason) && !final && truncRecoveries < maxTruncationRecoveries {
				truncRecoveries++
				hist = appendAssistantText(hist, m)
				notice := prompts.NoticeTruncatedText
				if len(uses) > 0 {
					notice = prompts.NoticeTruncatedTool
				}
				hist = append(hist, reminderMessage(prompts.Reminder(notice)))
				continue
			}
			r.finish(EndProtocolError, truncationError(done.StopReason), hist, base)
			return
		case done.Stop == llm.StopEndTurn && len(uses) > 0:
			r.finish(EndProtocolError, fmt.Errorf("模型同时给出结束信号与工具调用"), hist, base)
			return
		case final && len(uses) > 0:
			r.finish(EndCapped, nil, appendAssistantText(hist, m), base)
			return
		}

		r.responseHook(ctx, m, done.Usage) // hook:post_model_request;注入排到下一次请求边界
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
		r.dispatch = req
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
		if r.canParallel(uses[i].Name) {
			j := i
			for j < len(uses) {
				if !r.canParallel(uses[j].Name) {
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

// execOne 执行单个工具调用:先过权限引擎(拒绝回灌/询问挂起/放行执行),
// 发 ToolStart/ToolEnd 事件(带决策证据),返回 ToolResult 块。
func (r *runner) execOne(ctx context.Context, u llm.ToolUse) llm.Block {
	argsSummary, script := summarizeToolArgs(u.Name, u.Input)
	r.send(Event{
		Kind: EventToolStart, ToolID: u.ID, ToolName: u.Name,
		ArgsSummary: argsSummary, ToolArgs: string(u.Input),
	})
	start := time.Now()
	res, evRuleID, evReason, hooked := r.executeWithPerm(ctx, u)
	elapsed := time.Since(start).Milliseconds()
	if hooked { // hook:post_tool_use(含被 hook 拒绝的调用)
		r.postToolHook(ctx, u.Name, u.Input, false, "", evRuleID, res, elapsed)
	}
	calls := r.takeCalls(u.ID)
	logx.Dev().Info("tool", "name", u.Name, "id", u.ID, "ms", elapsed,
		"is_error", res.IsError, "perm", evRuleID, "nested", len(calls))
	r.send(Event{
		Kind: EventToolEnd, ToolID: u.ID, ToolName: u.Name,
		ResultSummary: summarizeResult(res.Content), ToolOutput: res.Content, ToolDiff: res.Diff,
		IsError: res.IsError, ElapsedMS: elapsed,
		PermRuleID: evRuleID, PermReason: evReason, ToolScript: script, ToolCalls: calls, Spill: res.Spill, ToolImages: res.Images,
	})
	b := resultBlock(u, res.Content, res.IsError)
	b.ToolResult.Diff = res.Diff
	b.ToolResult.PermRuleID = evRuleID
	b.ToolResult.PermReason = evReason
	b.ToolResult.Calls = calls
	b.ToolResult.Spill = res.Spill
	b.ToolResult.Images = res.Images
	return b
}

// summarizeToolArgs 工具行的参数摘要;codemode 用脚本首行代替整段 JSON,并返回脚本源码。
func summarizeToolArgs(name string, input json.RawMessage) (summary, script string) {
	if name != prompts.CodemodeName {
		return summarizeArgs(input), ""
	}
	var a struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(input, &a) != nil || a.Code == "" {
		return summarizeArgs(input), ""
	}
	first := strings.TrimSpace(a.Code)
	if i := strings.IndexByte(first, '\n'); i >= 0 {
		first = first[:i] + " …"
	}
	if r := []rune(first); len(r) > 160 {
		first = string(r[:160]) + "…"
	}
	return first, a.Code
}

// executeWithPerm 权限判定与执行:deny→错误回灌;ask→挂起等审批;
// allow→执行(含 plan 档受限 bash)。返回结果与决策证据。
func (r *runner) executeWithPerm(ctx context.Context, u llm.ToolUse) (tool.Result, string, string, bool) {
	if err := r.checkSkillTool(u.Name, ""); err != nil {
		return skillError(err), "skill.scope", err.Error(), false
	}
	// 复合工具(codemode)内部的嵌套调用经 ctx 拿到调用器:与直接调用走同一条判定与审批路径。
	ctx = tool.WithNestedCaller(ctx, nestedCaller{r: r, log: r.callLog(u.ID), parent: u.Name})
	var dec perm.Decision
	if r.a.perm != nil {
		dec = r.effectiveDecision(u)
		if dec.Kind == perm.KindDeny { // 硬拒绝:不触发 hook
			return tool.Result{Output: tool.Output{Content: dec.Reason}, IsError: true}, dec.RuleID, dec.Reason, false
		}
	}
	// hook:pre_tool_use 在 perm 硬拒绝之后、审批之前;拒绝即回灌,不弹审批卡。
	if out, _ := r.preToolHook(ctx, u.Name, u.Input, false, "", dec.RuleID); out.Deny {
		res, rule, reason := hookDenyResult(out)
		return res, rule, reason, true
	}
	if r.a.perm == nil { // 引擎缺失(测试装配):直接执行
		res := r.runApproved(ctx, u, false)
		return res, "", "", true
	}
	switch dec.Kind {
	case perm.KindAllow:
		res := r.runApproved(ctx, u, dec.PlanBash)
		return res, dec.RuleID, "", true
	default: // KindAsk
		res, rule, reason := r.executeAfterApproval(ctx, u, dec)
		return res, rule, reason, true
	}
}

func (r *runner) executeAfterApproval(ctx context.Context, u llm.ToolUse, dec perm.Decision) (tool.Result, string, string) {
	for {
		id, rep := r.askUser(ctx, u.Name, u.Input, dec)
		switch {
		case rep.canceled || ctx.Err() != nil:
			r.resolveApproval(id, u.Name, "cancel")
			return tool.Result{Output: tool.Output{Content: prompts.PermCanceledT}, IsError: true},
				"rejection.cancel", prompts.PermCanceledT
		case !rep.allow:
			r.resolveApproval(id, u.Name, "reject")
			reason := prompts.PermRejected(rep.feedback)
			return tool.Result{Output: tool.Output{Content: reason}, IsError: true}, "rejection.user", reason
		case !rep.always:
			r.resolveApproval(id, u.Name, "once")
			return r.runApproved(ctx, u, dec.PlanBash), "approval.once", dec.Reason
		}

		err := r.a.perm.WriteAlways(*dec.Always)
		updated := r.a.perm.Evaluate(r.mode, u.Name, u.Input)
		if err == nil && updated.Kind == perm.KindAllow {
			r.resolveApproval(id, u.Name, "always")
			return r.runApproved(ctx, u, updated.PlanBash), "approval.always", dec.Reason
		}
		if err != nil {
			logx.Dev().Info("始终允许写入失败", "err", err.Error())
		}
		r.resolveApproval(id, u.Name, "save_failed")
		if updated.Kind == perm.KindDeny {
			return tool.Result{Output: tool.Output{Content: updated.Reason}, IsError: true}, updated.RuleID, updated.Reason
		}
		dec.Options, dec.Always = perm.OptionsOnceOnly, nil
		dec.Reason = "未能保存并启用本地授权规则。请选择本次允许或拒绝。"
	}
}

// runApproved 执行已批准的调用(plan 档受限 bash 走专用入口)。
func (r *runner) runApproved(ctx context.Context, u llm.ToolUse, planBash bool) tool.Result {
	if err := r.checkSkillTool(u.Name, ""); err != nil {
		return skillError(err)
	}
	if u.Name == delegateToolName {
		return r.runDelegateTool(ctx, u.Input)
	}
	if res, handled := r.runSkillTool(ctx, u); handled {
		return res
	}
	if planBash {
		return r.a.tools.ExecutePlanBash(ctx, u.Input)
	}
	if t, ok := r.a.tools.Get(u.Name); ok {
		return r.a.tools.ExecuteTool(ctx, t, u.Input)
	}
	return r.unknownDirectTool(u.Name)
}

// askUser 挂起等待审批应答:发 ApprovalAsk,select 应答/取消;
// 取消按「用户取消」拒绝。级联拒绝由 Agent.ReplyApproval 统一处理。
func (r *runner) askUser(ctx context.Context, name string, input json.RawMessage, dec perm.Decision) (string, approvalReply) {
	summary, _ := perm.SubjectOf(name, input)
	if summary == "" {
		summary = summarizeArgs(input)
	}
	return r.askWithSummary(ctx, name, summary, dec)
}

func (r *runner) askWithSummary(ctx context.Context, name, summary string, dec perm.Decision) (string, approvalReply) {
	if r.a.child != nil {
		return "", r.a.child.approve(ctx, name, summary, dec)
	}
	id := fmt.Sprintf("ap%04d", r.a.approvalSeq.Add(1))
	options := dec.Options
	if dec.Always == nil {
		options = perm.OptionsOnceOnly
	}
	ch := r.a.registerApproval(id, options)
	defer r.a.unregisterApproval(id)

	r.send(Event{
		Kind: EventApprovalAsk, ApprovalID: id, ToolName: name,
		ApprovalSummary: summary, ApprovalOptions: options,
		PermRuleID: dec.RuleID, PermReason: dec.Reason,
	})
	select {
	case rep := <-ch:
		return id, rep
	case <-ctx.Done():
		return id, approvalReply{canceled: true}
	}
}

func (r *runner) resolveApproval(id, toolName, choice string) {
	if id == "" {
		return
	}
	r.send(Event{Kind: EventApprovalDone, ApprovalID: id, ToolName: toolName, ApprovalChoice: choice})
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
	if r.a.hooks != nil && r.a.hooks.RulesFor(hook.Stop) > 0 {
		// hook:stop 在 TurnDone 之前同步跑;注入排到下一轮轮首。
		sctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
		r.stopHook(sctx, end, err)
		cancel()
	}
	var msg *llm.Message
	if n := len(hist); n > 0 && hist[n-1].Role == llm.RoleAssistant {
		msg = &hist[n-1]
	}
	ev := Event{
		Kind: EventTurnDone, Message: msg, Turn: append(r.archivedTurn, hist[max(base, 0):]...), History: hist,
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

func isLengthTruncation(reason string) bool {
	switch reason {
	case "length", "max_tokens", "max_output_tokens":
		return true
	}
	return false
}

func truncationError(reason string) error {
	switch reason {
	case "length", "max_tokens", "max_output_tokens":
		return fmt.Errorf("模型响应被截断（达到最大输出长度 %s，可调大 max_output_tokens 或拆分任务）", reason)
	case "content_filter":
		return fmt.Errorf("模型响应被截断（触发内容过滤）")
	case "eof":
		return fmt.Errorf("模型响应被截断（流提前断开，未收到结束信号）")
	default:
		if reason != "" {
			return fmt.Errorf("模型响应被截断（%s）", reason)
		}
		return fmt.Errorf("模型响应被截断")
	}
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
