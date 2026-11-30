package memory

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"eicode/internal/llm"
	"eicode/internal/prompts"
)

// fakeProv 记录请求并返回预设文本。
type fakeProv struct {
	mu         sync.Mutex
	reqs       []llm.Request
	reply      string
	err        error
	streamHook func() // Stream 被调用时先执行(模拟并发改动)
}

func (f *fakeProv) Name() string { return "fake" }
func (f *fakeProv) Stream(ctx context.Context, req llm.Request) (<-chan llm.Event, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	reply, err, hook := f.reply, f.err, f.streamHook
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	ch := make(chan llm.Event, 2)
	if err != nil {
		ch <- llm.Event{Kind: llm.EventError, Err: err}
		close(ch)
		return ch, nil
	}
	m := llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: reply}}}
	ch <- llm.Event{Kind: llm.EventDone, Message: &m}
	close(ch)
	return ch, nil
}

func (f *fakeProv) last() llm.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.reqs) == 0 {
		return llm.Request{}
	}
	return f.reqs[len(f.reqs)-1]
}

func (f *fakeProv) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs)
}

func turn(i int, user, assistant string) Turn {
	return Turn{ID: "s1-" + itoa(i), UserText: user, AssistantText: assistant}
}

func waitDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("提取超时")
	}
}

// 每 5 个合资格轮次触发一次;请求无工具、只含正文;结果按 type 路由落盘。
func TestExtractorTriggersEveryFiveTurns(t *testing.T) {
	s := New(t.TempDir(), t.TempDir())
	p := &fakeProv{reply: `[{"op":"add","type":"feedback","name":"prefers-any","description":"用 any","body":"用户要求用 any 替代 interface{}。"}]`}
	e := NewExtractor(s, p, "m", nil)
	e.SetTrusted(true)
	done := make(chan struct{})
	e.onDone = func(applied int, err error) {
		if applied != 1 || err != nil {
			t.Errorf("applied=%d err=%v", applied, err)
		}
		close(done)
	}
	e.Start()
	defer e.Stop()
	for i := 0; i < 4; i++ {
		e.ObserveTurn(turn(i, "帮我加个函数", "好的完成了"))
	}
	time.Sleep(50 * time.Millisecond)
	if p.count() != 0 {
		t.Fatalf("未满 5 轮不应触发, got %d", p.count())
	}
	e.ObserveTurn(turn(4, "不要用 tab,用 4 个空格", "收到"))
	waitDone(t, done)
	req := p.last()
	if len(req.Tools) != 0 {
		t.Fatal("提取请求不得带工具")
	}
	if req.System != memoryExtractSystemConst {
		t.Fatal("应使用提取系统提示词")
	}
	user := req.History[0].Text()
	if !strings.Contains(user, "不要用 tab") || !strings.Contains(user, "帮我加个函数") {
		t.Fatal("请求应包含全部 5 轮正文")
	}
	if !strings.Contains(user, "IS trusted") {
		t.Fatal("已信任应标 trusted")
	}
	if _, err := s.ReadByName(ScopeUser, "prefers-any"); err != nil {
		t.Fatal("feedback 应落用户级:", err)
	}
}

// 同一轮次重复登记不重复计数;已处理的轮次不再补采。
func TestExtractorDedupTurns(t *testing.T) {
	s := New(t.TempDir(), t.TempDir())
	p := &fakeProv{reply: `[]`}
	e := NewExtractor(s, p, "m", nil)
	for i := 0; i < 5; i++ {
		e.ObserveTurn(turn(0, "u", "a")) // 同一 ID 5 次
	}
	e.mu.Lock()
	n := len(e.pending)
	e.mu.Unlock()
	if n != 1 {
		t.Fatalf("重复 ID 应只计 1 次, got %d", n)
	}
}

// 未信任项目:提取器不发送项目级变更(也不迁移到用户级)。
func TestExtractorUntrustedDropsProjectChanges(t *testing.T) {
	s := New(t.TempDir(), t.TempDir())
	p := &fakeProv{reply: `[{"op":"add","type":"project","name":"pg15","description":"d","body":"b"},{"op":"add","type":"user","name":"prefers-go","description":"d","body":"b"}]`}
	e := NewExtractor(s, p, "m", nil)
	e.SetTrusted(false)
	done := make(chan struct{})
	e.onDone = func(applied int, err error) {
		if applied != 1 || err != nil {
			t.Errorf("applied=%d err=%v", applied, err)
		}
		close(done)
	}
	e.Start()
	defer e.Stop()
	for i := 0; i < 5; i++ {
		e.ObserveTurn(turn(i, "u", "a"))
	}
	waitDone(t, done)
	if !strings.Contains(p.last().History[0].Text(), "NOT trusted") {
		t.Fatal("请求应标 NOT trusted")
	}
	if _, err := s.ReadByName(ScopeProject, "pg15"); err == nil {
		t.Fatal("未信任时不应写项目级")
	}
	if _, err := s.ReadByName(ScopeUser, "pg15"); err == nil {
		t.Fatal("项目条目不应迁移到用户级")
	}
	if _, err := s.ReadByName(ScopeUser, "prefers-go"); err != nil {
		t.Fatal("用户级条目应写入:", err)
	}
}

func TestExtractorStaleAfterResetByOtherStore(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reset func(*Store) error
	}{
		{"clear-user", func(s *Store) error { return s.Clear(ScopeUser) }},
		{"clear-project", func(s *Store) error { return s.Clear(ScopeProject) }},
		{"disable-enable", func(s *Store) error {
			if err := s.SetEnabled(false); err != nil {
				return err
			}
			return s.SetEnabled(true)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStore(t)
			p := &fakeProv{reply: `[{"op":"add","type":"user","name":"x","description":"d","body":"b"}]`}
			e := NewExtractor(s, p, "m", nil)
			e.SetTrusted(true)
			var resetErr error
			p.streamHook = func() { resetErr = tc.reset(New(s.userDir, s.projDir)) }
			done := make(chan error, 1)
			e.onDone = func(_ int, err error) { done <- err }
			for i := 0; i < Trigger; i++ {
				e.ObserveTurn(turn(i, "old", "old answer"))
			}
			e.Drain()
			waitDone(t, e.stopped)
			if resetErr != nil {
				t.Fatalf("reset while provider was running: %v", resetErr)
			}
			select {
			case err := <-done:
				if !errors.Is(err, ErrStale) {
					t.Fatalf("extraction returned %v", err)
				}
			default:
				t.Fatal("extraction did not complete")
			}
			if _, err := s.ReadByName(ScopeUser, "x"); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("stale proposal wrote a note: %v", err)
			}
		})
	}
}

// 关闭后不再提取,并丢弃关闭期间登记的轮次。
func TestExtractorDisabledDropsPending(t *testing.T) {
	s := New(t.TempDir(), t.TempDir())
	enabled := false
	p := &fakeProv{reply: `[]`}
	e := NewExtractor(s, p, "m", func() bool { return enabled })
	e.Start()
	defer e.Stop()
	for i := 0; i < 5; i++ {
		e.ObserveTurn(turn(i, "u", "a"))
	}
	time.Sleep(50 * time.Millisecond)
	if p.count() != 0 {
		t.Fatal("关闭时不应发请求")
	}
	e.mu.Lock()
	n := len(e.pending)
	e.mu.Unlock()
	if n != 0 {
		t.Fatalf("关闭期间的轮次应被丢弃, got %d", n)
	}
}

// 提取失败保留现有笔记、不阻断;下一次仍可触发。
func TestExtractorFailureKeepsNotes(t *testing.T) {
	s := New(t.TempDir(), t.TempDir())
	exp := map[Scope]uint64{ScopeUser: s.Version(ScopeUser)}
	if _, _, err := s.Apply(exp, []Change{{Op: "add", Type: TypeUser, Name: "keep", Description: "d", Body: "b"}}); err != nil {
		t.Fatal(err)
	}
	p := &fakeProv{err: errors.New("boom")}
	e := NewExtractor(s, p, "m", nil)
	done := make(chan struct{})
	e.onDone = func(int, error) { close(done) }
	e.Start()
	defer e.Stop()
	for i := 0; i < 5; i++ {
		e.ObserveTurn(turn(i, "u", "a"))
	}
	waitDone(t, done)
	if _, err := s.ReadByName(ScopeUser, "keep"); err != nil {
		t.Fatal("失败不应删除现有笔记")
	}
	e.mu.Lock()
	n := len(e.pending)
	e.mu.Unlock()
	if n != 5 {
		t.Fatalf("失败后轮次应保留待下次, got %d", n)
	}
}

func TestExtractorIdleDrainReturnsImmediately(t *testing.T) {
	e := NewExtractor(newStore(t), &fakeProv{}, "m", nil)
	start := time.Now()
	e.Drain()
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("idle drain took %s", elapsed)
	}
	waitDone(t, e.stopped)
}

func TestExtractorDrainProcessesPartialBatch(t *testing.T) {
	s := newStore(t)
	p := &fakeProv{reply: `[{"op":"add","type":"user","name":"saved-on-exit","description":"d","body":"b"}]`}
	e := NewExtractor(s, p, "m", nil)
	e.ObserveTurn(turn(1, "u", "a"))
	e.Drain()
	if p.count() != 1 {
		t.Fatalf("wanted one final extraction, got %d", p.count())
	}
	if _, err := s.ReadByName(ScopeUser, "saved-on-exit"); err != nil {
		t.Fatal(err)
	}
}

type slowProvider struct {
	started chan context.Context
	release chan struct{}
}

func (*slowProvider) Name() string { return "slow" }

func (p *slowProvider) Stream(ctx context.Context, _ llm.Request) (<-chan llm.Event, error) {
	p.started <- ctx
	<-p.release
	m := llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText,
		Text: `[{"op":"add","type":"user","name":"late","description":"d","body":"b"}]`}}}
	out := make(chan llm.Event, 1)
	out <- llm.Event{Kind: llm.EventDone, Message: &m}
	close(out)
	return out, nil
}

func TestExtractorDrainCancelsLateResponse(t *testing.T) {
	s := newStore(t)
	p := &slowProvider{started: make(chan context.Context, 1), release: make(chan struct{})}
	var release sync.Once
	unblock := func() { release.Do(func() { close(p.release) }) }
	t.Cleanup(unblock)
	e := NewExtractor(s, p, "m", nil)
	defer e.Stop()
	e.Start()
	for i := 0; i < Trigger; i++ {
		e.ObserveTurn(turn(i, "u", "a"))
	}
	var ctx context.Context
	select {
	case ctx = <-p.started:
	case <-time.After(time.Second):
		t.Fatal("provider never started")
	}
	drained := make(chan struct{})
	go func() {
		e.drain(25 * time.Millisecond)
		close(drained)
	}()
	waitDone(t, drained)
	if ctx.Err() == nil {
		t.Fatal("drain did not cancel the provider")
	}
	unblock()
	waitDone(t, e.stopped)
	if _, err := s.ReadByName(ScopeUser, "late"); err == nil {
		t.Fatal("late result wrote a note")
	}
}

func TestExtractorDrainCancelsProcessLockWait(t *testing.T) {
	s := newStore(t)
	p := &slowProvider{started: make(chan context.Context, 1), release: make(chan struct{})}
	e := NewExtractor(s, p, "m", nil)
	defer e.Stop()
	var release sync.Once
	unblock := func() { release.Do(func() { close(p.release) }) }
	t.Cleanup(unblock)
	e.Start()
	for i := 0; i < Trigger; i++ {
		e.ObserveTurn(turn(i, "u", "a"))
	}
	select {
	case <-p.started:
	case <-time.After(2 * time.Second):
		t.Fatal("provider never started")
	}
	peer := startMemoryPeer(t, s, ScopeUser, "hold", "", "")
	if got := peer.read(t); got != "ready" {
		t.Fatal(got)
	}
	unblock()
	e.drain(40 * time.Millisecond)
	select {
	case <-e.stopped:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("exit did not cancel the contested commit")
	}
	if _, err := s.ReadByName(ScopeUser, "late"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("late result wrote a note: %v", err)
	}
}

func TestExtractorDiscardsQueuedTurnsAfterExternalReset(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reset func(*Store) error
	}{
		{"clear", func(s *Store) error { return s.Clear(ScopeUser) }},
		{"disable-enable", func(s *Store) error {
			if err := s.SetEnabled(false); err != nil {
				return err
			}
			return s.SetEnabled(true)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStore(t)
			p := &fakeProv{reply: `[]`}
			e := NewExtractor(s, p, "m", nil)
			e.ObserveTurn(turn(0, "old", "old answer"))
			if err := tc.reset(New(s.userDir, s.projDir)); err != nil {
				t.Fatal(err)
			}
			e.Drain()
			if p.count() != 0 {
				t.Fatal("a pre-reset turn was submitted to the model")
			}
		})
	}
}

const memoryExtractSystemConst = prompts.MemoryExtractSystem
