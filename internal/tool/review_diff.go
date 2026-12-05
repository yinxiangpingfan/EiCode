package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

const (
	reviewDiffName       = "review_diff"
	reviewDiffMaxPaths   = 64
	reviewDiffPathBudget = 8 << 10
	reviewDiffLayerLimit = 20 << 10
)

// ReviewDiffTool shows the index and worktree changes without exposing a shell.
func ReviewDiffTool(reg *Registry) Tool {
	return Tool{
		Name:        reviewDiffName,
		Description: "Show staged and unstaged Git diffs for tracked changes in the current worktree. Omit paths to review the whole worktree, or supply exact local paths relative to the session directory. Does not include untracked files or recurse into submodules.",
		Schema:      json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"paths":{"type":"array","maxItems":64,"items":{"type":"string"},"description":"Exact relative Git paths; no globbing or pathspec magic."}}}`),
		CanParallel: true,
		ReadOnly:    true,
		Plan:        true,
		Validate: func(raw json.RawMessage) error {
			_, err := parseReviewDiffPaths(raw)
			return err
		},
		Execute: func(ctx context.Context, raw json.RawMessage) (Output, error) {
			paths, err := parseReviewDiffPaths(raw)
			if err != nil {
				return Output{}, err
			}
			ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			return runReviewDiff(ctx, reg.Cwd(), paths)
		},
	}
}

func parseReviewDiffPaths(raw json.RawMessage) ([]string, error) {
	var args map[string]json.RawMessage
	if err := json.Unmarshal(raw, &args); err != nil || args == nil {
		return nil, errors.New("review_diff expects an object with an optional paths array")
	}
	value, hasPaths := args["paths"]
	if len(args) > 1 || (len(args) == 1 && !hasPaths) {
		return nil, errors.New("review_diff only accepts the paths argument")
	}
	if !hasPaths {
		return nil, nil
	}
	var paths []string
	if err := json.Unmarshal(value, &paths); err != nil || paths == nil || len(paths) > reviewDiffMaxPaths {
		return nil, fmt.Errorf("paths must be an array of at most %d strings", reviewDiffMaxPaths)
	}
	seen := make(map[string]bool, len(paths))
	var total int
	for i, path := range paths {
		total += len(path)
		if path == "." || !fs.ValidPath(path) || !filepath.IsLocal(filepath.FromSlash(path)) ||
			strings.ContainsAny(path, `\:`) || strings.IndexFunc(path, unicode.IsControl) >= 0 {
			return nil, fmt.Errorf("paths[%d] must be an exact local Git path without traversal or pathspec magic", i)
		}
		for part := range strings.SplitSeq(path, "/") {
			if strings.EqualFold(part, ".git") {
				return nil, fmt.Errorf("paths[%d] must not address Git metadata", i)
			}
		}
		if seen[path] || total > reviewDiffPathBudget {
			return nil, fmt.Errorf("paths must be unique and total at most %d bytes", reviewDiffPathBudget)
		}
		seen[path] = true
	}
	return paths, nil
}

func runReviewDiff(ctx context.Context, cwd string, paths []string) (Output, error) {
	filters, err := reviewDiffFilterOverrides(ctx, cwd)
	if err != nil {
		return Output{}, err
	}
	var content strings.Builder
	for _, layer := range []struct {
		label  string
		cached bool
	}{{"Staged (HEAD or empty tree to index)", true}, {"Unstaged (index to worktree)", false}} {
		args := append([]string{}, filters...)
		args = append(args, "diff", "--no-ext-diff", "--no-textconv", "--no-color", "--no-renames", "--no-relative",
			"--src-prefix=a/", "--dst-prefix=b/", "--unified=3", "--ita-invisible-in-index", "--submodule=short", "--ignore-submodules=dirty",
			"-O"+os.DevNull)
		if layer.cached {
			// Does not use an explicit HEAD so this also works on an unborn branch.
			args = append(args, "--cached")
		}
		args = append(append(args, "--"), paths...)
		out, stderr, err := reviewDiffGit(ctx, cwd, args)
		if err != nil {
			return Output{}, fmt.Errorf("review_diff: %s: %w%s", layer.label, err, reviewDiffDiagnostic(stderr))
		}
		if content.Len() > 0 {
			content.WriteByte('\n')
		}
		fmt.Fprintf(&content, "=== %s ===\n", layer.label)
		if out.Len() == 0 {
			content.WriteString("(no changes)\n")
		} else {
			patch := reviewDiffText(out.String())
			content.WriteString(patch)
			if !strings.HasSuffix(patch, "\n") {
				content.WriteByte('\n')
			}
		}
		if out.truncated {
			content.WriteString("[Diff truncated; narrow paths to see more.]\n")
		}
	}
	if len(filters) > 0 {
		content.WriteString("\nExternal Git filters are disabled; the unstaged diff may differ from what Git would stage.\n")
	}
	return Output{Content: content.String()}, nil
}

func reviewDiffFilterOverrides(ctx context.Context, cwd string) ([]string, error) {
	// Worktree diff can run clean/process filters even with textconv disabled.
	// Query names only, including repository config includes; never run the values.
	out, stderr, err := reviewDiffGit(ctx, cwd, []string{"config", "--includes", "--null", "--name-only", "--get-regexp", `^filter\..*\.(clean|process|required)$`})
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 && out.Len() == 0 && stderr.Len() == 0 {
		return nil, nil // No matching keys.
	}
	if err != nil {
		return nil, fmt.Errorf("review_diff: inspect Git filter configuration: %w%s", err, reviewDiffDiagnostic(stderr))
	}
	if out.truncated {
		return nil, errors.New("review_diff: Git filter configuration exceeded the safety limit")
	}
	var args []string
	seen := make(map[string]bool)
	for key := range strings.SplitSeq(strings.TrimSuffix(out.String(), "\x00"), "\x00") {
		if strings.ContainsRune(key, '=') || strings.IndexFunc(key, unicode.IsControl) >= 0 {
			return nil, errors.New("review_diff: unsupported Git filter name")
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		value := ""
		if strings.HasSuffix(key, ".required") {
			value = "false"
		}
		args = append(args, "-c", key+"="+value)
	}
	return args, nil
}

func reviewDiffGit(ctx context.Context, cwd string, args []string) (out, stderr reviewDiffBuffer, err error) {
	argv := []string{"--no-pager", "--no-optional-locks", "--no-replace-objects", "--literal-pathspecs",
		"-c", "core.fsmonitor=false", "-c", "core.hooksPath=" + os.DevNull, "-c", "core.attributesFile=" + os.DevNull,
		"-c", "diff.autoRefreshIndex=false"}
	cmd := exec.CommandContext(ctx, "git", append(argv, args...)...)
	cmd.Dir = cwd
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_ATTR_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=",
	}
	cmd.WaitDelay = 250 * time.Millisecond
	configureBashCancellation(cmd)
	out.limit, stderr.limit = reviewDiffLayerLimit, 1024
	cmd.Stdout, cmd.Stderr = &out, &stderr
	err = cmd.Run()
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return out, stderr, err
}

func reviewDiffDiagnostic(stderr reviewDiffBuffer) string {
	if msg := strings.TrimSpace(reviewDiffText(stderr.String())); msg != "" {
		return ": " + msg
	}
	return ""
}

func reviewDiffText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' && r != '\r' {
			return '?'
		}
		return r
	}, strings.ToValidUTF8(s, "?"))
}

type reviewDiffBuffer struct {
	data      bytes.Buffer
	limit     int
	truncated bool
}

func (b *reviewDiffBuffer) Len() int       { return b.data.Len() }
func (b *reviewDiffBuffer) String() string { return b.data.String() }

func (b *reviewDiffBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if remaining := b.limit - b.Len(); n > remaining {
		p = p[:remaining]
		b.truncated = true
	}
	_, _ = b.data.Write(p)
	return n, nil
}
