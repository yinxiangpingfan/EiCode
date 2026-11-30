package store

import (
	"testing"
	"time"

	"eicode/internal/compact"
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
	if err := s2.NewDraft(s2.Provider, s2.Model); err != nil {
		t.Fatal(err)
	}
	if len(s2.Compactions()) != 0 {
		t.Fatal("新会话应清空压缩记录")
	}
}

// Raw indices must not reach disk after an earlier turn was missed.
func TestAppendFailureStopsRecordingAtLastConsistentTurn(t *testing.T) {
	setup(t)
	cwd := t.TempDir()
	s := openFixture(t, cwd, "")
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
	reopened := openFixture(t, cwd, s.ID)
	if len(reopened.History) != 1 || reopened.History[0].Text() != "written" {
		t.Fatal("a missing raw turn must not create a gap in the persisted history")
	}
}

func TestRecoveryCoordinatesAcrossGapsAndCompaction(t *testing.T) {
	setup(t)
	cwd := t.TempDir()
	s := openFixture(t, cwd, "")
	env := userText("env")
	env.Origin = llm.OriginEnv
	if err := s.AppendEnv(env); err != nil {
		t.Fatal(err)
	}
	prefixDecision := compact.L1Decision{Key: "v1:3:0", Preview: []byte("prefix preview")}
	if err := s.AppendTurn(Turn{Messages: []llm.Message{userText("prefix"), toolCall("repeat"), toolResult("repeat")},
		L1Decisions: []compact.L1Decision{prefixDecision}}); err != nil {
		t.Fatal(err)
	}
	id, archive := s.ID, s.Archive()
	oldSummary := userText("pre-gap summary")
	oldSummary.Origin = llm.OriginReminder
	if err := s.AppendCompact(Compact{KeptFrom: 1, Messages: []llm.Message{oldSummary}}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	badCoordinates := turnJSON{Type: "turn", Messages: []msgJSON{toMsgJSON(userText("after parse gap")),
		toMsgJSON(toolCall("repeat")), toMsgJSON(toolResult("repeat"))},
		L1Decisions: []compact.L1Decision{{Key: "v1:6:0", Preview: []byte("uncertain preview")}}}
	badCompact := compactJSON{Type: "compact", KeptFrom: 4, Messages: []msgJSON{toMsgJSON(userText("uncertain summary"))}}
	appendArchive(t, archive, "bad line\n"+recordLine(t, badCoordinates)+"\n"+recordLine(t, badCompact)+"\n")
	s = openFixture(t, cwd, id)
	view, offset, prefix := s.ModelHistory()
	if len(view) != 8 || view[1].Text() != oldSummary.Text() || view[5].Text() != "after parse gap" || offset != -1 || prefix != 2 {
		t.Fatalf("gap should keep earlier safe checkpoint and independent turns: %v, offset=%d prefix=%d", view, offset, prefix)
	}
	if ds := s.L1Decisions(); len(ds) != 1 || ds[0].Key != prefixDecision.Key {
		t.Fatalf("only the pre-gap decision is safe: %+v", ds)
	}
	s.Close()

	appendArchive(t, archive, turnLine(t, userText("dangling"), toolCall("repeat"))+"\n"+turnLine(t, userText("discarded"))+"\n")
	s = openFixture(t, cwd, "")
	assertModelTexts(t, s, "env", "prefix", "", "", "after parse gap", "", "")
	freshSummary := userText("new summary")
	freshSummary.Origin = llm.OriginReminder
	freshDecision := compact.L1Decision{Key: "v1:9:0", Preview: []byte("new preview")}
	if err := s.AppendTurn(Turn{Messages: []llm.Message{userText("resumed"), toolCall("repeat"), toolResult("repeat")},
		L1Decisions: []compact.L1Decision{freshDecision}, Compactions: []Compact{{KeptFrom: 7, Messages: []llm.Message{freshSummary}}}}); err != nil {
		t.Fatal(err)
	}
	assertCompact := func(s *Session) {
		t.Helper()
		view, offset, prefix := s.ModelHistory()
		if len(view) != 5 || view[0].Origin != llm.OriginEnv || view[1].Text() != "new summary" || view[2].Text() != "resumed" || offset != 5 || prefix != 2 {
			t.Fatalf("new checkpoint should use contiguous replay coordinates: %v, offset=%d prefix=%d", view, offset, prefix)
		}
		dividers := s.Compactions()
		if len(dividers) != 2 || dividers[0].KeptFrom != 1 || dividers[1].KeptFrom != 10 || s.History[10].Text() != "resumed" {
			t.Fatalf("expected verified dividers in the raw transcript: %+v", dividers)
		}
		ds := s.L1Decisions()
		if len(ds) != 2 || ds[0].Key != prefixDecision.Key || ds[1].Key != freshDecision.Key {
			t.Fatalf("expected both verified decisions: %+v", ds)
		}
		co := compact.New(nil, compact.Config{})
		co.RestoreL1Decisions(ds)
		request := co.ApplyL1At(view, offset)
		if got := request[4].Blocks[0].ToolResult.Content; got != string(freshDecision.Preview) {
			t.Fatalf("wrong preview on resumed tool result: %q", got)
		}
		if got := s.History[12].Blocks[0].ToolResult.Content; got != "repeat" {
			t.Fatalf("L1 modified the raw transcript: %q", got)
		}
	}
	assertCompact(s)
	s.Close()
	assertCompact(openFixture(t, cwd, id))
}
