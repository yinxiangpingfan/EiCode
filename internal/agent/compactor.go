// compactor.go agent 侧的上下文压缩接入:每次请求前 L1 → L2,API 超限的响应式紧急压缩,
// 手动压缩入口,以及对 TUI 的压缩事件。算法与策略本体在 internal/compact。
package agent

import (
	"context"
	"fmt"
	"sync"

	"eicode/internal/compact"
	"eicode/internal/llm"
)

// CompactConfig agent 压缩接入的配置(由 cmd 装配)。
type CompactConfig struct {
	Model         string
	ContextWindow int
	MaxOutput     int
	SpillDir      string
}

// compactState 会话级压缩状态:上次真实 InputTokens 基线、估算用的新增消息、熔断器。
type compactState struct {
	mu           sync.Mutex
	co           *compact.Compactor
	baseTokens   uint64 // 最近一次 LLM 响应的真实 InputTokens
	baseHistLen  int    // baseTokens 对应的历史长度(之后的消息按本地估算叠加)
	lastEstimate int
}

// EnableCompaction 注入压缩器(未注入时 agent 行为与从前完全一致)。
func (a *Agent) EnableCompaction(cfg CompactConfig) {
	a.cmp = &compactState{co: compact.New(a.provider, compact.Config{
		Model: cfg.Model, ContextWindow: cfg.ContextWindow, MaxOutput: cfg.MaxOutput,
		SpillDir: cfg.SpillDir,
	})}
}

// Compactor 暴露压缩器(TUI 查询熔断状态等);未启用返回 nil。
func (a *Agent) Compactor() *compact.Compactor {
	if a.cmp == nil {
		return nil
	}
	return a.cmp.co
}

// reset 新会话:估算基线清零。
func (cs *compactState) reset() {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.baseTokens, cs.baseHistLen, cs.lastEstimate = 0, 0, 0
}

// estimate 当前上下文占用估算:上次真实 InputTokens + 此后新增消息的本地估算。
func (cs *compactState) estimate(hist []llm.Message) int {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	extra := 0
	if len(hist) >= cs.baseHistLen {
		extra = compact.EstimateHistory(hist[cs.baseHistLen:])
	} else {
		extra = compact.EstimateHistory(hist)
		cs.baseTokens = 0
	}
	cs.lastEstimate = int(cs.baseTokens) + extra
	return cs.lastEstimate
}

// observe 记录一次 LLM 响应的真实 InputTokens 作为后续估算基线。
func (cs *compactState) observe(usage llm.Usage, histLen int) {
	if usage.InputTokens == 0 {
		return
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.baseTokens, cs.baseHistLen = usage.InputTokens, histLen
}

// ────────────────────────────── 请求前流水线 ──────────────────────────────

// applyCompact updates only the model context. The runner separately retains the raw turn.
func (cs *compactState) replace(hist []llm.Message, res compact.Result) []llm.Message {
	head := 0
	if len(hist) > 0 && hist[0].Origin == llm.OriginEnv {
		head = 1
	}
	out := make([]llm.Message, 0, head+len(res.Messages)+len(res.Kept))
	out = append(out, hist[:head]...)
	out = append(out, res.Messages...)
	out = append(out, res.Kept...)
	cs.reset()
	return out
}

func (r *runner) applyCompact(hist []llm.Message, base *int, res compact.Result) []llm.Message {
	cut := res.KeptFrom
	if *base < cut {
		r.archivedTurn = append(r.archivedTurn, hist[max(0, *base):cut]...)
	}
	out := r.a.cmp.replace(hist, res)
	r.prefixLen = len(out) - len(res.Kept)
	*base = r.prefixLen + max(0, *base-cut)
	res.KeptFrom = cut + r.rawOffset
	r.rawOffset += len(hist) - len(out)
	r.send(Event{Kind: EventCompact, Compact: &res})
	return out
}

// CompactNow 手动压缩(/compact):不受熔断限制;成功返回新历史,true。
// focus 为可选的压缩说明(/compact 后的自由文本,已去两端空白;空 = 默认摘要)。
func (cs *compactState) CompactNow(ctx context.Context, hist []llm.Message, focus string, syntheticPrefix ...int) ([]llm.Message, compact.Result, bool) {
	res := cs.co.CompactWithFocus(ctx, hist, compact.TriggerManual, focus, syntheticPrefix...)
	if !res.OK {
		return hist, res, false
	}
	return cs.replace(hist, res), res, true
}

// Compact 手动压缩入口(TUI /compact [压缩说明]):跑一次压缩并通过事件流交付结果。
// focus 只附进这一次摘要请求,不创建用户轮,也不写入历史。
func (a *Agent) Compact(ctx context.Context, history []llm.Message, focus string, syntheticPrefix ...int) <-chan Event {
	ch := make(chan Event, 8)
	go func() {
		defer close(ch)
		if a.cmp == nil {
			ch <- Event{Kind: EventCompactDone, Err: fmt.Errorf("压缩未启用")}
			return
		}
		_, res, ok := a.cmp.CompactNow(ctx, history, focus, syntheticPrefix...)
		ev := Event{Kind: EventCompactDone, Err: res.Err}
		if ok {
			ev.Compact = &res
			if a.hooks != nil {
				(&runner{a: a}).compactHook(ctx, string(res.Trigger), 0, 0) // 手动压缩没有轮次上下文:会话 id 为空
			}
		} else if res.Err == nil {
			ev.Err = fmt.Errorf("没有可压缩的旧历史")
		}
		ch <- ev
	}()
	return ch
}
