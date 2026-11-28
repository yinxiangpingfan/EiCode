package store

import (
	"testing"
	"time"

	"eicode/internal/llm"
)

// 压缩记录 append-only 往返:完整 History 不变,compactions 登记边界,旧版本未带字段照常。
func TestCompactRecordRoundTrip(t *testing.T) {
	dir := t.TempDir()
	rootOverride = dir
	t.Cleanup(func() { rootOverride = "" })
	cwd := t.TempDir()
	s, err := Open(cwd, "test", "m")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AppendTurn(Turn{TS: time.Now(), User: "q1", Messages: []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "q1"}}},
		{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "a1"}}},
	}}); err != nil {
		t.Fatal(err)
	}
	msgs := []llm.Message{
		{Role: llm.RoleUser, Origin: llm.OriginReminder, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "<summary>x</summary>"}}},
		{Role: llm.RoleUser, Origin: llm.OriginReminder, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "boundary"}}},
	}
	if err := s.AppendCompact(Compact{TS: time.Now(), Trigger: "auto", Summary: "x", Before: 1000, After: 100, KeptFrom: 2, Messages: msgs}); err != nil {
		t.Fatal(err)
	}
	// 完整历史不变(append-only)
	if len(s.History) != 2 {
		t.Fatalf("完整历史不应被改动: %d", len(s.History))
	}
	s.Close()

	s2, err := Open(cwd, "test", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if len(s2.History) != 2 {
		t.Fatalf("回放历史: %d", len(s2.History))
	}
	cps := s2.Compactions()
	if len(cps) != 1 || cps[0].Trigger != "auto" || cps[0].Summary != "x" || cps[0].KeptFrom != 2 || cps[0].Before != 1000 || cps[0].After != 100 {
		t.Fatalf("压缩记录往返: %+v", cps)
	}
	if len(cps[0].Messages) != 2 || cps[0].Messages[0].Text() != "<summary>x</summary>" || cps[0].Messages[0].Origin != llm.OriginReminder {
		t.Fatalf("压缩消息往返: %+v", cps[0].Messages)
	}
	view, offset, prefix := s2.ModelHistory()
	if len(view) != 2 || view[0].Text() != "<summary>x</summary>" || offset != 0 || prefix != 2 {
		t.Fatalf("restored model context: %v, offset=%d, prefix=%d", view, offset, prefix)
	}
	// /new 清空压缩记录
	if err := s2.NewFile(); err != nil {
		t.Fatal(err)
	}
	if len(s2.Compactions()) != 0 {
		t.Fatal("新会话应清空压缩记录")
	}
}

// Raw indices must not reach disk after an earlier turn was missed.
func TestAppendFailureStopsRecordingAtLastConsistentTurn(t *testing.T) {
	dir := t.TempDir()
	s, err := create(dir, dir, "test", "m")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AppendTurn(Turn{User: "written"}); err != nil {
		t.Fatal(err)
	}
	if err := s.file.Close(); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"failed", "memory only"} {
		if err := s.AppendTurn(Turn{User: text}); err == nil {
			t.Fatal("write failure must be reported on each affected turn")
		}
	}
	if len(s.History) != 3 || s.History[2].Text() != "memory only" {
		t.Fatal("running session did not retain the complete in-memory transcript")
	}
	reopened := loadLatest(dir, dir, "test", "m")
	if reopened == nil {
		t.Fatal("could not reload the last consistent transcript")
	}
	defer reopened.Close()
	if len(reopened.History) != 1 || reopened.History[0].Text() != "written" {
		t.Fatal("a missing raw turn must not create a gap in the persisted history")
	}
}
