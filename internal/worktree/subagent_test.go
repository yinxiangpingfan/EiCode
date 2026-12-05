package worktree

import (
	"context"
	"errors"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNewTaskWorktreeCopiesLinkedParentsTrackedChanges(t *testing.T) {
	repo := initTestRepo(t)
	parent := filepath.Join(t.TempDir(), "linked parent")
	runGit(t, repo, "worktree", "add", "-b", "parent", parent)
	writeFile(t, filepath.Join(parent, "dir/child.txt"), "parent commit\n", 0o644)
	writeFile(t, filepath.Join(parent, "binary.dat"), "\x00base\x00", 0o644)
	writeFile(t, filepath.Join(parent, "delete-me"), "staged deletion\n", 0o644)
	writeFile(t, filepath.Join(parent, "also-delete-me"), "unstaged deletion\n", 0o644)
	writeFile(t, filepath.Join(parent, ".gitattributes"), "README.md diff=tasktest\n", 0o644)
	runGit(t, parent, "add", ".")
	runGit(t, parent, "commit", "-m", "linked parent baseline")
	base := runGit(t, parent, "rev-parse", "HEAD")

	writeFile(t, filepath.Join(parent, "README.md"), "staged with spaces  \n", 0o644)
	writeFile(t, filepath.Join(parent, "binary.dat"), "\x00staged\x00", 0o644)
	writeFile(t, filepath.Join(parent, "new-file"), "new index entry\n", 0o644)
	runGit(t, parent, "add", "README.md", "binary.dat", "new-file")
	runGit(t, parent, "rm", "delete-me")
	writeFile(t, filepath.Join(parent, "README.md"), "unstaged\n", 0o644)
	writeFile(t, filepath.Join(parent, "binary.dat"), "\x00unstaged\x00", 0o644)
	if err := os.Remove(filepath.Join(parent, "also-delete-me")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(parent, "dir/child.txt"), "edit beneath cwd\n", 0o644)
	writeFile(t, filepath.Join(parent, "untracked"), "do not copy\n", 0o644)
	intentPath := ":(glob)intent to add"
	writeFile(t, filepath.Join(parent, intentPath), "intent to add\n", 0o644)
	runGit(t, parent, "--literal-pathspecs", "add", "-N", "--", intentPath)
	before := runGit(t, parent, "status", "--porcelain=v1")
	branches := runGit(t, repo, "branch", "--list")

	// None of these helpers should run as a side effect of provisioning.
	marker := filepath.Join(t.TempDir(), "ran")
	t.Setenv("TASK_TEST_MARKER", marker)
	helper := filepath.Join(t.TempDir(), "helper")
	writeFile(t, helper, "#!/bin/sh\ntouch \"$TASK_TEST_MARKER\"\nexit 1\n", 0o755)
	runGit(t, repo, "config", "diff.tasktest.command", helper)
	runGit(t, repo, "config", "diff.tasktest.textconv", helper)
	runGit(t, repo, "config", "diff.external", helper)
	runGit(t, repo, "config", "diff.noPrefix", "true")
	runGit(t, repo, "config", "apply.whitespace", "fix")
	writeFile(t, filepath.Join(repo, ".git/hooks/post-checkout"), "#!/bin/sh\ntouch \"$TASK_TEST_MARKER\"\nexit 1\n", 0o755)

	wt, err := NewTaskWorktree(context.Background(), filepath.Join(parent, "dir"), "../unsafe")
	if err != nil {
		t.Fatal(err)
	}
	if got := filepath.Dir(wt.Path); got != filepath.Join(repo, ".git", taskWorktreesDir) {
		t.Fatalf("task worktree directory = %q", got)
	}
	if got := runGit(t, wt.Path, "rev-parse", "HEAD"); got != base {
		t.Fatalf("task HEAD = %s, want linked parent HEAD %s", got, base)
	}
	if got, want := runGit(t, wt.Path, "status", "--porcelain=v1"), strings.ReplaceAll(before, "\n?? untracked", ""); got != want {
		t.Fatalf("task status:\n%s\nwant:\n%s", got, want)
	}
	for _, name := range []string{"README.md", "binary.dat", "dir/child.txt", "new-file", intentPath} {
		want, err := os.ReadFile(filepath.Join(parent, name))
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(wt.Path, name))
		if err != nil || string(got) != string(want) {
			t.Fatalf("task %s = %q, err %v, want %q", name, got, err, want)
		}
	}
	for _, name := range []string{"README.md", "binary.dat", "new-file"} {
		if got, want := runGit(t, wt.Path, "show", ":"+name), runGit(t, parent, "show", ":"+name); got != want {
			t.Errorf("index %s = %q, want %q", name, got, want)
		}
	}
	for _, name := range []string{"untracked", "delete-me", "also-delete-me"} {
		if _, err := os.Lstat(filepath.Join(wt.Path, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("task path %q should not exist: %v", name, err)
		}
	}
	kept, changes, err := wt.Finish(context.Background())
	if err != nil || kept != wt.Path || !strings.Contains(changes, "README.md") {
		t.Fatalf("Finish = %q, %q, %v", kept, changes, err)
	}
	if got := runGit(t, parent, "status", "--porcelain=v1"); got != before {
		t.Errorf("parent status changed: %s", got)
	}
	if got := runGit(t, repo, "branch", "--list"); got != branches {
		t.Errorf("branches changed: %s", got)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("configured diff helpers or checkout hook ran: %v", err)
	}
}

func TestTaskWorktreeFinishCancellationAndRetention(t *testing.T) {
	for _, tc := range []struct {
		name, summary string
		change        func(*testing.T, *TaskWorktree)
	}{
		{name: "pristine"},
		{name: "staged", summary: "M  README.md", change: func(t *testing.T, wt *TaskWorktree) {
			writeFile(t, filepath.Join(wt.Path, "README.md"), "staged\n", 0o644)
			runGit(t, wt.Path, "add", "README.md")
		}},
		{name: "ignored", summary: "!! ignored.txt", change: func(t *testing.T, wt *TaskWorktree) {
			writeFile(t, filepath.Join(wt.commonDir, "info", "exclude"), "ignored.txt\n", 0o644)
			writeFile(t, filepath.Join(wt.Path, "ignored.txt"), "ignored output\n", 0o644)
		}},
		{name: "untracked", summary: "?? generated.txt", change: func(t *testing.T, wt *TaskWorktree) {
			writeFile(t, filepath.Join(wt.Path, "generated.txt"), "new file\n", 0o644)
		}},
		{name: "hidden", summary: "hidden from Git status", change: func(t *testing.T, wt *TaskWorktree) {
			runGit(t, wt.Path, "update-index", "--assume-unchanged", "README.md")
			writeFile(t, filepath.Join(wt.Path, "README.md"), "hidden edit\n", 0o644)
		}},
		{name: "new commit", summary: "HEAD changed", change: func(t *testing.T, wt *TaskWorktree) {
			runGit(t, wt.Path, "commit", "--allow-empty", "-m", "task commit")
		}},
		{name: "commit no longer at HEAD", summary: "HEAD reflog retains commit", change: func(t *testing.T, wt *TaskWorktree) {
			runGit(t, wt.Path, "commit", "--allow-empty", "-m", "task commit")
			runGit(t, wt.Path, "checkout", "--detach", wt.base)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := initTestRepo(t)
			runGit(t, repo, "config", "status.showUntrackedFiles", "no")
			wt, err := NewTaskWorktree(context.Background(), repo, "same-id")
			if err != nil {
				t.Fatal(err)
			}
			other, err := NewTaskWorktree(context.Background(), repo, "same-id")
			if err != nil || other.Path == wt.Path {
				t.Fatalf("second worktree = %v, %v", other, err)
			}
			if tc.change != nil {
				tc.change(t, wt)
			}
			head := runGit(t, wt.Path, "rev-parse", "HEAD")
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			kept, changes, err := wt.Finish(ctx)
			if tc.change == nil {
				if err != nil || kept != "" || changes != "" {
					t.Fatalf("Finish = %q, %q, %v", kept, changes, err)
				}
				if _, err := os.Stat(wt.Path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("clean worktree still exists: %v", err)
				}
				if got := runGit(t, repo, "worktree", "list", "--porcelain"); strings.Contains(got, wt.Path) {
					t.Fatalf("clean worktree still registered: %s", got)
				}
				if kept, changes, err := wt.Finish(ctx); err != nil || kept != "" || changes != "" {
					t.Fatalf("second Finish = %q, %q, %v", kept, changes, err)
				}
			} else if err != nil || kept != wt.Path || !strings.Contains(changes, tc.summary) {
				t.Fatalf("Finish = %q, %q, %v, want %q and %q", kept, changes, err, wt.Path, tc.summary)
			} else if got := runGit(t, kept, "rev-parse", "HEAD"); got != head {
				t.Fatalf("retained task HEAD = %s, want %s", got, head)
			}
			if got := runGit(t, repo, "rev-parse", "HEAD"); got != wt.base {
				t.Fatalf("parent HEAD changed to %s", got)
			}
			if got := runGit(t, other.Path, "rev-parse", "HEAD"); got != wt.base {
				t.Fatalf("other isolated worktree HEAD changed to %s", got)
			}
		})
	}
}

func TestNewTaskWorktreeFailsClosed(t *testing.T) {
	t.Run("not a repository", func(t *testing.T) {
		if wt, err := NewTaskWorktree(context.Background(), t.TempDir(), "task"); wt != nil || err == nil {
			t.Fatalf("NewTaskWorktree = %v, %v", wt, err)
		}
	})
	t.Run("canceled before provisioning", func(t *testing.T) {
		repo := initTestRepo(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if wt, err := NewTaskWorktree(ctx, repo, "task"); wt != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("NewTaskWorktree = %v, %v", wt, err)
		}
		assertNoTaskPaths(t, repo)
	})
	t.Run("oversized snapshot", func(t *testing.T) {
		repo := initTestRepo(t)
		data := make([]byte, taskPatchLimit)
		_, _ = rand.New(rand.NewSource(0)).Read(data)
		writeFile(t, filepath.Join(repo, "README.md"), string(data), 0o644)
		if wt, err := NewTaskWorktree(context.Background(), repo, "task"); wt != nil || !errors.Is(err, errTaskGitOutputLimit) {
			t.Fatalf("NewTaskWorktree = %v, %v", wt, err)
		}
		assertNoTaskPaths(t, repo)
	})
	t.Run("failed apply cleans pristine worktree", func(t *testing.T) {
		repo := initTestRepo(t)
		writeFile(t, filepath.Join(repo, "README.md"), "edit\n", 0o644)
		wrapTaskGit(t, `
for arg; do
    if [ "$arg" = apply ]; then
        echo 'injected apply failure' >&2
        exit 1
    fi
done
`)
		if wt, err := NewTaskWorktree(context.Background(), repo, "task"); wt != nil || err == nil || !strings.Contains(err.Error(), "injected apply failure") {
			t.Fatalf("NewTaskWorktree = %v, %v", wt, err)
		}
		assertNoTaskPaths(t, repo)
	})
}

func TestNewTaskWorktreeCanceledDuringCopyRetainsChanges(t *testing.T) {
	repo := initTestRepo(t)
	writeFile(t, filepath.Join(repo, "README.md"), "staged\n", 0o644)
	runGit(t, repo, "add", "README.md")
	writeFile(t, filepath.Join(repo, "README.md"), "unstaged\n", 0o644)
	marker := filepath.Join(t.TempDir(), "applying-unstaged")
	t.Setenv("TASK_TEST_MARKER", marker)
	wrapTaskGit(t, `
apply=no
for arg; do
    [ "$arg" = apply ] && apply=yes
    [ "$arg" = --index ] && apply=no
done
if [ "$apply" = yes ]; then
    touch "$TASK_TEST_MARKER"
    exec sleep 30
fi
`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		wt  *TaskWorktree
		err error
	}
	done := make(chan result, 1)
	go func() {
		wt, err := NewTaskWorktree(ctx, repo, "canceled")
		done <- result{wt, err}
	}()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
waitForApply:
	for {
		select {
		case got := <-done:
			t.Fatalf("provisioning ended before reaching unstaged apply: %+v", got)
		case <-deadline.C:
			cancel()
			got := <-done
			t.Fatalf("provisioning did not reach unstaged apply: %+v", got)
		case <-ticker.C:
			if _, err := os.Stat(marker); err == nil {
				break waitForApply
			}
		}
	}
	cancel()
	got := <-done
	if got.wt != nil || !errors.Is(got.err, context.Canceled) {
		t.Fatalf("NewTaskWorktree = %v, %v", got.wt, got.err)
	}
	dir := filepath.Join(repo, ".git", taskWorktreesDir)
	paths, err := os.ReadDir(dir)
	if err != nil || len(paths) != 1 {
		t.Fatalf("expected one retained directory: %v, %v", paths, err)
	}
	kept := filepath.Join(dir, paths[0].Name())
	if !strings.Contains(got.err.Error(), kept) {
		t.Errorf("cancellation error does not identify retained path: %v", got.err)
	}
	if got := runGit(t, kept, "show", ":README.md"); got != "staged" {
		t.Errorf("retained index contains %q, want staged", got)
	}
	if got := runGit(t, repo, "status", "--porcelain=v1"); got != "MM README.md" {
		t.Errorf("parent status changed: %q", got)
	}
}

func wrapTaskGit(t *testing.T, script string) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	t.Setenv("TASK_TEST_REAL_GIT", git)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeFile(t, filepath.Join(bin, "git"), "#!/bin/sh\n"+script+"\nexec \"$TASK_TEST_REAL_GIT\" \"$@\"\n", 0o755)
}

func assertNoTaskPaths(t *testing.T, repo string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(repo, ".git", taskWorktreesDir))
	if !errors.Is(err, os.ErrNotExist) && (err != nil || len(entries) != 0) {
		t.Fatalf("expected no task worktree directories: %v, %v", entries, err)
	}
	if got := runGit(t, repo, "worktree", "list", "--porcelain"); strings.Contains(got, taskWorktreesDir) {
		t.Fatalf("expected no task worktree registrations: %s", got)
	}
}
