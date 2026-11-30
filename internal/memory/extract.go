// extract.go 自动记忆提取器:每 N 个合资格用户轮次后台调用一次模型(无工具),
// 让模型对照现有笔记摘要与近期对话给出结构化变更;程序校验、版本比对后原子落盘。
// 前台答复不等待;正常退出时补一次,最多等 3 秒。
package memory

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"eicode/internal/llm"
	"eicode/internal/logx"
	"eicode/internal/prompts"
)

// Extractor 后台提取器。
type Extractor struct {
	store   *Store
	prov    llm.Provider
	model   string
	enabled func() bool

	mu           sync.Mutex
	trusted      bool
	pending      []Turn
	pendingReset resetStamp
	processed    map[string]struct{}
	generation   uint64
	nextAttempt  int
	activeCancel context.CancelFunc
	draining     bool
	drainUntil   time.Time
	start        sync.Once
	ctx          context.Context
	cancel       context.CancelFunc
	wake         chan struct{}
	stopped      chan struct{}

	onDone func(applied int, err error) // test observer
}

// Turn 一个待提取的对话轮(只有正文,不含工具/图片/思考/内部提示)。
type Turn struct {
	ID            string // 会话内唯一(会话 id + 轮序),用于去重
	UserText      string
	AssistantText string
}

// Trigger 每 N 个合资格轮次触发一次。
const Trigger = 5

// ExitWait 正常退出时等待在途提取的上限。
const ExitWait = 3 * time.Second

// MaxInputBytes 一次提取请求里对话正文的上限。
const MaxInputBytes = 24 * 1024

// MaxNotesInPrompt 提取请求里现有笔记摘要清单的条数上限。
const MaxNotesInPrompt = 200

// NewExtractor constructs a worker. enabled can supply an additional gate.
func NewExtractor(s *Store, prov llm.Provider, model string, enabled func() bool) *Extractor {
	ctx, cancel := context.WithCancel(context.Background())
	e := &Extractor{
		store: s, prov: prov, model: model, enabled: enabled,
		ctx: ctx, cancel: cancel, nextAttempt: Trigger,
		processed: make(map[string]struct{}), wake: make(chan struct{}, 1), stopped: make(chan struct{}),
	}
	return e
}

// SetTrusted 设置项目级是否可写(未信任时不读、不写仓库里的项目记忆)。
func (e *Extractor) SetTrusted(on bool) {
	e.mu.Lock()
	e.trusted = on
	e.mu.Unlock()
}

// Start 启动后台提取。
func (e *Extractor) Start() { e.start.Do(func() { go e.loop() }) }

// Stop 取消在途提取，可以重复调用。
func (e *Extractor) Stop() { e.cancel() }

// Drain 正常退出时尝试补提取，最多等待 ExitWait。
func (e *Extractor) Drain() { e.drain(ExitWait) }

func (e *Extractor) drain(wait time.Duration) {
	defer e.Stop()
	deadline := time.Now().Add(wait)
	e.mu.Lock()
	if !e.draining || deadline.Before(e.drainUntil) {
		e.draining, e.drainUntil = true, deadline
	}
	e.mu.Unlock()
	e.Start()
	e.kick()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-e.stopped:
	case <-e.ctx.Done():
	case <-timer.C:
	}
}

func (e *Extractor) kick() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// ObserveTurn 登记一个已完成的轮次;累计到 Trigger 的倍数时唤醒提取。
func (e *Extractor) ObserveTurn(t Turn) {
	if strings.TrimSpace(t.UserText) == "" && strings.TrimSpace(t.AssistantText) == "" {
		return
	}
	e.mu.Lock()
	if e.draining || e.ctx.Err() != nil {
		e.mu.Unlock()
		return
	}
	stamp, enabled, err := e.store.currentReset(e.trusted && e.store.Dir(ScopeProject) != "")
	if err != nil {
		e.mu.Unlock()
		return
	}
	if !enabled || (e.enabled != nil && !e.enabled()) {
		e.resetPending()
		e.mu.Unlock()
		return
	}
	if len(e.pending) > 0 && stamp != e.pendingReset {
		e.resetPending()
	}
	if _, done := e.processed[t.ID]; done {
		e.mu.Unlock()
		return
	}
	for _, p := range e.pending { // 尚未提取的同 ID 轮次:不重复登记
		if p.ID == t.ID {
			e.mu.Unlock()
			return
		}
	}
	e.pendingReset = stamp
	e.pending = append(e.pending, t)
	reach := len(e.pending) >= e.nextAttempt
	e.mu.Unlock()
	if reach {
		e.kick()
	}
}

// Reset 丢弃待处理轮次并取消本次提取。
func (e *Extractor) Reset() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.resetPending()
}

func (e *Extractor) resetPending() {
	e.pending = nil
	e.nextAttempt = Trigger
	e.generation++
	if e.activeCancel != nil {
		e.activeCancel()
	}
}

func (e *Extractor) loop() {
	defer close(e.stopped)
	for {
		select {
		case <-e.ctx.Done():
			return
		case <-e.wake:
			if !e.runOnce() {
				return
			}
		}
	}
}

func (e *Extractor) runOnce() bool {
	e.mu.Lock()
	if e.ctx.Err() != nil || (e.draining && !time.Now().Before(e.drainUntil)) {
		e.mu.Unlock()
		return false
	}
	if e.enabled != nil && !e.enabled() {
		e.resetPending()
	}
	drainBatch := e.draining
	if len(e.pending) == 0 || (!drainBatch && len(e.pending) < e.nextAttempt) {
		e.mu.Unlock()
		return !drainBatch
	}
	turns := append([]Turn(nil), e.pending...)
	generation, trusted, stamp := e.generation, e.trusted, e.pendingReset
	ctx, cancel := context.WithTimeout(e.ctx, 2*time.Minute)
	e.activeCancel = cancel
	e.mu.Unlock()

	applied, err := e.extract(ctx, turns, trusted, stamp)
	cancel()

	e.mu.Lock()
	e.activeCancel = nil
	if generation == e.generation {
		if err == nil || errors.Is(err, errReset) || errors.Is(err, ErrDisabled) {
			for _, t := range turns {
				e.processed[t.ID] = struct{}{}
			}
			e.pending = e.pending[len(turns):]
			e.nextAttempt = Trigger
		} else {
			e.nextAttempt = len(turns) + Trigger
		}
	}
	keepGoing := !e.draining || (!drainBatch && err == nil && len(e.pending) > 0)
	needsWake := keepGoing && (e.draining || len(e.pending) >= e.nextAttempt)
	e.mu.Unlock()

	if e.onDone != nil {
		e.onDone(applied, err)
	}
	if needsWake {
		e.kick()
	}
	return keepGoing
}

// extract 一次独立请求 → 校验 → 版本比对 → 落盘。
func (e *Extractor) extract(ctx context.Context, turns []Turn, trusted bool, stamp resetStamp) (int, error) {
	if e.prov == nil || len(turns) == 0 {
		return 0, nil
	}
	scopes := []Scope{ScopeUser}
	if trusted && e.store.Dir(ScopeProject) != "" {
		scopes = append(scopes, ScopeProject)
	}
	snapshot, err := e.store.snapshot(ctx, scopes, true)
	if err != nil {
		return 0, err
	}
	if snapshot.reset != stamp {
		return 0, errReset
	}
	req := llm.Request{
		Model:   e.model,
		System:  prompts.MemoryExtractSystem,
		History: []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: prompts.MemoryExtractUser(renderNotes(snapshot.notes, scopes), renderTurns(turns), trusted)}}}},
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	stream, err := e.prov.Stream(ctx, req)
	if err != nil {
		return 0, err
	}
	var done *llm.Message
readStream:
	for {
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case ev, ok := <-stream:
			if !ok {
				break readStream
			}
			switch ev.Kind {
			case llm.EventError:
				return 0, ev.Err
			case llm.EventDone:
				if ev.Partial || ev.Stop == llm.StopTruncated || ev.Stop == llm.StopToolUse {
					return 0, fmt.Errorf("记忆提取响应未完整结束")
				}
				done = ev.Message
			}
		}
	}
	if done == nil {
		return 0, fmt.Errorf("记忆提取响应缺少终止消息")
	}
	changes, err := ParseChanges(done.Text())
	if err != nil {
		logx.Dev().Info("记忆提取结果不可解析", "err", err.Error())
		return 0, err
	}
	if len(changes) == 0 {
		return 0, nil
	}
	e.mu.Lock()
	expired := e.draining && !time.Now().Before(e.drainUntil)
	stillTrusted := e.trusted
	e.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if expired || (e.enabled != nil && !e.enabled()) {
		return 0, context.Canceled
	}
	if trusted && !stillTrusted {
		return 0, errReset
	}

	var allowed []Change
	for _, c := range changes {
		if sc, ok := ScopeFor(c.Type); ok && sc == ScopeProject && (!trusted || !stillTrusted) {
			continue
		}
		allowed = append(allowed, c)
	}
	applied, skipped, err := e.store.apply(ctx, snapshot.versions, allowed, &stamp)
	for _, s := range skipped {
		logx.Dev().Info("记忆变更跳过", "why", s)
	}
	if err != nil {
		logx.Dev().Info("记忆提取提交失败", "err", err.Error())
	}
	return applied, err
}

// renderNotes 现有笔记摘要清单(名称、类型、一句话描述),受条数上限。
func renderNotes(byScope map[Scope][]Note, scopes []Scope) string {
	var sb strings.Builder
	for _, sc := range scopes {
		notes := byScope[sc]
		if len(notes) == 0 {
			continue
		}
		fmt.Fprintf(&sb, "[%s]\n", sc)
		for i, n := range notes {
			if i >= MaxNotesInPrompt {
				fmt.Fprintf(&sb, "(%d more notes omitted from this list)\n", len(notes)-i)
				break
			}
			fmt.Fprintf(&sb, "- %s (%s): %s\n", n.Name, n.Type, strings.ReplaceAll(n.Description, "\n", " "))
		}
	}
	if sb.Len() == 0 {
		return "(no notes yet)\n"
	}
	return sb.String()
}

// renderTurns 近期对话正文,受字节上限(超限保留最近的)。
func renderTurns(turns []Turn) string {
	var blocks []string
	for _, t := range turns {
		b := "User: " + strings.TrimSpace(t.UserText) + "\nAssistant: " + strings.TrimSpace(t.AssistantText)
		blocks = append(blocks, b)
	}
	total := 0
	start := 0
	for i := len(blocks) - 1; i >= 0; i-- {
		total += len(blocks[i]) + 1
		if total > MaxInputBytes {
			start = i + 1
			break
		}
	}
	return strings.Join(blocks[start:], "\n\n")
}
