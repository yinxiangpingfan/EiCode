package store

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"eicode/internal/llm"
)

func TestDraftIndexRejectsTruncationWithSameMtime(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start func(*Session) error
		turns int
	}{
		{"pending prompt", func(s *Session) error { return s.StartFirstPrompt("first question") }, 0},
		{"saved turn", func(s *Session) error { return s.AppendTurn(Turn{User: "first question"}) }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup(t)
			cwd := t.TempDir()
			s := openFixture(t, cwd, "")
			if err := tc.start(s); err != nil {
				t.Fatal(err)
			}
			path := s.Archive()
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			m := readMeta(path)
			if m == nil || m.TurnCount != tc.turns || m.HasFirstPrompt != (tc.turns == 0) || m.Title != "first question" ||
				m.MessageCount != 1 || m.ArchiveSize != info.Size() || !m.ArchiveMtime.Equal(info.ModTime()) {
				t.Fatalf("unexpected index after save: %+v", m)
			}
			// Normalize the time before stamping the sidecar so Chtimes can reproduce it exactly.
			mtime := info.ModTime().Truncate(time.Second).Add(-time.Hour)
			if err := os.Chtimes(path, mtime, mtime); err != nil {
				t.Fatal(err)
			}
			s.mu.Lock()
			err = s.writeMetaLocked()
			s.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			header, _, _ := strings.Cut(archiveText(t, path), "\n")
			if err := os.WriteFile(path, []byte(header+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, mtime, mtime); err != nil {
				t.Fatal(err)
			}
			info, err = os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			m = readMeta(path)
			if m == nil || !m.ArchiveMtime.Equal(info.ModTime()) || m.ArchiveSize <= info.Size() {
				t.Fatalf("fixture must have matching mtime and a stale size: %+v, %v", m, info)
			}
			if items, err := List(cwd); err != nil || len(items) != 0 {
				t.Fatalf("header-only restore should not be listed: %+v, %v", items, err)
			}
			if got, err := OpenByID(cwd, s.ID, "p", "m"); got != nil || !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("header-only restore should not open by ID: %v, %v", got, err)
			}
			if got := openFixture(t, cwd, ""); got.Archive() != "" {
				t.Fatalf("header-only restore should not open automatically: %q", got.Archive())
			}
		})
	}
}

func TestDraftIndexUnindexedTitles(t *testing.T) {
	const prompt = `{"type":"first_prompt","user":"first question\nsecond line"}`
	staged := recordLine(t, renameJSON{Type: "rename", Title: "draft title"})
	latest := recordLine(t, renameJSON{Type: "rename", Title: "latest title"})
	reminder := userText("not the title")
	reminder.Origin = llm.OriginReminder
	turn := turnLine(t, reminder, userText("first regular turn"))
	completed := `{"type":"turn","user":"first question\nsecond line","blocks":[{"kind":"text","text":"answer"}],"completes_first_prompt":true}`
	for _, tc := range []struct {
		name  string
		lines []string
		tail  string
		title string
		count int
	}{
		{name: "rename before prompt", lines: []string{staged, prompt}, title: "draft title", count: 1},
		{name: "rename before turn", lines: []string{staged, turn}, title: "draft title", count: 2},
		{name: "latest committed rename", lines: []string{staged, prompt, latest}, tail: staged, title: "latest title", count: 1},
		{name: "prompt title", lines: []string{prompt}, title: "first question", count: 1},
		{name: "real user turn title", lines: []string{turn}, title: "first regular turn", count: 2},
		{name: "completed prompt counted once", lines: []string{prompt, completed}, title: "first question", count: 2},
		{name: "unmatched prompt counted separately", lines: []string{prompt, `{"type":"turn","user":"other","completes_first_prompt":true}`}, title: "first question", count: 2},
		{name: "uncommitted prompt not listed", lines: []string{staged}, tail: prompt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup(t)
			cwd := t.TempDir()
			p := writeArchive(t, archiveDir(t, cwd), cwd, "unindexed", tc.lines...)
			if tc.tail != "" {
				appendArchive(t, p, tc.tail)
			}
			items, err := List(cwd)
			if err != nil {
				t.Fatal(err)
			}
			if tc.count == 0 {
				if len(items) != 0 {
					t.Fatalf("uncommitted prompt should not be listed: %+v", items)
				}
				return
			}
			if len(items) != 1 || items[0].HasMeta || items[0].Title != tc.title || items[0].MessageCount != tc.count {
				t.Fatalf("want unindexed title %q and count %d, got %+v", tc.title, tc.count, items)
			}
		})
	}
}

func TestDraftIndexLegacyMetaOnlySuppliesPresentation(t *testing.T) {
	setup(t)
	cwd := t.TempDir()
	dir := archiveDir(t, cwd)
	nonempty := writeArchive(t, dir, cwd, "nonempty", turnLine(t, userText("first question")))
	empty := writeArchive(t, dir, cwd, "empty")
	for id, path := range map[string]string{"nonempty": nonempty, "empty": empty} {
		m := SessionMeta{ID: id, Cwd: cwd, Archive: path, Title: "generated title", TitleSource: TitleGenerated,
			Summary: "saved summary", MessageCount: 2, TurnCount: 1, LastActiveAt: time.Now()}
		if err := writeMeta(path, m); err != nil {
			t.Fatal(err)
		}
	}
	items, err := List(cwd)
	if err != nil || len(items) != 1 || items[0].ID != "nonempty" || !items[0].HasMeta ||
		items[0].Title != "generated title" || items[0].Summary != "saved summary" || items[0].MessageCount != 2 {
		t.Fatalf("only a nonempty archive should use legacy presentation: %+v, %v", items, err)
	}
}

func TestDraftIndexFallbackRenameRespectsScanCompleteness(t *testing.T) {
	const oldTitle, newTitle = "older rename", "latest rename"
	latest := recordLine(t, renameJSON{Type: "rename", Title: newTitle}) + "\n"
	for _, tc := range []struct {
		name             string
		size             int
		stale            bool
		renameAfterIndex bool
		source           string
		cached           string
		want             string
	}{
		{"partial legacy custom", indexPreviewLimit + len(latest), false, false, TitleCustom, newTitle, newTitle},
		{"partial stale custom", indexPreviewLimit + len(latest), true, false, TitleCustom, newTitle, newTitle},
		{"partial rename after stale custom index", indexPreviewLimit, true, true, TitleCustom, oldTitle, newTitle},
		{"partial legacy generated", indexPreviewLimit + len(latest), false, false, TitleGenerated, "generated title", oldTitle},
		{"complete legacy custom", 0, false, false, TitleCustom, oldTitle, newTitle},
		{"complete at limit", indexPreviewLimit, false, false, TitleCustom, oldTitle, newTitle},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup(t)
			cwd := t.TempDir()
			path := writeArchive(t, archiveDir(t, cwd), cwd, "renamed", recordLine(t, renameJSON{Type: "rename", Title: oldTitle}),
				turnLine(t, userText("first question")))
			if tc.size > 0 {
				pad := tc.size - len(archiveText(t, path)) - len(latest)
				appendArchive(t, path, strings.Repeat(" ", pad-1)+"\n")
			}
			if !tc.renameAfterIndex {
				appendArchive(t, path, latest)
			}
			m := SessionMeta{ID: "renamed", Cwd: cwd, Title: tc.cached, TitleSource: tc.source,
				Summary: "cached summary", MessageCount: 1, TurnCount: 1}
			wantSummary := m.Summary
			if tc.stale {
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				m.ArchiveSize, m.ArchiveMtime = info.Size(), info.ModTime()
				wantSummary = ""
			}
			if tc.renameAfterIndex {
				appendArchive(t, path, latest)
			}
			if tc.stale {
				appendArchive(t, path, "\n")
			}
			if err := writeMeta(path, m); err != nil {
				t.Fatal(err)
			}
			items, err := List(cwd)
			if err != nil || len(items) != 1 || items[0].Title != tc.want || items[0].HasMeta != !tc.stale ||
				items[0].Summary != wantSummary || items[0].MessageCount != 1 {
				t.Fatalf("want title %q with unchanged cache eligibility: %+v, %v", tc.want, items, err)
			}
		})
	}
}

func TestDraftIndexFallsBackOnMtimeMismatch(t *testing.T) {
	setup(t)
	cwd := t.TempDir()
	s := openFixture(t, cwd, "")
	if err := s.StartFirstPrompt("first question"); err != nil {
		t.Fatal(err)
	}
	p := s.Archive()
	m := readMeta(p)
	if m == nil {
		t.Fatal("missing sidecar")
	}
	// A timestamp change within the same second still invalidates the sidecar.
	mtime := m.ArchiveMtime.Truncate(time.Second).Add(123456 * time.Microsecond)
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	m.ArchiveMtime = mtime.Add(time.Microsecond)
	m.Title = "stale title"
	if err := writeMeta(p, *m); err != nil {
		t.Fatal(err)
	}
	items, err := List(cwd)
	if err != nil || len(items) != 1 || items[0].HasMeta || items[0].Title != "first question" {
		t.Fatalf("want title from archive despite stale index: %+v, %v", items, err)
	}
}
