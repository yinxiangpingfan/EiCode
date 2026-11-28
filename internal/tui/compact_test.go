package tui

import (
	"strings"
	"testing"
	"time"

	"eicode/internal/agent"
	"eicode/internal/compact"
	"eicode/internal/llm"
	"eicode/internal/store"
)

// 压缩事件:持久化一条 compact 记录并在转录区画分割线。
func TestCompactEventPersistsAndDrawsDivider(t *testing.T) {
	s := &store.Session{History: make([]llm.Message, 2)}
	c := New(nil, s, nil, 0)
	res := compact.Result{OK: true, Trigger: compact.TriggerAuto, Summary: "SUM", Dropped: 12345,
		Old: []llm.Message{{Role: llm.RoleUser}}, KeptFrom: 2,
		Messages: []llm.Message{{Role: llm.RoleUser, Origin: llm.OriginReminder, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "summary"}}}}}
	c.onEvent(agent.Event{Kind: agent.EventCompact, Compact: &res})
	if len(s.Compactions()) != 0 {
		t.Fatal("checkpoint must wait for raw turn persistence")
	}
	c.onEvent(agent.Event{Kind: agent.EventTurnDone})
	cps := s.Compactions()
	if len(cps) != 1 || cps[0].Trigger != "auto" || cps[0].KeptFrom != 2 {
		t.Fatalf("应持久化压缩记录: %+v", cps)
	}
	if len(c.chat.entries) == 0 || c.chat.entries[len(c.chat.entries)-1].Compact == "" {
		t.Fatal("应追加分割线条目")
	}
	frame := drawTranscript(&c.chat, 80, 8)
	if !strings.Contains(frame, "自动压缩") {
		t.Fatalf("分割线应可见:\n%s", frame)
	}
}

// 恢复会话:压缩边界处插入分割线,其余消息照常渲染。
func TestLoadHistoryDrawsCompactDividerAtBoundary(t *testing.T) {
	s := &store.Session{History: []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "old question"}}},
		{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "old answer"}}},
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "new question"}}},
		{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "new answer"}}},
	}}
	_ = s.AppendCompact(store.Compact{TS: time.Now(), Trigger: "manual", Summary: "s", KeptFrom: 2,
		Messages: []llm.Message{{Role: llm.RoleUser, Origin: llm.OriginReminder, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "x"}}}}})
	c := New(nil, s, nil, 0)
	c.LoadHistory()
	var kinds []string
	for _, e := range c.chat.entries {
		switch {
		case e.Compact != "":
			kinds = append(kinds, "divider")
		case e.Text != "":
			kinds = append(kinds, "text")
		}
	}
	want := []string{"text", "text", "divider", "text", "text"}
	if strings.Join(kinds, ",") != strings.Join(want, ",") {
		t.Fatalf("分割线应在 KeptFrom=2 处: %v", kinds)
	}
	frame := drawTranscript(&c.chat, 80, 20)
	if !strings.Contains(frame, "手动压缩") || !strings.Contains(frame, "old question") || !strings.Contains(frame, "new question") {
		t.Fatalf("完整历史与分割线应同时可见:\n%s", frame)
	}
}

// /compact 命令:压缩未启用时状态行提示。
func TestCompactCommandWithoutCompactor(t *testing.T) {
	c := New(nil, &store.Session{}, nil, 0)
	c.command("/compact")
	if !strings.Contains(c.status.Get(), "压缩未启用") {
		t.Fatalf("状态行: %s", c.status.Get())
	}
}
