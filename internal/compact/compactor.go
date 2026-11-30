// compactor.go 两层压缩流水线编排:L1(单消息工具结果预算)→ L2(LLM 结构化摘要)。
// 每次请求前由 agent 调用;本包不持久化(归 store),不渲染(归 tui)。
package compact

import (
	"context"
	"fmt"

	"eicode/internal/llm"
	"eicode/internal/logx"
	"eicode/internal/prompts"
)

// Trigger 压缩触发方式。
type Trigger string

const (
	TriggerAuto     Trigger = "auto"     // 估算达到阈值
	TriggerManual   Trigger = "manual"   // 用户 /compact
	TriggerOverflow Trigger = "overflow" // API 报上下文超限后的紧急压缩
)

// Options 编排器配置。
const autoLogKey = "compact"

// Config 编排器配置。
type Config struct {
	Model         string // 用于查内置窗口表
	ContextWindow int    // config.yaml 覆写(0 = 查表/默认)
	MaxOutput     int    // config.yaml 覄写(0 = 查表/默认)
	SpillDir      string // L1 落盘目录(空 = 不落盘,只截断)
}

// Compactor 两层压缩编排器(Agent 持有一个,会话级状态)。
type Compactor struct {
	provider llm.Provider
	cfg      Config
	breaker  Breaker
	spill    SpillWriter
	state    *ReplacementState // L1 冻结决策表(会话级)
	summ     *Summarizer
	budget   int // L1 单消息合计预算(默认 MaxToolResultTotalBytes;测试可调)
}

// New 创建编排器。
func New(provider llm.Provider, cfg Config) *Compactor {
	c := &Compactor{provider: provider, cfg: cfg, summ: &Summarizer{Provider: provider},
		state: NewReplacementState(), budget: MaxToolResultTotalBytes}
	if cfg.SpillDir != "" {
		c.spill = NewFileSpillWriter(cfg.SpillDir)
	}
	return c
}

// SetToolResultBudget 覆写 L1 单消息合计预算(<=0 恢复默认)。
func (c *Compactor) SetToolResultBudget(n int) {
	if n <= 0 {
		n = MaxToolResultTotalBytes
	}
	c.budget = n
}

// Limits 当前有效窗口。
func (c *Compactor) Limits() Limits {
	return LimitsFor(c.cfg.Model, c.cfg.ContextWindow, c.cfg.MaxOutput)
}

// Breaker 熔断器(供 agent 在 /new 时重置、TUI 查询状态)。
func (c *Compactor) Breaker() *Breaker { return &c.breaker }

// ────────────────────────────── L1 ──────────────────────────────

// ApplyL1 请求前的轻量预防:基于冻结决策生成请求视图(原始历史不修改,持久化仍是原文)。
// 无变化时返回入参本身。
func (c *Compactor) ApplyL1(hist []llm.Message) []llm.Message {
	return c.ApplyL1At(hist, 0)
}

// ApplyL1At 支持 L2 后的历史:工具结果在原始会话中的下标为其当前下标加 rawOffset。
// L2 生成的前缀不含工具结果;rawOffset 可为负数。
func (c *Compactor) ApplyL1At(hist []llm.Message, rawOffset int) []llm.Message {
	return applyL1At(hist, rawOffset, c.budget, c.state, c.spill)
}

// PendingL1Decisions 返回尚未确认持久化的决策快照,不删除或转移状态。
func (c *Compactor) PendingL1Decisions() []L1Decision { return c.state.snapshot() }

// MarkL1DecisionsPersisted 在成功保存快照后确认该批决策。写入失败时不调用,可重试。
func (c *Compactor) MarkL1DecisionsPersisted(decisions []L1Decision) {
	c.state.markPersisted(decisions)
}

// RestoreL1Decisions 在发出恢复会话的首个请求前导入已保存的决策。
func (c *Compactor) RestoreL1Decisions(decisions []L1Decision) { c.state.restore(decisions) }

// ResetL1Decisions 切换会话时仅清空 L1 决策及待持久化快照,不影响 L2。
func (c *Compactor) ResetL1Decisions() { c.state.Reset() }

// ────────────────────────────── L2 ──────────────────────────────

// Estimate 当前上下文占用估算:上次真实 InputTokens + 此后新增消息的本地估算。
func (c *Compactor) Estimate(lastInputTokens uint64, histSince []llm.Message) int {
	return int(lastInputTokens) + EstimateHistory(histSince)
}

// ShouldCompact 是否应触发自动压缩。
func (c *Compactor) ShouldCompact(estimate int) bool {
	return !c.breaker.Tripped() && estimate >= c.Limits().Threshold()
}

// Result 一次压缩的结局。
type Result struct {
	OK       bool
	Trigger  Trigger
	Summary  string        // 正式摘要正文
	Usage    llm.Usage     // 摘要请求用量
	Old      []llm.Message // 被压缩的旧段(供提取重注入文件与持久化标记)
	Kept     []llm.Message // 保留的近期原文
	Messages []llm.Message // 压缩后替换旧段的消息序列(摘要 + 边界 + 重注入)
	KeptFrom int
	Dropped  int // 估算释放的 token 数(展示/日志)
	Err      error
}

// Compact 执行一次 L2 压缩:切分 → 摘要 → 边界提示 → 重注入 → 保留近期原文。
// manual=true 时不受熔断限制且成功后重置熔断;失败按熔断计数(手动失败也计数,但不影响再次手动)。
func (c *Compactor) Compact(ctx context.Context, hist []llm.Message, trigger Trigger, syntheticPrefix ...int) Result {
	return c.compact(ctx, hist, trigger, "", syntheticPrefix...)
}

// CompactWithFocus 同 Compact,但把 focus(手动 /compact <压缩说明>)附进摘要请求。
// focus 只影响这一次摘要:每次降级重试都携带,不进入历史、检查点或持久化记录;
// 自动与响应式压缩走 Compact,始终使用默认摘要指令。
func (c *Compactor) CompactWithFocus(ctx context.Context, hist []llm.Message, trigger Trigger, focus string, syntheticPrefix ...int) Result {
	return c.compact(ctx, hist, trigger, focus, syntheticPrefix...)
}

func (c *Compactor) compact(ctx context.Context, hist []llm.Message, trigger Trigger, focus string, syntheticPrefix ...int) Result {
	sp := SplitHistory(hist, syntheticPrefix...)
	if len(sp.Old) == 0 {
		return Result{Trigger: trigger, Err: fmt.Errorf("没有可压缩的旧历史")}
	}
	if trigger != TriggerManual && c.breaker.Tripped() {
		return Result{Trigger: trigger, Err: fmt.Errorf("自动压缩已熔断")}
	}
	before := EstimateHistory(sp.Old)
	res, err := c.summ.Generate(ctx, sp.Old, focus)
	if err != nil {
		if trigger != TriggerManual && ctx.Err() == nil {
			c.breaker.RecordFailure()
		}
		logx.Usage().Info("compact failed", "trigger", string(trigger), "err", err.Error())
		return Result{Trigger: trigger, Err: err}
	}
	msgs := c.buildReplacement(sp, res.Text)
	after := EstimateHistory(msgs)
	c.breaker.RecordSuccess()
	logx.Usage().Info("compact", "trigger", string(trigger), "old_msgs", len(sp.Old),
		"kept_msgs", len(sp.Recent), "before_tokens", before, "after_tokens", after)
	return Result{
		OK: true, Trigger: trigger, Summary: res.Text, Usage: res.Usage,
		Old: sp.Old, Kept: sp.Recent, Messages: msgs, KeptFrom: sp.KeepFrom, Dropped: before - after,
	}
}

// buildReplacement 构造替换旧段的消息序列:摘要 → 边界提示 → 重注入片段。
func (c *Compactor) buildReplacement(sp Split, summary string) []llm.Message {
	msgs := []llm.Message{summaryMessage(summary), boundaryMessage()}
	snippets := RecentReadSnippets(sp.Old)
	if m, ok := SnippetMessage(snippets); ok {
		msgs = append(msgs, m)
	}
	return msgs
}

// summaryMessage 摘要消息(user 角色、Origin=reminder,持久入历史)。
func summaryMessage(summary string) llm.Message {
	return llm.Message{
		Role:   llm.RoleUser,
		Origin: llm.OriginReminder,
		Blocks: []llm.Block{{Kind: llm.BlockText, Text: prompts.CompactBoundarySummary(summary)}},
	}
}

// boundaryMessage 压缩边界提示:如需文件细节请重新读取,勿凭摘要脑补。
func boundaryMessage() llm.Message {
	return llm.Message{
		Role:   llm.RoleUser,
		Origin: llm.OriginReminder,
		Blocks: []llm.Block{{Kind: llm.BlockText, Text: prompts.Reminder(prompts.NoticeCompactBoundary)}},
	}
}

// NewSession 新会话:重置熔断与 L1 决策表。
func (c *Compactor) NewSession() {
	c.breaker.Reset()
	c.state.Reset()
}
