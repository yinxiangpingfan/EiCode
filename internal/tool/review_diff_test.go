package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestReviewDiffShowsBothLayersWithoutWriting(t *testing.T) {
	reg, write, git := skillCommitRepo(t)
	write("unrelated.txt", "staged version\n")
	git("add", "--", "unrelated.txt")
	write("unrelated.txt", "worktree version\n")
	write("untracked.txt", "untracked version\n")
	indexPath := filepath.Join(reg.Cwd(), ".git", "index")
	readIndex := func() []byte {
		t.Helper()
		index, err := os.ReadFile(indexPath)
		if err != nil {
			t.Fatal(err)
		}
		return index
	}
	index, head := readIndex(), git("rev-parse", "HEAD")
	tool := ReviewDiffTool(reg)
	if tool.Name != "review_diff" || !tool.ReadOnly || !tool.Plan || tool.Destructive {
		t.Fatalf("unexpected review tool metadata: %+v", tool)
	}
	res := reg.ExecuteTool(context.Background(), tool, json.RawMessage(`{}`))
	staged, unstaged, found := strings.Cut(res.Content, "=== Unstaged")
	if res.IsError || !found || !strings.HasPrefix(staged, "=== Staged") ||
		!strings.Contains(staged, "-first\n+staged version\n") || !strings.Contains(unstaged, "-staged version\n+worktree version\n") ||
		strings.Contains(res.Content, "untracked") {
		t.Fatalf("unexpected tracked diff: %s", res.Content)
	}
	if !bytes.Equal(index, readIndex()) || head != git("rev-parse", "HEAD") {
		t.Fatal("review_diff changed the index or HEAD")
	}
}

func TestReviewDiffUsesLiteralPathsOnUnbornBranch(t *testing.T) {
	reg, write, git := skillCommitRepo(t)
	tree := filepath.Join(reg.Cwd(), "unborn")
	if err := os.Mkdir(tree, 0700); err != nil {
		t.Fatal(err)
	}
	git("init", tree)
	reg.SetCwd(tree)
	file := func(name, text string) { write(filepath.Join("unborn", name), text) }
	file("file[1].txt", "staged literal\n")
	file("file1.txt", "staged other\n")
	file("--output=forbidden", "staged dash\n")
	git("-C", tree, "--literal-pathspecs", "add", "--", "file[1].txt", "file1.txt", "--output=forbidden")
	file("file[1].txt", "unstaged literal\n")
	file("file1.txt", "unstaged other\n")
	res := reg.ExecuteTool(context.Background(), ReviewDiffTool(reg), json.RawMessage(`{"paths":["file[1].txt","--output=forbidden"]}`))
	if res.IsError || !strings.Contains(res.Content, "+staged literal\n") || !strings.Contains(res.Content, "+unstaged literal\n") ||
		!strings.Contains(res.Content, "+staged dash\n") || strings.Contains(res.Content, "other") {
		t.Fatalf("literal path selection failed on unborn branch: %s", res.Content)
	}
	if _, err := os.Stat(filepath.Join(tree, "forbidden")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("path was treated as an option: %v", err)
	}
}

func TestReviewDiffShowsIntentToAddOnlyAsUnstaged(t *testing.T) {
	reg, write, git := skillCommitRepo(t)
	write("intent.txt", "new tracked intent\n")
	git("add", "--intent-to-add", "--", "intent.txt")
	res := reg.ExecuteTool(context.Background(), ReviewDiffTool(reg), json.RawMessage(`{}`))
	staged, unstaged, found := strings.Cut(res.Content, "=== Unstaged")
	if res.IsError || !found || !strings.Contains(staged, "(no changes)") || !strings.Contains(unstaged, "+new tracked intent\n") {
		t.Fatalf("intent-to-add was not confined to the unstaged diff: %s", res.Content)
	}
}

func TestReviewDiffRejectsUnsafeArguments(t *testing.T) {
	tool := ReviewDiffTool(NewRegistry(t.TempDir()))
	for _, raw := range []string{
		`null`, `[]`, `{} {}`, `{"other":true}`, `{"Paths":[]}`, `{"paths":null}`, `{"paths":"x"}`, `{"paths":[null]}`,
		`{"paths":[""]}`, `{"paths":["."]}`, `{"paths":["/outside"]}`, `{"paths":["../outside"]}`,
		`{"paths":["./inside"]}`, `{"paths":["dir/../inside"]}`, `{"paths":["dir//inside"]}`,
		`{"paths":["C:/outside"]}`, `{"paths":["..\\outside"]}`, `{"paths":[":(top,glob)**"]}`,
		`{"paths":["dir/.GIT/config"]}`, `{"paths":["line\nbreak"]}`, `{"paths":["dup","dup"]}`,
	} {
		if err := tool.Validate(json.RawMessage(raw)); err == nil {
			t.Errorf("accepted unsafe arguments: %s", raw)
		}
	}
}

func TestReviewDiffDisablesConfiguredHelpersAndGitEnvironment(t *testing.T) {
	reg, write, git := skillCommitRepo(t)
	write(".gitattributes", "unrelated.txt diff=review-helper filter=review-helper\n")
	const marker = "helper-ran"
	const helper = "printf invoked > " + marker
	git("config", "diff.external", helper)
	git("config", "diff.review-helper.command", helper)
	git("config", "diff.review-helper.textconv", helper)
	git("config", "filter.review-helper.clean", helper)
	git("config", "filter.review-helper.process", helper)
	git("config", "filter.review-helper.required", "true")
	git("config", "core.fsmonitor", helper)
	write("unrelated.txt", "new content with filters configured\n")
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "bogus"))
	t.Setenv("GIT_INDEX_FILE", filepath.Join(t.TempDir(), "bogus"))
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "core.fsmonitor")
	t.Setenv("GIT_CONFIG_VALUE_0", helper)
	res := reg.ExecuteTool(context.Background(), ReviewDiffTool(reg), json.RawMessage(`{}`))
	if _, err := os.Stat(filepath.Join(reg.Cwd(), marker)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a configured helper ran: %v", err)
	}
	if res.IsError || !strings.Contains(res.Content, "+new content with filters configured\n") {
		t.Fatalf("review did not produce an internal diff: %s", res.Content)
	}
}

func TestReviewDiffLimitsOutputAndReportsErrors(t *testing.T) {
	reg, write, git := skillCommitRepo(t)
	write("unrelated.txt", strings.Repeat("\u03c0", MaxResultBytes)+"\n")
	git("add", "--", "unrelated.txt")
	write("unrelated.txt", strings.Repeat("\u03c3", MaxResultBytes)+"\n")
	reg.SetSpillDir(t.TempDir())
	tool := ReviewDiffTool(reg)
	res := reg.ExecuteTool(context.Background(), tool, json.RawMessage(`{}`))
	if res.IsError || res.Spill != "" || len(res.Content) > MaxResultBytes || !utf8.ValidString(res.Content) ||
		strings.Count(res.Content, "[Diff truncated;") != 2 || !strings.Contains(res.Content, "=== Unstaged") {
		t.Fatalf("expected both diff layers, truncated without spilling: error=%t, spill=%q, bytes=%d", res.IsError, res.Spill, len(res.Content))
	}
	reg.SetCwd(t.TempDir())
	if res := reg.ExecuteTool(context.Background(), tool, json.RawMessage(`{}`)); !res.IsError {
		t.Fatal("outside a Git worktree should be an error")
	}
}
