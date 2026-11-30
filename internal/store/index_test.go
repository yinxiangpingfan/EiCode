package store

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"eicode/internal/llm"
)

// AppendTurn 后写 sidecar:标题取首条用户消息,消息数与最后活跃时间更新。
func TestMetaWrittenAfterTurn(t *testing.T) {
	setup(t)
	s := openFixture(t, t.TempDir(), "")
	if err := s.AppendTurn(Turn{TS: time.Now(), Messages: []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "帮我加个函数\n第二行"}}},
		{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "好的"}}},
	}}); err != nil {
		t.Fatal(err)
	}
	m := readMeta(s.path)
	if m == nil {
		t.Fatal("应写 sidecar")
	}
	if m.Title != "帮我加个函数" || m.TitleSource != TitleFirstInput {
		t.Fatalf("标题应取首行: %+v", m)
	}
	if m.MessageCount != 2 || m.LastActiveAt.IsZero() || m.Archive != s.path {
		t.Fatalf("sidecar 字段: %+v", m)
	}
}

// A real worktree shares sessions across subdirectories and supports missing indexes.
func TestListReadsMetaAndFallsBack(t *testing.T) {
	root := setup(t)
	repo := t.TempDir()
	initFixtureWorktree(t, repo)
	sub, startup := filepath.Join(repo, "legacy"), filepath.Join(repo, "here")
	makeDir(t, sub)
	makeDir(t, startup)
	s := openFixture(t, repo, "")
	if err := s.AppendTurn(Turn{TS: time.Now(), User: "newer"}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	oldDir := filepath.Join(root, "projects", encodeCwd(sub))
	old := writeArchive(t, oldDir, sub, "old", turnLine(t, userText("older first")), turnLine(t, userText("older second")))
	past := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	// Even contained paths can belong to an independent nested worktree.
	nested := filepath.Join(repo, "nested")
	initFixtureWorktree(t, nested)
	other := openFixture(t, nested, "")
	if err := other.AppendTurn(Turn{User: "other worktree"}); err != nil {
		t.Fatal(err)
	}
	other.Close()

	items, err := List(startup)
	if err != nil || len(items) != 2 {
		t.Fatalf("want two archives from same worktree: %+v, %v", items, err)
	}
	if items[0].ID != s.ID || items[0].Title != "newer" || !items[0].HasMeta {
		t.Fatalf("recent archive should use its sidecar: %+v", items[0])
	}
	older := items[1]
	if older.HasMeta || older.Title != "older first" || older.MessageCount == 0 || older.ID != "old" || older.Cwd != sub || older.Archive != old {
		t.Fatalf("legacy archive should derive its identity and title from the JSONL: %+v", older)
	}
	if !older.LastActiveAt.Before(items[0].LastActiveAt) {
		t.Fatalf("want descending activity: %+v vs %+v", older.LastActiveAt, items[0].LastActiveAt)
	}
	if _, err := OpenByID(startup, other.ID, "p", "m"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("different worktree should not be resumable: %v", err)
	}

	legacy := openFixture(t, startup, "old")
	assertModelTexts(t, legacy, "older first", "older second")
	if legacy.Cwd != startup || legacy.Archive() != old {
		t.Fatalf("want startup cwd and original archive, got %q and %q", legacy.Cwd, legacy.Archive())
	}
	if err := legacy.AppendTurn(Turn{User: "recently resumed"}); err != nil {
		t.Fatal(err)
	}
	legacy.Close()
	if meta := readMeta(old); meta == nil || meta.Cwd != sub {
		t.Fatalf("recreated sidecar should record the archive cwd: %+v", meta)
	}
	if err := os.Remove(metaPath(old)); err != nil {
		t.Fatal(err)
	}
	legacy = openFixture(t, startup, "")
	if legacy.ID != "old" || legacy.Cwd != startup || legacy.Archive() != old {
		t.Fatalf("automatic open did not choose the most recently used legacy archive: %q, %q, %q", legacy.ID, legacy.Cwd, legacy.Archive())
	}
	assertModelTexts(t, legacy, "older first", "older second", "recently resumed")
	if err := legacy.NewDraft(legacy.Provider, legacy.Model); err != nil {
		t.Fatal(err)
	}
	if legacy.ID == "old" || legacy.Cwd != startup || legacy.Archive() != "" {
		t.Fatalf("expected a draft in the startup cwd: %s, %q, %q", legacy.ID, legacy.Cwd, legacy.Archive())
	}
	if err := legacy.AppendTurn(Turn{User: "first in new session"}); err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(legacy.Archive()) != archiveDir(t, repo) {
		t.Fatalf("new archive must use the worktree's directory: %q", legacy.Archive())
	}
}

func makeDir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

func initFixtureWorktree(t *testing.T, cwd string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is needed to resolve fixture worktrees")
	}
	gitDir := filepath.Join(cwd, ".git")
	makeDir(t, filepath.Join(gitDir, "refs"))
	makeDir(t, filepath.Join(gitDir, "objects"))
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// 手工改名作为可回放记录追加,重建 meta 不丢;后台摘要不覆盖手工标题,也不覆盖更新的会话。
func TestRenameAndSummaryGuards(t *testing.T) {
	setup(t)
	cwd := t.TempDir()
	s := openFixture(t, cwd, "")
	s.AppendTurn(Turn{TS: time.Now(), Messages: []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "hi"}}}}})
	if err := s.Rename("我的标题"); err != nil {
		t.Fatal(err)
	}
	m := readMeta(s.path)
	if m.Title != "我的标题" || m.TitleSource != TitleCustom {
		t.Fatalf("改名应写 sidecar: %+v", m)
	}
	// 模拟 sidecar 丢失:重建后仍从 JSONL 的 rename 记录恢复手工标题
	if err := os.Remove(metaPath(s.path)); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = openFixture(t, cwd, s.ID)
	s.AppendTurn(Turn{TS: time.Now(), Messages: []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "again"}}}}})
	m2 := readMeta(s.path)
	if m2 == nil || m2.Title != "我的标题" || m2.TitleSource != TitleCustom {
		t.Fatalf("重建 meta 应保留手工标题: %+v", m2)
	}
	// 后台摘要:不覆盖手工标题;过期的 turns 不写
	if err := UpdateSummary(s.path, "AI 标题", "语义摘要", 1); err != nil {
		t.Fatal(err)
	}
	m3 := readMeta(s.path)
	if m3.Title != "我的标题" || m3.Summary != "语义摘要" {
		t.Fatalf("摘要不应覆盖手工标题: %+v", m3)
	}
	for _, position := range []int{0, 1} {
		if err := UpdateSummary(s.path, "AI 标题 2", "过期摘要", position); err != nil {
			t.Fatal(err)
		}
		if readMeta(s.path).Summary != "语义摘要" {
			t.Fatalf("归档位置 %d 的摘要不应覆盖现行结果", position)
		}
	}
	// 非手工标题时后台可改标题
	if err := UpdateSummary(s.path, "AI 标题 3", "更新摘要", 5); err != nil {
		t.Fatal(err)
	}
	if readMeta(s.path).Summary != "更新摘要" {
		t.Fatal("更新摘要应写入")
	}
}

func TestAppendTurnPreservesGeneratedMeta(t *testing.T) {
	setup(t)
	s := openFixture(t, t.TempDir(), "")
	if err := s.AppendTurn(Turn{User: "first"}); err != nil {
		t.Fatal(err)
	}
	if err := UpdateSummary(s.Archive(), "generated title", "background summary", 1); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendTurn(Turn{User: "next"}); err != nil {
		t.Fatal(err)
	}
	m := readMeta(s.Archive())
	if m == nil || m.Title != "generated title" || m.TitleSource != TitleGenerated || m.Summary != "background summary" || m.MessageCount != 2 {
		t.Fatalf("append reset generated metadata: %+v", m)
	}
}

func TestStandaloneArchiveAppendsRefreshMeta(t *testing.T) {
	env := userText("environment snapshot")
	env.Origin = llm.OriginEnv
	for _, tc := range []struct {
		name   string
		append func(*Session) error
		count  int
	}{
		{"compact", func(s *Session) error {
			return s.AppendCompact(Compact{Trigger: "manual", KeptFrom: 1, Messages: []llm.Message{userText("checkpoint")}})
		}, 1},
		{"env", func(s *Session) error { return s.AppendEnv(env) }, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup(t)
			cwd := t.TempDir()
			s := openFixture(t, cwd, "")
			if err := s.AppendTurn(Turn{User: "first"}); err != nil {
				t.Fatal(err)
			}
			path := s.Archive()
			if err := UpdateSummary(path, "generated title", "background summary", 1); err != nil {
				t.Fatal(err)
			}
			if err := tc.append(s); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			m := readMeta(path)
			if m == nil || m.ArchiveSize != info.Size() || !m.ArchiveMtime.Equal(info.ModTime()) ||
				m.MessageCount != tc.count || m.TurnCount != 1 || m.TitleSource != TitleGenerated ||
				m.Title != "generated title" || m.Summary != "background summary" || m.SummaryTurns != 1 {
				t.Fatalf("want refreshed archive stamp and preserved generated metadata: %+v", m)
			}
			items, err := List(cwd)
			if err != nil || len(items) != 1 || !items[0].HasMeta || items[0].Title != m.Title || items[0].Summary != m.Summary {
				t.Fatalf("list did not use the refreshed sidecar: %+v, %v", items, err)
			}
		})
	}
}

// OpenByID 按 ID 打开列表里的会话;不存在返回 ErrNotExist。
func TestOpenByID(t *testing.T) {
	setup(t)
	cwd := t.TempDir()
	s := openFixture(t, cwd, "")
	s.AppendTurn(Turn{TS: time.Now(), Messages: []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "x"}}}}})
	id := s.ID
	s.Close()
	got, err := OpenByID(cwd, id, "p", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer got.Close()
	if got.ID != id || len(got.History) != 1 {
		t.Fatalf("应打开指定会话: %+v", got)
	}
	if _, err := OpenByID(cwd, "nope", "p", "m"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("不存在应返回 ErrNotExist: %v", err)
	}
}

func TestArchiveMembershipDoesNotTrustDirectoryEncoding(t *testing.T) {
	for _, tc := range []struct {
		name    string
		want    string
		foreign string
		collide bool
	}{
		{"same-prefix sibling", "repo", "repo-sibling", false},
		{"colliding directory", "repo-sub", filepath.Join("repo", "sub"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup(t)
			base := t.TempDir()
			want, foreign := filepath.Join(base, tc.want), filepath.Join(base, tc.foreign)
			makeDir(t, want)
			makeDir(t, foreign)
			if tc.collide != (archiveDir(t, want) == archiveDir(t, foreign)) {
				t.Fatal("fixture archive directory encoding did not match test case")
			}
			other := openFixture(t, foreign, "")
			if err := other.AppendTurn(Turn{User: "foreign text"}); err != nil {
				t.Fatal(err)
			}
			other.Close()
			// A stale or misplaced sidecar cannot supply identity for the JSONL.
			m := readMeta(other.Archive())
			m.Cwd = want
			if err := writeMeta(other.Archive(), *m); err != nil {
				t.Fatal(err)
			}
			items, err := List(want)
			if err != nil || len(items) != 0 {
				t.Fatalf("foreign archive in list: %+v, %v", items, err)
			}
			if got, err := OpenByID(want, other.ID, "p", "m"); got != nil || !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("attempted manual open of foreign archive returned %v, %v", got, err)
			}
			original := archiveText(t, other.Archive())
			local := openFixture(t, want, "")
			assertModelTexts(t, local)
			if local.Archive() == other.Archive() || local.Cwd != want || archiveText(t, other.Archive()) != original {
				t.Fatal("startup touched the foreign archive or changed the cwd")
			}
			if err := local.AppendTurn(Turn{User: "local text"}); err != nil {
				t.Fatal(err)
			}
			local.Close()
			// The foreign archive can be newer in the exact same directory.
			future := time.Now().Add(time.Hour)
			if err := os.Chtimes(other.Archive(), future, future); err != nil {
				t.Fatal(err)
			}
			resumed := openFixture(t, want, "")
			assertModelTexts(t, resumed, "local text")
			if resumed.ID != local.ID || resumed.Archive() != local.Archive() {
				t.Fatal("automatic open did not choose its own archive")
			}
			items, err = List(want)
			if err != nil || len(items) != 1 || items[0].ID != local.ID {
				t.Fatalf("list should contain only its own archive: %+v, %v", items, err)
			}
		})
	}
}

func TestArchiveMembershipUsesCanonicalDirectory(t *testing.T) {
	root := setup(t)
	cwd := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(cwd, alias); err != nil {
		t.Skipf("directory symlink unavailable: %v", err)
	}
	p := writeArchive(t, filepath.Join(root, "projects", encodeCwd(alias)), alias, "alias", turnLine(t, userText("legacy text")))
	s := openFixture(t, cwd, "alias")
	assertModelTexts(t, s, "legacy text")
	if s.Archive() != p || s.Cwd != cwd {
		t.Fatalf("want same legacy archive and startup cwd, got %q and %q", s.Archive(), s.Cwd)
	}
}

func TestNewArchiveKeepsIdentityWhenStartupSymlinkChanges(t *testing.T) {
	setup(t)
	original, replacement := t.TempDir(), t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(original, alias); err != nil {
		t.Skipf("directory symlink unavailable: %v", err)
	}
	s := openFixture(t, alias, "")
	if err := s.AppendTurn(Turn{User: "original project"}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(replacement, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenByID(alias, s.ID, "p", "m"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("archive followed a changed cwd alias: %v", err)
	}
	assertModelTexts(t, openFixture(t, original, s.ID), "original project")
}
