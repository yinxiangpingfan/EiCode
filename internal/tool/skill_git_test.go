package tool

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSkillCommitRequiresApprovalAndPreservesUnrelatedIndex(t *testing.T) {
	reg, write, git := skillCommitRepo(t)
	write("selected.txt", "new\n")
	write("unrelated.txt", "staged\n")
	git("add", "--", "unrelated.txt")
	args := json.RawMessage(`{"action":"commit","message":"Save selection","paths":["selected.txt"]}`)
	initial := git("rev-parse", "HEAD")
	staged := git("diff", "--cached", "--name-only")
	tool := SkillCommitTool(reg)
	deny := WithSkillConfirm(context.Background(), func(_ context.Context, summary, reason string) bool {
		if !strings.Contains(summary, "selected.txt") || !strings.Contains(summary, "Save selection") || reason == "" {
			t.Fatalf("incomplete prompt: %q (%q)", summary, reason)
		}
		return false
	})
	if res := reg.ExecuteTool(deny, tool, args); !res.IsError || git("rev-parse", "HEAD") != initial || git("diff", "--cached", "--name-only") != staged {
		t.Fatalf("refusal left side effects: %+v", res)
	}
	allow := WithSkillConfirm(context.Background(), func(context.Context, string, string) bool { return true })
	if res := reg.ExecuteTool(allow, tool, args); res.IsError {
		t.Fatalf("commit failed: %s", res.Content)
	}
	if got := git("show", "--format=", "--name-only"); got != "selected.txt" || git("diff", "--cached", "--name-only") != staged {
		t.Fatalf("wrong selected files or unrelated index was changed: %q", got)
	}
}

func TestSkillCommitRejectsFilesChangedDuringApproval(t *testing.T) {
	reg, write, git := skillCommitRepo(t)
	write("selected.txt", "new\n")
	initial := git("rev-parse", "HEAD")
	ctx := WithSkillConfirm(context.Background(), func(context.Context, string, string) bool {
		write("selected.txt", "changed\n")
		return true
	})
	res := reg.ExecuteTool(ctx, SkillCommitTool(reg), json.RawMessage(`{"action":"commit","message":"Save selection","paths":["selected.txt"]}`))
	if !res.IsError || !strings.Contains(res.Content, "changed while awaiting confirmation") || git("rev-parse", "HEAD") != initial {
		t.Fatalf("drift was not rejected: %+v", res)
	}
}

func skillCommitRepo(t *testing.T) (*Registry, func(string, string), func(...string) string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	root := t.TempDir()
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(root, "no-global-config"))
	git := func(args ...string) string {
		t.Helper()
		out, err := skillGit(context.Background(), root, args...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out)
	}
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, path), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git("init")
	git("config", "user.name", "Test")
	git("config", "user.email", "test@example.invalid")
	write("unrelated.txt", "first\n")
	git("add", "--", "unrelated.txt")
	git("commit", "--no-gpg-sign", "-m", "Initial")
	return NewRegistry(root), write, git
}
