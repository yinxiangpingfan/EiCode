package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"eicode/internal/compact"
	"eicode/internal/llm"
)

func TestOpenWithoutHistoryDoesNotCreateArchive(t *testing.T) {
	setup(t)
	cwd := t.TempDir()
	s := openFixture(t, cwd, "")
	if path := s.Archive(); path != "" {
		t.Fatalf("opening without history created %q", path)
	}
	if err := s.Rename("draft title"); err != nil {
		t.Fatal(err)
	}
	env := userText("draft environment")
	env.Origin = llm.OriginEnv
	if err := s.AppendEnv(env); err != nil {
		t.Fatal(err)
	}
	if path := s.Archive(); path != "" {
		t.Fatalf("preparing a draft created %q", path)
	}
	if err := s.AppendTurn(Turn{User: "first prompt"}); err != nil {
		t.Fatal(err)
	}
	if m := readMeta(s.Archive()); m == nil || m.Title != "draft title" || m.TitleSource != TitleCustom {
		t.Fatalf("first turn did not save the draft title: %+v", m)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	restored := openFixture(t, cwd, "")
	if s.ID != restored.ID || restored.customTitle != "draft title" {
		t.Fatalf("first turn did not preserve the draft identity and title: %q, %q", restored.ID, restored.customTitle)
	}
	assertModelTexts(t, restored, "draft environment", "first prompt")
}

func TestEmptyArchivesNotListedOrRestored(t *testing.T) {
	setup(t)
	cwd := t.TempDir()
	dir := archiveDir(t, cwd)
	previous := writeArchive(t, dir, cwd, "previous", recordLine(t, turnJSON{Type: "turn", User: "saved question", End: "canceled"}))
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(previous, past, past); err != nil {
		t.Fatal(err)
	}
	empty := writeArchive(t, dir, cwd, "empty",
		recordLine(t, envJSON{Type: "env", Message: msgJSON{Role: "user", Origin: llm.OriginEnv}}),
		recordLine(t, renameJSON{Type: "rename", Title: "empty title"}))
	if err := writeMeta(empty, SessionMeta{ID: "empty", Cwd: cwd, Archive: empty, Title: "empty title", TitleSource: TitleCustom, MessageCount: 1}); err != nil {
		t.Fatal(err)
	}
	appendArchive(t, empty, turnLine(t, userText("unfinished first prompt"))) // no record terminator
	before := archiveText(t, empty)
	items, err := List(cwd)
	if err != nil || len(items) != 1 || items[0].ID != "previous" {
		t.Fatalf("expected only the saved turn: %+v, %v", items, err)
	}
	if s := openFixture(t, cwd, ""); s.Archive() != previous {
		t.Fatalf("startup did not resume the latest nonempty archive: %q", s.Archive())
	}
	if _, err := OpenByID(cwd, "empty", "p", "m"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty archive must not be resumable by ID: %v", err)
	}
	if archiveText(t, empty) != before {
		t.Fatal("filtering modified the legacy empty archive")
	}
}

func TestLargeUnindexedFirstTurnRemainsVisible(t *testing.T) {
	setup(t)
	cwd := t.TempDir()
	large := strings.Repeat("a", indexPreviewLimit+1)
	writeArchive(t, archiveDir(t, cwd), cwd, "large", turnLine(t, userText(large)))
	items, err := List(cwd)
	if err != nil || len(items) != 1 || items[0].ID != "large" {
		t.Fatalf("bounded index scan hid a potentially nonempty archive: %+v, %v", items, err)
	}
	assertModelTexts(t, openFixture(t, cwd, ""), large)
}

func TestDraftArchiveFailureKeepsTurnsInMemory(t *testing.T) {
	root := setup(t)
	cwd := t.TempDir()
	s := openFixture(t, cwd, "")
	projects := filepath.Join(root, "projects")
	if err := os.WriteFile(projects, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.StartFirstPrompt("kept in memory"); err == nil {
		t.Fatal("expected an archive error when the project directory cannot be created")
	}
	if err := os.Remove(projects); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendTurn(Turn{User: "kept in memory", CompletesFirstPrompt: true}); err == nil {
		t.Fatal("the failed archive must not be retried mid-session")
	}
	if s.Archive() != "" || s.ArchivedTurns() != 0 {
		t.Fatalf("failed draft unexpectedly recorded to disk: %q", s.Archive())
	}
	assertModelTexts(t, s, "kept in memory")
}

func TestSavedFirstPromptSurvivesAnUnfinishedTurn(t *testing.T) {
	setup(t)
	cwd := t.TempDir()
	s := openFixture(t, cwd, "")
	const prompt = "first question\n第二行"
	if err := s.StartFirstPrompt(prompt); err != nil {
		t.Fatal(err)
	}
	if !s.HasUnfinishedFirstPrompt() || s.ArchivedTurns() != 0 {
		t.Fatal("accepting a prompt must not count a finished turn")
	}
	assertModelTexts(t, s, prompt)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	restored := openFixture(t, cwd, "")
	if restored.ID != s.ID || !restored.HasUnfinishedFirstPrompt() || restored.ArchivedTurns() != 0 {
		t.Fatal("failed to resume the unfinished first prompt")
	}
	assertModelTexts(t, restored, prompt)
	// A later turn with identical text is an independent submission.
	if err := restored.AppendTurn(Turn{User: prompt}); err != nil {
		t.Fatal(err)
	}
	if err := restored.Close(); err != nil {
		t.Fatal(err)
	}
	restored = openFixture(t, cwd, "")
	assertModelTexts(t, restored, prompt, prompt)
	if restored.HasUnfinishedFirstPrompt() || restored.ArchivedTurns() != 1 {
		t.Fatal("the follow-up should be the only finished turn")
	}
}

func TestCompletedFirstPromptPreservesHistoryAndToolPositions(t *testing.T) {
	setup(t)
	cwd := t.TempDir()
	s := openFixture(t, cwd, "")
	env := userText("snapshot")
	env.Origin = llm.OriginEnv
	if err := s.AppendEnv(env); err != nil {
		t.Fatal(err)
	}
	if err := s.StartFirstPrompt("first question"); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendTurn(Turn{
		User: "first question", CompletesFirstPrompt: true,
		Messages:    []llm.Message{userText("first question"), toolCall("read"), toolResult("read")},
		L1Decisions: []compact.L1Decision{{Key: "v1:3:0", Preview: []byte("frozen preview")}},
	}); err != nil {
		t.Fatal(err)
	}
	assertHistory := func(s *Session) {
		t.Helper()
		assertModelTexts(t, s, "snapshot", "first question", "", "")
		if decisions := s.L1Decisions(); len(decisions) != 1 || decisions[0].Key != "v1:3:0" {
			t.Fatalf("tool result shifted after completing first turn: %+v", decisions)
		}
		if s.HasUnfinishedFirstPrompt() || s.ArchivedTurns() != 1 {
			t.Fatal("expected one finished turn")
		}
	}
	assertHistory(s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	assertHistory(openFixture(t, cwd, ""))
}
