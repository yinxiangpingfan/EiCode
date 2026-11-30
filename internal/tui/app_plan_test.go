// app_plan_test.go Plan/build 命令、状态行前缀与终止原因落盘测试。
package tui

import (
	"strings"
	"testing"
	"time"

	tui "github.com/grindlemire/go-tui"

	"eicode/internal/agent"
	"eicode/internal/llm"
	"eicode/internal/perm"
	"eicode/internal/prompts"
	"eicode/internal/store"
	"eicode/internal/tool"
)

func TestPlanBuildCommandsToggleStatusPrefix(t *testing.T) {
	c := New(nil, &store.Session{}, nil, 0)
	c.command("/plan")
	if c.mode != perm.ModePlan {
		t.Fatal("/plan 应进入 Plan")
	}
	if got := c.statusLine(100); !strings.HasPrefix(got, "Plan · ") {
		t.Fatalf("状态行应带 Plan 前缀: %q", got)
	}
	c.setStatus("就绪")
	if got := c.statusLine(100); !strings.HasPrefix(got, "Plan · 就绪") {
		t.Fatalf("状态行前缀: %q", got)
	}
	c.command("/build")
	if c.mode == perm.ModePlan {
		t.Fatal("/build 应退出 Plan")
	}
	c.setStatus("就绪")
	if got := c.statusLine(100); !strings.HasPrefix(got, "default · 就绪") {
		t.Fatalf("退出后应显示 default: %q", got)
	}
}

func TestUnknownCommandSendsOriginalDraft(t *testing.T) {
	c, p := chatFixture(t)
	c.command("/nope")
	if !strings.Contains(lastNotice(c), "未知命令 /nope") || !strings.Contains(lastNotice(c), "/help") {
		t.Fatalf("未知命令应在转录区提示并引导 /help: %q", lastNotice(c))
	}
	select {
	case req := <-p.requests:
		if last := req.History[len(req.History)-1]; last.Text() != "/nope" {
			t.Fatalf("未知命令应原样发送, got %q", last.Text())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("未知命令应作为普通对话发送一次")
	}
	if txt, ok := lastSentUserText(c); !ok || txt != "/nope" {
		t.Fatalf("转录区应显示原样用户消息, got %q %v", txt, ok)
	}
	drainTurn(t, c)
}

func TestNewSessionStartsInBuildMode(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	session, err := store.Open(t.TempDir(), "fixture", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	previousID := session.ID
	c := New(nil, session, nil, 0)
	c.handleSubmit("/plan")
	c.handleSubmit("/new")
	if session.ID == previousID || c.turn != nil || c.mode == perm.ModePlan || strings.HasPrefix(c.statusLine(100), "Plan · ") {
		t.Fatalf("expected a new idle session in Build mode; session=%s, status=%q", session.ID, c.status.Get())
	}
}

func TestSubmitUsesPlanModeTools(t *testing.T) {
	p := &captureProvider{requests: make(chan llm.Request, 1), events: make(chan llm.Event, 1)}
	p.events <- llm.Event{Kind: llm.EventDone, Message: &llm.Message{Role: llm.RoleAssistant,
		Blocks: []llm.Block{{Kind: llm.BlockText, Text: "计划"}}}}
	r, err := tool.Builtin(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := New(agent.New(p, r, nil), &store.Session{}, nil, 0)
	c.command("/plan")
	c.editor.InsertText("做个计划")
	c.editor.HandleEvent(tui.KeyEvent{Key: tui.KeyEnter})

	select {
	case req := <-p.requests:
		if len(req.Tools) != 6 {
			t.Fatalf("工具声明应全量(与模式无关): %d", len(req.Tools))
		}
		if req.System != prompts.System() {
			t.Fatal("系统指令应等于稳定系统提示词(与模式无关)")
		}
		// 首个用户轮后紧跟完整 Plan 提醒(持久化补充消息)
		if len(req.History) < 2 {
			t.Fatalf("历史应合用户+提醒: %d", len(req.History))
		}
		rem := req.History[len(req.History)-1]
		if rem.Origin != llm.OriginReminder || !strings.Contains(rem.Text(), "Plan mode is active") {
			t.Fatalf("应注入 Plan 提醒: %+v", rem)
		}
	case <-time.After(time.Second):
		t.Fatal("未发起请求")
	}
	close(p.events)
}

func TestTurnDoneCanceledSavesTurn(t *testing.T) {
	session := &store.Session{}
	c := New(nil, session, nil, 0)
	c.user = "取消我"
	c.chat.append(msgView{Role: llm.RoleAssistant, Streaming: true})
	c.onEvent(agent.Event{Kind: agent.EventTextDelta, Text: "半段"})
	c.onEvent(agent.Event{Kind: agent.EventTurnDone, End: agent.EndCanceled, Turn: []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "取消我"}}},
		{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "半段"}}},
	}})
	if len(session.History) != 2 {
		t.Fatalf("取消轮应落盘: %+v", session.History)
	}
	if !strings.Contains(c.status.Get(), "已取消") {
		t.Fatalf("状态行应提示取消: %q", c.status.Get())
	}
}

func TestEventUserIsNotRenderedTwice(t *testing.T) {
	c := New(nil, &store.Session{}, nil, 0)
	c.chat.append(msgView{Role: llm.RoleUser, Text: "问题"})
	n := len(c.chat.entries)
	c.onEvent(agent.Event{Kind: agent.EventUser, Text: "问题"})
	if len(c.chat.entries) != n {
		t.Fatal("EventUser 不应重复渲染")
	}
}
