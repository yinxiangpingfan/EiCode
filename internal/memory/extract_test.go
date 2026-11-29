package memory

import (
	"context"
	"errors"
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
	ch <- llm.Event{Kind: llm.EventTextDelta, Text: reply}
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

// 清空发生在提取期间:版本不一致,结果作废(ErrStale),不覆盖用户的清空。
func TestExtractorStaleAfterClear(t *testing.T) {
	s := New(t.TempDir(), t.TempDir())
	p := &fakeProv{reply: `[{"op":"add","type":"user","name":"x","description":"d","body":"b"}]`}
	e := NewExtractor(s, p, "m", nil)
	done := make(chan struct{})
	var gotErr error
	e.onDone = func(applied int, err error) {
		gotErr = err
		close(done)
	}
	// 在 extract 取版本之后、提交之前清空:用 onDone 前的钩子难插入,改为在 Stream 中清空。
	p.streamHook = func() { _ = s.Clear(ScopeUser) }
	e.Start()
	defer e.Stop()
	for i := 0; i < 5; i++ {
		e.ObserveTurn(turn(i, "u", "a"))
	}
	waitDone(t, done)
	if !errors.Is(gotErr, ErrStale) {
		t.Fatalf("清空后应返回 ErrStale, got %v", gotErr)
	}
	if _, err := s.ReadByName(ScopeUser, "x"); err == nil {
		t.Fatal("过期结果不应落盘")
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

const memoryExtractSystemConst = prompts.MemoryExtractSystem
