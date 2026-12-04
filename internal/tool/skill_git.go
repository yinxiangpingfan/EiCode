package tool

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode"
)

const skillCommitName = "skill_commit"
const skillGitOutputLimit = 1 << 20

// SkillCommitTool is the single write entry point of the built-in commit Skill.
func SkillCommitTool(reg *Registry) Tool {
	return Tool{
		Name:        skillCommitName,
		Description: "Inspect Git status and tracked changes, or request a user-confirmed commit of explicitly selected working-tree files. Never pushes.",
		Schema:      json.RawMessage(`{"type":"object","required":["action"],"additionalProperties":false,"properties":{"action":{"type":"string","enum":["status","commit"]},"message":{"type":"string"},"paths":{"type":"array","items":{"type":"string"}}}}`),
		Validate: func(raw json.RawMessage) error {
			_, err := parseSkillCommit(raw)
			return err
		},
		Execute: func(ctx context.Context, raw json.RawMessage) (Output, error) {
			args, err := parseSkillCommit(raw)
			if err != nil {
				return Output{}, err
			}
			cwd := reg.Cwd()
			top, err := skillGit(ctx, cwd, "rev-parse", "--show-toplevel")
			if err != nil {
				return Output{}, err
			}
			cwd = strings.TrimSuffix(top, "\n")
			if args.Action == "status" {
				return skillGitStatus(ctx, cwd)
			}
			return skillGitCommit(ctx, cwd, args)
		},
	}
}

type skillCommitArgs struct {
	Action, Message string
	Paths           []string
}

func parseSkillCommit(raw json.RawMessage) (skillCommitArgs, error) {
	var args skillCommitArgs
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&args); err != nil {
		return args, err
	}
	if args.Action == "status" && args.Message == "" && len(args.Paths) == 0 {
		return args, nil
	}
	if args.Action != "commit" || strings.TrimSpace(args.Message) != args.Message || args.Message == "" ||
		len(args.Message) > 220 || strings.IndexFunc(args.Message, unicode.IsControl) >= 0 || len(args.Paths) == 0 || len(args.Paths) > 12 {
		return args, errors.New("commit requires a single-line message up to 220 bytes and 1 to 12 exact file paths")
	}
	seen := make(map[string]bool, len(args.Paths))
	var total int
	for _, p := range args.Paths {
		total += len(p)
		if !filepath.IsLocal(p) || p == "." || p != filepath.Clean(p) || seen[p] || total > 650 ||
			strings.IndexFunc(p, unicode.IsControl) >= 0 {
			return args, fmt.Errorf("invalid, duplicate, or oversized commit path list: %q", p)
		}
		seen[p] = true
	}
	return args, nil
}

func skillGitStatus(ctx context.Context, cwd string) (Output, error) {
	status, err := skillGit(ctx, cwd, "status", "--short", "--no-renames", "--untracked-files=all")
	if err != nil {
		return Output{}, err
	}
	diff, err := skillGit(ctx, cwd, "diff", "--no-ext-diff", "--no-textconv", "HEAD", "--")
	if err != nil {
		// An unborn branch has no HEAD: show both index and worktree deltas.
		index, indexErr := skillGit(ctx, cwd, "diff", "--no-ext-diff", "--no-textconv", "--cached", "--")
		worktree, treeErr := skillGit(ctx, cwd, "diff", "--no-ext-diff", "--no-textconv", "--")
		if indexErr != nil || treeErr != nil {
			return Output{}, err
		}
		diff = index + worktree
	}
	return Output{Content: status + "\n" + diff}, nil
}

func skillGitCommit(ctx context.Context, cwd string, args skillCommitArgs) (Output, error) {
	before, newPaths, err := skillGitSnapshot(ctx, cwd, args.Paths)
	if err != nil {
		return Output{}, err
	}
	quoted := make([]string, len(args.Paths))
	for i, p := range args.Paths {
		quoted[i] = fmt.Sprintf("%q", p)
	}
	if !confirmSkill(ctx, fmt.Sprintf("提交说明：%s\n文件：%s", args.Message, strings.Join(quoted, ", ")),
		"仅提交列出的文件在工作树中的版本。不会推送。") {
		return Output{}, errors.New("commit was not confirmed; no files were staged or committed")
	}
	after, _, err := skillGitSnapshot(ctx, cwd, args.Paths)
	if err != nil || before != after {
		return Output{}, errors.New("selected files or Git branch changed while awaiting confirmation; request a fresh commit")
	}
	if len(newPaths) != 0 {
		if _, err := skillGit(ctx, cwd, append([]string{"add", "--intent-to-add", "--"}, newPaths...)...); err != nil {
			return Output{}, err
		}
	}
	argv := []string{"commit", "--only", "--no-gpg-sign", "-m", args.Message, "--"}
	out, err := skillGit(ctx, cwd, append(argv, args.Paths...)...)
	if err != nil && len(newPaths) != 0 {
		return Output{}, fmt.Errorf("%w (new files may remain marked intent-to-add)", err)
	}
	return Output{Content: out}, err
}

func skillGitSnapshot(ctx context.Context, cwd string, paths []string) ([32]byte, []string, error) {
	var digest [32]byte
	status, err := skillGit(ctx, cwd, append([]string{"status", "--porcelain=v1", "-z", "--no-renames", "--untracked-files=all", "--"}, paths...)...)
	if err != nil {
		return digest, nil, err
	}
	for _, state := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "REBASE_HEAD"} {
		if _, err := skillGit(ctx, cwd, "rev-parse", "--verify", state); err == nil {
			return digest, nil, errors.New("finish the existing Git operation before committing with this Skill")
		}
	}
	states := make(map[string]string, len(paths))
	for record := range strings.SplitSeq(status, "\x00") {
		if len(record) >= 4 {
			states[record[3:]] = record[:2]
		}
	}
	root, err := os.OpenRoot(cwd)
	if err != nil {
		return digest, nil, err
	}
	defer root.Close()
	h := sha256.New()
	head, _ := skillGit(ctx, cwd, "rev-parse", "--verify", "HEAD")
	branch, _ := skillGit(ctx, cwd, "symbolic-ref", "-q", "HEAD")
	fmt.Fprintf(h, "%s\x00%s\x00%s", head, branch, status)
	var newPaths []string
	for _, path := range paths {
		state, ok := states[path]
		if !ok || strings.Contains(state, "U") || state == "AA" || state == "DD" {
			return digest, nil, fmt.Errorf("%q is not an exact changed, non-conflicted file", path)
		}
		if state == "??" {
			newPaths = append(newPaths, path)
		}
		info, err := root.Lstat(path)
		if errors.Is(err, os.ErrNotExist) && strings.Contains(state, "D") {
			continue
		}
		if err != nil {
			return digest, nil, err
		}
		fmt.Fprintf(h, "%q:%o:%d\x00", path, info.Mode(), info.Size())
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := root.Readlink(path)
			if err != nil {
				return digest, nil, err
			}
			fmt.Fprintf(h, "%q", target)
		case info.Mode().IsRegular() && info.Size() <= 64<<20:
			f, err := root.Open(path)
			if err != nil {
				return digest, nil, err
			}
			n, err := io.Copy(h, io.LimitReader(f, info.Size()+1))
			f.Close()
			if err != nil || n != info.Size() || ctx.Err() != nil {
				return digest, nil, fmt.Errorf("failed to snapshot %q", path)
			}
		default:
			return digest, nil, fmt.Errorf("unsupported file in commit: %q", path)
		}
	}
	copy(digest[:], h.Sum(nil))
	return digest, newPaths, nil
}

type skillGitBuffer struct{ bytes.Buffer }

func (b *skillGitBuffer) Write(p []byte) (int, error) {
	if len(p) > skillGitOutputLimit-b.Len() {
		return 0, errors.New("Git output exceeded limit")
	}
	return b.Buffer.Write(p)
}

func skillGit(ctx context.Context, cwd string, args ...string) (string, error) {
	argv := []string{"--no-optional-locks", "--literal-pathspecs", "-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null"}
	cmd := exec.CommandContext(ctx, "git", append(argv, args...)...)
	cmd.Dir = cwd
	for _, item := range cmd.Environ() {
		key, _, _ := strings.Cut(item, "=")
		switch key {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_TERMINAL_PROMPT":
		default:
			cmd.Env = append(cmd.Env, item)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0")
	var buffer skillGitBuffer
	cmd.Stdout, cmd.Stderr = &buffer, &buffer
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(buffer.String()))
	}
	return buffer.String(), nil
}
