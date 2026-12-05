package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	taskWorktreesDir = "eicode-task-worktrees"
	taskPatchLimit   = 16 << 20 // Combined staged and unstaged patch size.
	taskSummaryLimit = 8 << 10
)

var errTaskGitOutputLimit = errors.New("Git output exceeds size limit")

// TaskWorktree is a detached worktree independent of the session's active worktree.
type TaskWorktree struct {
	Path string

	commonDir string
	gitDir    string
	base      string
	mu        sync.Mutex
	removed   bool
}

// NewTaskWorktree provisions a detached copy of the parent's HEAD and tracked edits.
// On failure no task may start; a partial checkout that cannot be removed safely
// is identified by path in the error.
func NewTaskWorktree(ctx context.Context, parentCwd, taskID string) (_ *TaskWorktree, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if parentCwd == "" {
		return nil, errors.New("task worktree requires a parent directory")
	}
	root, err := taskGitLine(ctx, parentCwd, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("resolve parent worktree: %w", err)
	}
	commonDir, err := taskGitLine(ctx, root, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return nil, err
	}
	base, err := taskGitLine(ctx, root, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return nil, fmt.Errorf("resolve parent HEAD: %w", err)
	}
	if err := checkTaskParentIndex(ctx, root); err != nil {
		return nil, err
	}
	staged, unstaged, err := taskPatches(ctx, root, base)
	if err != nil {
		return nil, fmt.Errorf("snapshot parent tracked changes: %w", err)
	}
	intent, err := taskGit(ctx, root, taskPatchLimit, nil, "diff", "--name-only", "-z",
		"--diff-filter=A", "--ita-invisible-in-index", "--no-renames", "--no-relative", "--no-ext-diff", "--no-textconv", "--")
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	commonDir = canonicalPath(commonDir)
	dir := filepath.Join(commonDir, taskWorktreesDir)
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create task worktree directory: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("task worktree directory is not a real directory: %q", dir)
	}
	prefix := "task-"
	if ValidateName(taskID) == nil {
		prefix = taskID + "-"
	}
	path, err := os.MkdirTemp(dir, prefix)
	if err != nil {
		return nil, fmt.Errorf("reserve task worktree path: %w", err)
	}
	wt := &TaskWorktree{Path: path, commonDir: commonDir, base: base}
	defer func() {
		if err == nil {
			return
		}
		if wt.gitDir == "" {
			// Git normally rolls back a failed add. Only remove our empty reservation.
			if removeErr := os.Remove(path); removeErr == nil || errors.Is(removeErr, os.ErrNotExist) {
				return
			}
		}
		if kept, _, finishErr := wt.Finish(ctx); kept != "" || finishErr != nil {
			err = errors.Join(err, fmt.Errorf("partial task worktree retained at %q", path), finishErr)
		}
	}()

	// Let Git finish registration and checkout even if the task is canceled mid-add.
	addCtx, cancelAdd := detachedBranchCtx(ctx)
	defer cancelAdd()
	_, err = taskGit(addCtx, root, taskSummaryLimit, nil, "-c", "core.logAllRefUpdates=true",
		"-c", "worktree.useRelativePaths=false", "worktree", "add", "--quiet", "--detach", "--", path, base)
	if err != nil {
		return nil, fmt.Errorf("create task worktree: %w", err)
	}
	checkoutRoot, err := taskGitLine(addCtx, path, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	if canonicalPath(checkoutRoot) != path {
		return nil, fmt.Errorf("Git did not resolve %q as the task checkout root", path)
	}
	wt.gitDir, err = taskGitLine(addCtx, path, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return nil, err
	}
	apply := func(patch []byte, extra ...string) error {
		if len(patch) == 0 {
			return nil
		}
		args := append([]string{"-c", "apply.ignoreWhitespace=false", "apply", "--whitespace=nowarn"}, extra...)
		_, err := taskGit(ctx, path, taskSummaryLimit, patch, args...)
		return err
	}
	if err := apply(staged, "--index"); err != nil {
		return nil, fmt.Errorf("copy staged changes: %w", err)
	}
	if err := apply(unstaged); err != nil {
		return nil, fmt.Errorf("copy unstaged changes: %w", err)
	}
	if len(intent) > 0 {
		if _, err := taskGit(ctx, path, taskSummaryLimit, intent, "--literal-pathspecs", "add", "--intent-to-add",
			"--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
			return nil, fmt.Errorf("copy intent-to-add entries: %w", err)
		}
	}
	gotStaged, gotUnstaged, err := taskPatches(ctx, path, base)
	if err != nil {
		return nil, fmt.Errorf("verify task worktree snapshot: %w", err)
	}
	if !bytes.Equal(staged, gotStaged) || !bytes.Equal(unstaged, gotUnstaged) {
		return nil, errors.New("task worktree does not match the parent's staged and unstaged patches")
	}
	parentHead, err := taskGitLine(ctx, root, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return nil, err
	}
	if parentHead != base {
		return nil, errors.New("parent HEAD changed while provisioning the task worktree")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return wt, nil
}

func checkTaskParentIndex(ctx context.Context, path string) error {
	index, err := taskGit(ctx, path, taskPatchLimit, nil, "ls-files", "-v", "-z")
	if err != nil {
		return err
	}
	for entry := range strings.SplitSeq(string(index), "\x00") {
		if entry == "" {
			continue
		}
		if entry[0] == 'M' || entry[0] == 'm' {
			return errors.New("cannot snapshot a parent index with unmerged entries")
		}
		if taskHiddenIndexEntry(entry) {
			return errors.New("cannot snapshot a parent index with skip-worktree or assume-unchanged entries")
		}
	}
	return nil
}

func taskHiddenIndexEntry(entry string) bool {
	return entry != "" && (entry[0] == 'S' || entry[0] >= 'a' && entry[0] <= 'z')
}

func taskPatches(ctx context.Context, path, base string) (staged, unstaged []byte, err error) {
	args := []string{"diff", "--patch", "--binary", "--full-index", "--no-color", "--no-ext-diff", "--no-textconv",
		"--no-renames", "--no-relative", "--src-prefix=a/", "--dst-prefix=b/", "--submodule=short",
		"--ignore-submodules=dirty", "--ita-invisible-in-index", "--unified=3",
		"--output-indicator-new=+", "--output-indicator-old=-", "--output-indicator-context= "}
	staged, err = taskGit(ctx, path, taskPatchLimit, nil, append(args, "--cached", base, "--")...)
	if err != nil {
		return nil, nil, err
	}
	unstaged, err = taskGit(ctx, path, taskPatchLimit-len(staged), nil, append(args, "--")...)
	return staged, unstaged, err
}

// Finish retains changes relative to the original HEAD, including inherited edits.
// Call after the task has stopped writing. Cancellation does not prevent bounded
// cleanup. On uncertain state Finish returns the retained path and an error.
func (wt *TaskWorktree) Finish(ctx context.Context) (keptPath, changes string, err error) {
	wt.mu.Lock()
	defer wt.mu.Unlock()
	if wt.removed {
		return "", "", nil
	}
	ctx, cancel := detachedBranchCtx(ctx)
	defer cancel()
	gitDir, err := taskGitLine(ctx, wt.Path, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return wt.Path, "", err
	}
	if wt.gitDir == "" || gitDir != wt.gitDir {
		return wt.Path, "", fmt.Errorf("cannot verify task worktree identity at %q", wt.Path)
	}
	head, err := taskGitLine(ctx, wt.Path, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return wt.Path, "", err
	}
	ref, err := taskGitLine(ctx, wt.Path, "rev-parse", "--symbolic-full-name", "HEAD")
	if err != nil {
		return wt.Path, "", err
	}
	var summary []string
	if head != wt.base {
		summary = append(summary, fmt.Sprintf("HEAD changed: %.12s -> %.12s", wt.base, head))
	}
	if ref != "HEAD" {
		summary = append(summary, "Checked out "+ref)
	}
	status, err := taskGit(ctx, wt.Path, taskSummaryLimit, nil, "status", "--porcelain=v1",
		"--untracked-files=normal", "--ignored=matching", "--ignore-submodules=none")
	switch {
	case errors.Is(err, errTaskGitOutputLimit):
		summary = append(summary, "Uncommitted changes (status exceeds summary limit)")
	case err != nil:
		return wt.Path, strings.Join(summary, "\n"), err
	case len(status) > 0:
		summary = append(summary, "Uncommitted changes:\n"+strings.TrimSuffix(string(status), "\n"))
	}
	if len(summary) > 0 {
		return wt.Path, strings.Join(summary, "\n"), nil
	}

	// A commit followed by a reset can still be recoverable only through this worktree.
	reflog, err := taskGit(ctx, wt.Path, taskSummaryLimit, nil, "reflog", "show", "--format=%H",
		"--no-color", "--no-show-signature", "--no-notes", "--no-decorate", "HEAD")
	if errors.Is(err, errTaskGitOutputLimit) {
		return wt.Path, "HEAD reflog exceeds summary limit", nil
	}
	if err != nil {
		return wt.Path, "", err
	}
	if len(reflog) == 0 {
		return wt.Path, "", errors.New("cannot verify task worktree HEAD reflog")
	}
	for entry := range strings.FieldsSeq(string(reflog)) {
		if entry != wt.base {
			return wt.Path, "HEAD reflog retains commit " + entry, nil
		}
	}

	index, err := taskGit(ctx, wt.Path, taskPatchLimit, nil, "ls-files", "-v", "-z")
	if err != nil {
		return wt.Path, "", err
	}
	for entry := range strings.SplitSeq(string(index), "\x00") {
		if taskHiddenIndexEntry(entry) {
			return wt.Path, "Index contains entries hidden from Git status", nil
		}
	}
	if tip, err := taskGitLine(ctx, wt.Path, "rev-parse", "--verify", "HEAD^{commit}"); err != nil || tip != head {
		return wt.Path, "", errors.Join(ErrTargetChanged, err)
	}
	if tipRef, err := taskGitLine(ctx, wt.Path, "rev-parse", "--symbolic-full-name", "HEAD"); err != nil || tipRef != ref {
		return wt.Path, "", errors.Join(ErrTargetChanged, err)
	}
	// Do not force removal, prune other worktrees, or fall back to deleting files.
	if _, err := taskGit(ctx, wt.commonDir, taskSummaryLimit, nil, "--git-dir="+wt.commonDir,
		"worktree", "remove", "--", wt.Path); err != nil {
		return wt.Path, "", fmt.Errorf("remove pristine task worktree: %w", err)
	}
	wt.removed = true
	return "", "", nil
}

func taskGitLine(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := taskGit(ctx, dir, taskSummaryLimit, nil, args...)
	if err != nil {
		return "", err
	}
	line := strings.TrimSuffix(string(out), "\n")
	if line == "" {
		return "", fmt.Errorf("git %s returned no value", strings.Join(args, " "))
	}
	return line, nil
}

type taskGitBuffer struct {
	buf      bytes.Buffer // Do not expose ReadFrom, which bypasses Write in io.Copy.
	limit    int
	overflow bool
}

func (b *taskGitBuffer) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.buf.Len() {
		b.overflow = true
		return 0, errTaskGitOutputLimit
	}
	return b.buf.Write(p)
}

func taskGit(ctx context.Context, dir string, limit int, input []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, gitCmdTimeout)
	defer cancel()
	base := []string{"--no-pager", "--no-replace-objects", "-C", dir, "-c", "core.hooksPath=" + os.DevNull,
		"-c", "core.fsmonitor=false", "-c", "diff.autoRefreshIndex=false", "-c", "diff.suppressBlankEmpty=false",
		"-c", "submodule.recurse=false"}
	cmd := exec.CommandContext(ctx, "git", append(base, args...)...)
	cmd.WaitDelay = time.Second
	for _, env := range cmd.Environ() {
		key, _, _ := strings.Cut(env, "=")
		switch key {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_PREFIX", "GIT_IMPLICIT_WORK_TREE",
			"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_GRAFT_FILE", "GIT_SHALLOW_FILE",
			"GIT_NAMESPACE", "GIT_QUARANTINE_PATH", "GIT_ATTR_SOURCE", "GIT_CONFIG", "GIT_CONFIG_COUNT",
			"GIT_CONFIG_PARAMETERS", "GIT_EXTERNAL_DIFF", "GIT_DIFF_OPTS":
			continue
		}
		cmd.Env = append(cmd.Env, env)
	}
	cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1")
	if input != nil {
		cmd.Stdin = bytes.NewReader(input)
	}
	stdout, stderr := &taskGitBuffer{limit: limit}, &taskGitBuffer{limit: taskSummaryLimit}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		err = ctx.Err()
	} else if stdout.overflow {
		err = fmt.Errorf("%w (%d bytes)", errTaskGitOutputLimit, limit)
	}
	if err != nil {
		if msg := strings.TrimSpace(stderr.buf.String()); msg != "" {
			return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, msg)
		}
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.buf.Bytes(), nil
}
