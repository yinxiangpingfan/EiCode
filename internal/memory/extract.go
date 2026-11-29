// extract.go 自动记忆提取器:每 N 个合资格用户轮次后台调用一次模型(无工具),
// 让模型对照现有笔记摘要与近期对话给出结构化变更;程序校验、版本比对后原子落盘。
// 前台答复不等待;正常退出时补一次,最多等 3 秒。
package memory

import (
	"context"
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

	mu        sync.Mutex
	trusted   bool                // 项目级是否可写(由 cmd 按 /trust 注入)
	pending   []Turn              // 已完成、尚未提取的轮次
	processed map[string]struct{} // 已处理的 turn 标识(去重)
	inFlight  bool
	wake      chan struct{}
	stop      chan struct{}
	stopped   chan struct{}

	// 测试钩子
	now    func() time.Time
	onDone func(applied int, err error)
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

// NewExtractor 构造;enabled 为 nil 时直接读 store 开关。
func NewExtractor(s *Store, prov llm.Provider, model string, enabled func() bool) *Extractor {
	e := &Extractor{
		store: s, prov: prov, model: model, enabled: enabled,
		processed: map[string]struct{}{}, wake: make(chan struct{}, 1), stop: make(chan struct{}), stopped: make(chan struct{}),
		now: time.Now,
	}
	if e.enabled == nil {
		e.enabled = s.Enabled
	}
	return e
}

// SetTrusted 设置项目级是否可写(未信任时不读、不写仓库里的项目记忆)。
func (e *Extractor) SetTrusted(on bool) {
	e.mu.Lock()
	e.trusted = on
	e.mu.Unlock()
}

// Start 启动后台 goroutine。
func (e *Extractor) Start() { go e.loop() }

// Stop 取消在途提取并退出(强制退出路径)。
func (e *Extractor) Stop() { close(e.stop) }

// Drain 正常退出:补一次未处理轮次,最多等 ExitWait;超时不提交。
func (e *Extractor) Drain() {
	e.mu.Lock()
	need := len(e.pending) > 0
	e.mu.Unlock()
	if need {
		e.kick()
	}
	select {
	case <-e.stopped:
	case <-time.After(ExitWait):
		e.Stop()
		<-e.stopped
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
	e.pending = append(e.pending, t)
	reach := len(e.pending) >= Trigger
	e.mu.Unlock()
	if reach {
		e.kick()
	}
}

// Reset 丢弃全部未处理轮次(清空或关闭后,旧会话不再补采)。
func (e *Extractor) Reset() {
	e.mu.Lock()
	e.pending = nil
	e.mu.Unlock()
}

func (e *Extractor) loop() {
	defer close(e.stopped)
	for {
		select {
		case <-e.stop:
			return
		case <-e.wake:
			if !e.enabled() {
				e.mu.Lock()
				e.pending = nil // 关闭期间的轮次不补采
				e.mu.Unlock()
				continue
			}
			e.runOnce()
		}
	}
}

// runOnce 处理当前全部未处理轮次。
func (e *Extractor) runOnce() {
	e.mu.Lock()
	if e.inFlight {
		e.mu.Unlock()
		return
	}
	turns := append([]Turn(nil), e.pending...)
	e.inFlight = true
	trusted := e.trusted
	e.mu.Unlock()

	applied, err := e.extract(turns, trusted)

	e.mu.Lock()
	e.inFlight = false
	if err == nil {
		for _, t := range turns {
			e.processed[t.ID] = struct{}{}
		}
		if len(e.pending) >= len(turns) {
			e.pending = e.pending[len(turns):]
		}
	}
	e.mu.Unlock()
	if e.onDone != nil {
		e.onDone(applied, err)
	}
}

// extract 一次独立请求 → 校验 → 版本比对 → 落盘。
func (e *Extractor) extract(turns []Turn, trusted bool) (int, error) {
	if e.prov == nil || len(turns) == 0 {
		return 0, nil
	}
	scopes := []Scope{ScopeUser}
	if trusted && e.store.Dir(ScopeProject) != "" {
		scopes = append(scopes, ScopeProject)
	}
	expected := map[Scope]uint64{}
	for _, sc := range scopes {
		expected[sc] = e.store.Version(sc)
	}
	req := llm.Request{
		Model:   e.model,
		System:  prompts.MemoryExtractSystem,
		History: []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: prompts.MemoryExtractUser(renderNotes(e.store, scopes), renderTurns(turns), trusted)}}}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	stream, err := e.prov.Stream(ctx, req)
	if err != nil {
		return 0, err
	}
	agg := llm.NewAggregator()
	var streamErr error
	for ev := range stream {
		switch ev.Kind {
		case llm.EventTextDelta:
			agg.AddText(ev.Text)
		case llm.EventError:
			streamErr = ev.Err
		}
	}
	if streamErr != nil {
		return 0, streamErr
	}
	changes, err := ParseChanges(agg.Message().Text())
	if err != nil {
		logx.Dev().Info("记忆提取结果不可解析", "err", err.Error())
		return 0, err
	}
	if len(changes) == 0 {
		return 0, nil
	}
	// 项目不可写时,拒绝项目级变更(不迁移到用户级)。
	var allowed []Change
	for _, c := range changes {
		if sc, ok := ScopeFor(c.Type); ok && sc == ScopeProject && !trusted {
			continue
		}
		allowed = append(allowed, c)
	}
	applied, skipped, err := e.store.Apply(expected, allowed)
	for _, s := range skipped {
		logx.Dev().Info("记忆变更跳过", "why", s)
	}
	if err != nil {
		logx.Dev().Info("记忆提取提交失败", "err", err.Error())
	}
	return applied, err
}

// renderNotes 现有笔记摘要清单(名称、类型、一句话描述),受条数上限。
func renderNotes(s *Store, scopes []Scope) string {
	var sb strings.Builder
	for _, sc := range scopes {
		notes, _ := s.Notes(sc)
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
