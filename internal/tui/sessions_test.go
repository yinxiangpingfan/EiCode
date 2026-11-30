package tui

import (
	"errors"
	"strings"
	"testing"
	"time"

	"eicode/internal/agent"
	"eicode/internal/llm"
	"eicode/internal/store"
)

type fakeSessions struct {
	items   []store.ListItem
	resumed string
	deleted []string
	err     error
}

func (f *fakeSessions) Sessions() []store.ListItem { return f.items }
func (f *fakeSessions) Resume(id string) (*store.Session, string, error) {
	if f.err != nil {
		return nil, "", f.err
	}
	f.resumed = id
	s := &store.Session{ID: id, Cwd: "/p", Provider: "p", Model: "m",
		History: []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "restored"}}}}}
	return s, "已恢复会话 " + id, nil
}
func (f *fakeSessions) Delete(id string) error {
	f.deleted = append(f.deleted, id)
	return nil
}

func newSessionTestApp(t *testing.T) *ChatApp {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	session, err := store.Open(t.TempDir(), "fixture", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return New(nil, session, nil, 0)
}

// /resume 无参列出报告;有参按序号或 ID 前缀切换并重载历史。
func TestResumeListsAndSwitches(t *testing.T) {
	c := newSessionTestApp(t)
	fs := &fakeSessions{items: []store.ListItem{
		{ID: "aaaa1111", Title: "第一个", MessageCount: 4, LastActiveAt: time.Now()},
		{ID: "bbbb2222", Title: "第二个", MessageCount: 2, LastActiveAt: time.Now().Add(-time.Hour), Summary: "摘要文本"},
	}}
	c.SetSessions(fs)
	c.command("/resume")
	if !strings.Contains(c.sessionsReport(), "第一个") || !strings.Contains(c.sessionsReport(), "摘要文本") {
		t.Fatal("报告应包含标题与摘要")
	}
	c.command("/resume 2")
	if fs.resumed != "bbbb2222" || c.session.ID != "bbbb2222" {
		t.Fatalf("按序号应切到第二个: resumed=%s session=%s", fs.resumed, c.session.ID)
	}
	if len(c.chat.entries) == 0 {
		t.Fatal("切换后应重载历史")
	}
	c.command("/resume aaaa")
	if fs.resumed != "aaaa1111" {
		t.Fatalf("按前缀应切到第一个: %s", fs.resumed)
	}
	c.command("/resume zzz")
	if !strings.Contains(c.status.Get(), "没有匹配") {
		t.Fatalf("不匹配应提示: %q", c.status.Get())
	}
	c.command("/resume aaaa1111")
	if !strings.Contains(c.status.Get(), "已是当前会话") {
		t.Fatalf("切到当前应提示: %q", c.status.Get())
	}
}

// 恢复失败不改变当前会话。
func TestResumeFailureKeepsSession(t *testing.T) {
	c := newSessionTestApp(t)
	before := c.session.ID
	fs := &fakeSessions{err: errors.New("boom"), items: []store.ListItem{{ID: "any"}}}
	c.SetSessions(fs)
	c.command("/resume any")
	if c.session.ID != before || !strings.Contains(c.status.Get(), "恢复失败") {
		t.Fatalf("失败不应切换: %q", c.status.Get())
	}
}

// /rename 写入手工标题;空参按参数语法错误处理:界面提示用法,草稿原样走普通对话。
func TestRenameCommand(t *testing.T) {
	c := newSessionTestApp(t)
	c.command("/rename")
	if !strings.Contains(lastNotice(c), "用法: /rename <标题>") {
		t.Fatalf("空参应提示用法: %q", lastNotice(c))
	}
	c.command("/rename 我的新标题")
	if !strings.Contains(c.status.Get(), "已改名") {
		t.Fatalf("应提示成功: %q", c.status.Get())
	}
	if path := c.session.Archive(); path != "" {
		t.Fatalf("renaming a draft created an archive: %q", path)
	}
}

// 启动恢复:距上次活跃超过 24 小时只提示一次时间跨度。
func TestTimeGapNoticeOnce(t *testing.T) {
	c := newSessionTestApp(t)
	if err := c.session.AppendTurn(store.Turn{User: "saved older conversation"}); err != nil {
		t.Fatal(err)
	}
	id := c.session.ID
	fs := &fakeSessions{items: []store.ListItem{{ID: id, LastActiveAt: time.Now().Add(-48 * time.Hour)}}}
	c.SetSessions(fs)
	c.LoadHistory() // 先装配再重载:启动路径也是如此
	if !c.timeGapNoted {
		t.Fatal("超过 24h 应提示")
	}
	if !strings.Contains(humanDur(48*time.Hour), "天") || !strings.Contains(humanDur(90*time.Minute), "小时") || !strings.Contains(humanDur(5*time.Minute), "分钟") {
		t.Fatal("humanDur 分级错误")
	}
	c.LoadHistory() // 再跑一次不重复
	if !c.timeGapNoted {
		t.Fatal("标记应保持")
	}
	// 未超阈值不提示
	c2 := newSessionTestApp(t)
	if err := c2.session.AppendTurn(store.Turn{User: "saved recent conversation"}); err != nil {
		t.Fatal(err)
	}
	c2.SetSessions(&fakeSessions{items: []store.ListItem{{ID: c2.session.ID, LastActiveAt: time.Now()}}})
	c2.LoadHistory()
	if c2.timeGapNoted {
		t.Fatal("未超阈值不应提示")
	}
}

// 后台摘要节奏:两轮后首次,之后每 10 轮一次;错误/取消轮不计。
func TestSummaryCadence(t *testing.T) {
	c := newSessionTestApp(t)
	var calls []int
	c.SetSummaryHook(func(_ string, turns int, _, _ string) { calls = append(calls, turns) })
	done := agent.Event{Kind: agent.EventTurnDone, End: agent.EndDone, Message: &llm.Message{Blocks: []llm.Block{{Kind: llm.BlockText, Text: "ok"}}}}
	for i := 0; i < 12; i++ {
		if err := c.saveTurn(done); err != nil {
			t.Fatal(err)
		}
		c.maybeSummarize(done)
	}
	if len(calls) != 2 || calls[0] != 2 || calls[1] != 12 {
		t.Fatalf("应在第 2、12 轮触发: %v", calls)
	}
	c.maybeSummarize(agent.Event{End: agent.EndCanceled})
	if len(calls) != 2 {
		t.Fatal("取消轮不应触发")
	}
	cwd, id := c.session.Cwd, c.session.ID
	if err := c.session.Close(); err != nil {
		t.Fatal(err)
	}
	resumed, err := store.OpenByID(cwd, id, "fixture", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resumed.Close() })
	c.switchSession(resumed, "")
	for i := 0; i < 2; i++ {
		if err := c.saveTurn(done); err != nil {
			t.Fatal(err)
		}
		c.maybeSummarize(done)
	}
	if len(calls) != 3 || calls[2] != 14 {
		t.Fatalf("续聊摘要应使用归档中的轮次序号: %v", calls)
	}
}
