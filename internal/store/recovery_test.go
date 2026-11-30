package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"eicode/internal/compact"
	"eicode/internal/llm"
)

func writeArchive(t *testing.T, dir, cwd, id string, lines ...string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "session-20260101-000000-"+id+".jsonl")
	meta := metaJSON{Type: "meta", ID: id, StartedAt: "2026-01-01T00:00:00Z", Cwd: cwd, Provider: "p", Model: "m", Version: "t"}
	all := append([]string{recordLine(t, meta)}, lines...)
	if err := os.WriteFile(p, []byte(strings.Join(all, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func recordLine(t *testing.T, record any) string {
	t.Helper()
	b, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func turnLine(t *testing.T, msgs ...llm.Message) string {
	t.Helper()
	tj := turnJSON{Type: "turn", TS: "2026-01-01T00:00:01Z"}
	for _, m := range msgs {
		tj.Messages = append(tj.Messages, toMsgJSON(m))
	}
	return recordLine(t, tj)
}

func userText(text string) llm.Message {
	return llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: text}}}
}

func toolCall(id string) llm.Message {
	return llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockToolUse,
		ToolUse: &llm.ToolUse{ID: id, Name: "fixture", Input: []byte(`{}`)}}}}
}

func toolResult(id string) llm.Message {
	return llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockToolResult,
		ToolResult: &llm.ToolResult{ToolID: id, Name: "fixture", Content: id}}}}
}

func appendArchive(t *testing.T, archive, data string) {
	t.Helper()
	f, err := os.OpenFile(archive, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(data); err != nil {
		t.Fatal(err)
	}
}

func archiveText(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func openFixture(t *testing.T, cwd, id string) *Session {
	t.Helper()
	var s *Session
	var err error
	if id == "" {
		s, err = Open(cwd, "p", "m")
	} else {
		s, err = OpenByID(cwd, id, "p", "m")
	}
	if s != nil {
		t.Cleanup(func() { s.Close() })
	}
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func assertModelTexts(t *testing.T, s *Session, want ...string) {
	t.Helper()
	view, offset, prefix := s.ModelHistory()
	var got []string
	for _, m := range view {
		got = append(got, m.Text())
	}
	if !slices.Equal(got, want) || offset != 0 || prefix != 0 {
		t.Fatalf("model history = %q, offset %d, prefix %d; want %q in contiguous coordinates", got, offset, prefix, want)
	}
}

func assertRecovered(t *testing.T, s *Session, why string) {
	t.Helper()
	if ok, reason := s.Recovered(); !ok || !strings.Contains(reason, why) {
		t.Fatalf("Recovered() = %v, %q; want reason containing %q", ok, reason, why)
	}
}

func archiveDir(t *testing.T, cwd string) string {
	t.Helper()
	p, err := ProjectDir(ProjectKey(cwd))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReplaySkipsBadMiddleLine(t *testing.T) {
	for _, method := range []string{"startup", "by ID"} {
		t.Run(method, func(t *testing.T) {
			setup(t)
			cwd := t.TempDir()
			p := writeArchive(t, archiveDir(t, cwd), cwd, "bad-line", turnLine(t, userText("one")),
				"{this is not json", `{"type":"future_thing","x":1}`, turnLine(t, userText("two")))
			id := "bad-line"
			if method == "startup" {
				id = ""
			}
			before := archiveText(t, p)
			s := openFixture(t, cwd, id)
			if s.ID != "bad-line" || s.Archive() != p || len(s.History) != 2 || archiveText(t, p) != before {
				t.Fatal("opening a recoverable archive must retain both complete turns and the original archive")
			}
			assertRecovered(t, s, "跳过 2 条")
			assertModelTexts(t, s, "one", "two")
			if err := s.AppendTurn(Turn{User: "three"}); err != nil {
				t.Fatal(err)
			}
			s.Close()
			assertModelTexts(t, openFixture(t, cwd, id), "one", "two", "three")
		})
	}
}

func TestReplayFailedFirstPromptMergeInvalidatesCoordinatesUntilRepair(t *testing.T) {
	setup(t)
	cwd := t.TempDir()
	const id = "first-prompt-merge"
	badTurn := turnJSON{Type: "turn", CompletesFirstPrompt: true,
		Messages:    []msgJSON{toMsgJSON(userText("different question")), toMsgJSON(toolCall("first")), toMsgJSON(toolResult("first"))},
		L1Decisions: []compact.L1Decision{{Key: "v1:3:0", Preview: []byte("untrusted first preview")}}}
	laterTurn := turnJSON{Type: "turn",
		Messages:    []msgJSON{toMsgJSON(userText("later question")), toMsgJSON(toolCall("second")), toMsgJSON(toolResult("second"))},
		L1Decisions: []compact.L1Decision{{Key: "v1:6:0", Preview: []byte("untrusted later preview")}}}
	checkpoint := compactJSON{Type: "compact", KeptFrom: 4, Messages: []msgJSON{toMsgJSON(userText("untrusted checkpoint"))}}
	path := writeArchive(t, archiveDir(t, cwd), cwd, id, `{"type":"first_prompt","user":"saved prompt"}`,
		recordLine(t, badTurn), recordLine(t, laterTurn), recordLine(t, checkpoint))
	before := archiveText(t, path)
	s := openFixture(t, cwd, id)
	assertRecovered(t, s, "首条提示词合并失败")
	assertModelTexts(t, s, "saved prompt", "different question", "", "", "later question", "", "")
	if len(s.History) != 7 || s.ArchivedTurns() != 2 || len(s.L1Decisions()) != 0 || len(s.Compactions()) != 0 {
		t.Fatal("replay must preserve readable records but skip unverified decisions and checkpoints")
	}

	decision := compact.L1Decision{Key: "v1:9:0", Preview: []byte("verified preview")}
	if err := s.AppendTurn(Turn{Messages: []llm.Message{userText("resumed"), toolCall("third"), toolResult("third")},
		L1Decisions: []compact.L1Decision{decision}, Compactions: []Compact{{KeptFrom: 7, Messages: []llm.Message{userText("verified checkpoint")}}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if raw := archiveText(t, path); !strings.HasPrefix(raw, before) || strings.Count(raw, `"type":"repair"`) != 1 {
		t.Fatalf("repair should append one baseline without changing earlier records: %s", raw)
	}
	s = openFixture(t, cwd, id)
	view, offset, prefix := s.ModelHistory()
	ds, cps := s.L1Decisions(), s.Compactions()
	if len(s.History) != 10 || s.ArchivedTurns() != 3 || len(view) != 4 || view[0].Text() != "verified checkpoint" ||
		view[1].Text() != "resumed" || offset != 6 || prefix != 1 || len(cps) != 1 || cps[0].KeptFrom != 7 ||
		len(ds) != 1 || ds[0].Key != decision.Key || string(ds[0].Preview) != string(decision.Preview) {
		t.Fatalf("expected only verified coordinates after repair: view=%v offset=%d prefix=%d decisions=%+v checkpoints=%+v", view, offset, prefix, ds, cps)
	}
}

func TestReplayIncompleteTailIsolatedAndRepaired(t *testing.T) {
	for _, interrupted := range []string{"", "!", "!\n", "!\n" + `{"type":"repair","version":`} {
		t.Run(interrupted, func(t *testing.T) {
			setup(t)
			cwd := t.TempDir()
			p := writeArchive(t, archiveDir(t, cwd), cwd, "tail", turnLine(t, userText("one")))
			// Even a fully formed JSON object is not committed without its newline.
			appendArchive(t, p, turnLine(t, userText("uncommitted"))+interrupted)
			before := archiveText(t, p)
			for _, id := range []string{"", "tail"} {
				s := openFixture(t, cwd, id)
				assertRecovered(t, s, "记录")
				assertModelTexts(t, s, "one")
				if len(s.History) != 1 {
					t.Fatalf("unterminated turn promoted to transcript: %+v", s.History)
				}
				s.Close()
			}
			if got := archiveText(t, p); got != before {
				t.Fatal("opening and closing without appending modified the archive")
			}
			s := openFixture(t, cwd, "tail")
			if err := s.AppendTurn(Turn{User: "two"}); err != nil {
				t.Fatal(err)
			}
			s.Close()
			raw := archiveText(t, p)
			if !strings.HasPrefix(raw, before) || strings.Contains(raw, "!!\n") || strings.Count(raw, `"type":"repair","version":1,`) != 1 {
				t.Fatalf("expected original bytes, one tail terminator per partial line and one valid repair: %s", raw)
			}
			again := openFixture(t, cwd, "")
			assertModelTexts(t, again, "one", "two")
			if again.ID != "tail" || again.Archive() != p || len(again.History) != 2 {
				t.Fatal("tail repair changed the archive identity or replayed the discarded record")
			}
		})
	}
}

func TestReplayTruncatedSegmentStaysDroppedAcrossRestarts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prefix []string
	}{
		{name: "safe prefix", prefix: []string{"one"}},
		{name: "empty safe prefix"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup(t)
			cwd := t.TempDir()
			var lines []string
			for _, text := range tc.prefix {
				lines = append(lines, turnLine(t, userText(text)))
			}
			lines = append(lines, turnLine(t, userText("broken"), toolCall("reused")),
				turnLine(t, userText("dropped")))
			p := writeArchive(t, archiveDir(t, cwd), cwd, "truncated", lines...)
			before := archiveText(t, p)
			s := openFixture(t, cwd, "")
			assertRecovered(t, s, "工具调用边界")
			assertModelTexts(t, s, tc.prefix...)
			if len(s.History) != len(tc.prefix)+3 || s.History[len(tc.prefix)+1].Blocks[0].ToolUse.ID != "reused" {
				t.Fatal("truncation lost raw history")
			}
			if err := s.AppendTurn(Turn{User: "resumed"}); err != nil {
				t.Fatal(err)
			}
			first := append(slices.Clone(tc.prefix), "resumed")
			assertModelTexts(t, s, first...)
			s.Close()
			s = openFixture(t, cwd, "truncated")
			assertModelTexts(t, s, first...)
			s.Close()
			// Later damage must block only its own segment, never reconnect old drops.
			appendArchive(t, p, turnLine(t, toolResult("reused"))+"\n"+turnLine(t, userText("also dropped"))+"\n")
			s = openFixture(t, cwd, "")
			assertModelTexts(t, s, first...)
			if err := s.AppendTurn(Turn{User: "resumed again"}); err != nil {
				t.Fatal(err)
			}
			s.Close()
			s = openFixture(t, cwd, "truncated")
			assertModelTexts(t, s, append(first, "resumed again")...)
			if s.Archive() != p || len(s.History) != len(tc.prefix)+7 {
				t.Fatalf("unexpected archive or raw history: %q, %v", s.Archive(), s.History)
			}
			if raw := archiveText(t, p); !strings.HasPrefix(raw, before) || strings.Count(raw, `"type":"repair","version":1,`) != 2 {
				t.Fatalf("expected two repair markers and original archive prefix: %s", raw)
			}
		})
	}
}

func TestReplayRejectsMismatchedRepairAndResumesAfterMarkerOnly(t *testing.T) {
	setup(t)
	cwd := t.TempDir()
	p := writeArchive(t, archiveDir(t, cwd), cwd, "marker", turnLine(t, toolCall("dangling")),
		`{"type":"repair","reason":"incomplete tail isolated"}`)
	rawLen, playableLen := 1, 0
	mark := repairJSON{Type: "repair", Version: 1, ID: "marker", Offset: int64(len(archiveText(t, p))) + 1,
		RawLen: &rawLen, PlayableLen: &playableLen}
	appendArchive(t, p, recordLine(t, mark)+"\n"+turnLine(t, userText("discarded"))+"\n")
	s := openFixture(t, cwd, "marker")
	assertModelTexts(t, s)
	// Simulate an interruption after persisting the marker but before the turn.
	marker := string(s.beginAppend())
	s.Close()
	appendArchive(t, p, marker)
	s = openFixture(t, cwd, "marker")
	assertModelTexts(t, s)
	if err := s.AppendTurn(Turn{User: "retry"}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	assertModelTexts(t, openFixture(t, cwd, "marker"), "retry")
	if got := strings.Count(archiveText(t, p), marker); marker == "" || got != 1 {
		t.Fatalf("persisted repair marker should be reused: %q, count %d", marker, got)
	}
}

func TestReplayToolBatchesMustBeAdjacentAndComplete(t *testing.T) {
	one, two := toolCall("a"), toolCall("b")
	ra, rb := toolResult("a"), toolResult("b")
	batch := one
	batch.Blocks = append(batch.Blocks, two.Blocks...)
	results := ra
	results.Blocks = append(results.Blocks, rb.Blocks...)
	duplicate := ra
	duplicate.Blocks = append(duplicate.Blocks, ra.Blocks...)
	for _, tc := range []struct {
		name string
		msgs []llm.Message
		ok   bool
	}{
		{"reused IDs in independent batches", []llm.Message{batch, results, one, ra}, true},
		{"orphan result", []llm.Message{ra}, false},
		{"intervening user message", []llm.Message{one, userText("gap"), ra}, false},
		{"mismatched adjacent batch", []llm.Message{one, rb, two, ra}, false},
		{"duplicate result", []llm.Message{one, duplicate}, false},
		{"missing single result", []llm.Message{batch, ra}, false},
		{"same ID hides earlier dangling call", []llm.Message{one, one, ra}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup(t)
			cwd := t.TempDir()
			writeArchive(t, archiveDir(t, cwd), cwd, "batch", turnLine(t, tc.msgs...))
			s := openFixture(t, cwd, "batch")
			view, _, _ := s.ModelHistory()
			if len(s.History) != len(tc.msgs) || tc.ok && len(view) != len(tc.msgs) || !tc.ok && len(view) != 0 {
				t.Fatalf("unexpected raw and playable lengths %d, %d", len(s.History), len(view))
			}
			if ok, _ := s.Recovered(); ok == tc.ok {
				t.Fatalf("unexpected recovery flag %v", ok)
			}
		})
	}
}

func TestOpenSkipsArchiveWithoutIdentityEvenWithMetaSidecar(t *testing.T) {
	setup(t)
	cwd := t.TempDir()
	dir := archiveDir(t, cwd)
	old := writeArchive(t, dir, cwd, "old", turnLine(t, userText("old")))
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(dir, "session-20270101-000000-bad.jsonl")
	original := "not a header\n" + recordLine(t, metaJSON{Type: "meta", ID: "bad", Cwd: cwd}) + "\n" + turnLine(t, userText("unknown identity"))
	if err := os.WriteFile(bad, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeMeta(bad, SessionMeta{ID: "bad", Cwd: cwd, Archive: bad, LastActiveAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	items, err := List(cwd)
	if err != nil || len(items) != 1 || items[0].ID != "old" {
		t.Fatalf("unverified archive must not be listed: %+v, %v", items, err)
	}
	if s, err := OpenByID(cwd, "bad", "p", "m"); s != nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("manual open of unverified archive returned %v, %v", s, err)
	}
	s := openFixture(t, cwd, "")
	if s.Archive() != old || archiveText(t, bad) != original {
		t.Fatal("auto open must skip an unverifiable archive and leave its bytes intact")
	}
}
