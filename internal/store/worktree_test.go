package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSessionWorktreePersistenceReplayAndNewDraft(t *testing.T) {
	oldRoot := rootOverride
	rootOverride = t.TempDir()
	t.Cleanup(func() { rootOverride = oldRoot })

	mainDir := t.TempDir()
	wtPath := filepath.Join(mainDir, ".eicode", "worktrees", "feat-a")

	// 1. 草稿态先进入 Worktree：不提前建档，但内存已记录
	s, err := Open(mainDir, "fake", "m1")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if err := s.AppendWorktree(WorktreeRecord{
		Action:         "enter",
		Name:           "feat-a",
		Branch:         "eicode/feat-a",
		Path:           wtPath,
		OriginalBranch: "main",
		BaseCommit:     "abc123",
	}); err != nil {
		t.Fatalf("AppendWorktree(enter draft): %v", err)
	}
	if !s.IsDraft() {
		t.Fatalf("draft should not be archived merely by AppendWorktree")
	}
	if aw := s.ActiveWorktree(); aw == nil || aw.Name != "feat-a" || aw.Branch != "eicode/feat-a" {
		t.Fatalf("ActiveWorktree(draft) = %+v", aw)
	}

	// 首轮落盘时自动把 worktree: enter 写入 JSONL 且 meta.cwd 保持主仓库
	if err := s.AppendTurn(Turn{TS: time.Now(), User: "hi"}); err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}
	archivePath := s.Archive()
	if archivePath == "" {
		t.Fatalf("expected archive created")
	}
	raw, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if !strings.Contains(lines[0], `"type":"meta"`) || strings.Contains(lines[0], "feat-a") {
		t.Fatalf("meta line should stay anchored on main repo: %s", lines[0])
	}
	if !strings.Contains(string(raw), `"type":"worktree"`) || !strings.Contains(string(raw), `"action":"enter"`) {
		t.Fatalf("archive missing worktree enter record:\n%s", string(raw))
	}

	// 关闭并重开：回放恢复 ActiveWorktree
	id := s.ID
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenByID(mainDir, id, "fake", "m1")
	if err != nil {
		t.Fatalf("OpenByID: %v", err)
	}
	defer reopened.Close()
	if aw := reopened.ActiveWorktree(); aw == nil || aw.Name != "feat-a" || aw.Path != wtPath || aw.BaseCommit != "abc123" {
		t.Fatalf("replayed ActiveWorktree = %+v", aw)
	}

	// /new 创建新草稿应继承当前活跃 Worktree
	if err := reopened.NewDraft("fake", "m2"); err != nil {
		t.Fatalf("NewDraft: %v", err)
	}
	if aw := reopened.ActiveWorktree(); aw == nil || aw.Name != "feat-a" {
		t.Fatalf("NewDraft should preserve active worktree, got %+v", aw)
	}

	// 重新打开旧会话并写入 exit，再次重开应为 nil
	reopened.Close()
	s2, err := OpenByID(mainDir, id, "fake", "m1")
	if err != nil {
		t.Fatalf("OpenByID #2: %v", err)
	}
	if err := s2.AppendWorktree(WorktreeRecord{
		Action:  "exit",
		Name:    "feat-a",
		Branch:  "eicode/feat-a",
		Path:    wtPath,
		Cleanup: "removed",
	}); err != nil {
		t.Fatalf("AppendWorktree(exit): %v", err)
	}
	if s2.ActiveWorktree() != nil {
		t.Fatalf("ActiveWorktree after exit should be nil")
	}
	s2.Close()

	s3, err := OpenByID(mainDir, id, "fake", "m1")
	if err != nil {
		t.Fatalf("OpenByID #3: %v", err)
	}
	defer s3.Close()
	if s3.ActiveWorktree() != nil {
		t.Fatalf("replayed ActiveWorktree after exit should be nil, got %+v", s3.ActiveWorktree())
	}
}
