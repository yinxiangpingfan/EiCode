// Package envsnap 采集会话环境快照(cwd/OS/时间/git 状态)并渲染为
// 对话首条系统级补充消息。快照会话内不变(保前缀缓存);运行中的
// git 变更经 agent 的补充消息通道追发,不改快照。
package envsnap

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"eicode/internal/llm"
	"eicode/internal/prompts"
)

// Snapshot 一次环境采集的完整结果。
type Snapshot struct {
	Cwd        string
	OS         string // runtime.GOOS/GOARCH
	Date       string // 采集时刻,2006-01-02 15:04
	Git        GitState
	GitUnknown bool
}

// GitState git 仓库的可比较状态摘要;非 git 目录 Repo=false。
type GitState struct {
	Repo   bool
	Branch string // 分支名，分离 HEAD 时为 HEAD
	Head   string // 短 SHA;尚无提交时为空
	Dirty  int    // 变更文件数(porcelain 行数)
}

// Gather 采集 cwd 的环境快照；未能确认的 Git 状态标记为未知。
func Gather(cwd string) Snapshot {
	return GatherContext(context.Background(), cwd)
}

// GatherContext lets the first turn cancel its Git probes from the TUI.
func GatherContext(ctx context.Context, cwd string) Snapshot {
	git, known := ProbeGitContext(ctx, cwd)
	return Snapshot{
		Cwd: cwd, OS: runtime.GOOS + "/" + runtime.GOARCH,
		Date: time.Now().Format("2006-01-02 15:04"), Git: git, GitUnknown: !known,
	}
}

// ProbeGit reports the Git state and whether it could be established.
func ProbeGit(cwd string) (GitState, bool) {
	return ProbeGitContext(context.Background(), cwd)
}

// ProbeGitContext returns whether Git established the worktree status.
func ProbeGitContext(ctx context.Context, cwd string) (GitState, bool) {
	out, err := runGitProbe(ctx, cwd, "status", "--porcelain=v2", "--branch")
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() == 128 {
			line, _, _ := strings.Cut(string(exit.Stderr), "\n")
			return GitState{}, line == "fatal: not a git repository (or any of the parent directories): .git" ||
				line == "fatal: this operation must be run in a work tree"
		}
		return GitState{}, false
	}
	g := GitState{Repo: true}
	var oid string
	for line := range strings.SplitSeq(strings.TrimSuffix(out, "\n"), "\n") {
		switch {
		case strings.HasPrefix(line, "# branch.head "):
			g.Branch = strings.TrimPrefix(line, "# branch.head ")
		case strings.HasPrefix(line, "# branch.oid "):
			oid = strings.TrimPrefix(line, "# branch.oid ")
		case line != "" && !strings.HasPrefix(line, "# "):
			g.Dirty++
		}
	}
	if g.Branch == "" || oid == "" {
		return GitState{}, false
	}
	if g.Branch == "(detached)" {
		g.Branch = "HEAD"
	}
	if oid != "(initial)" {
		head, err := runGitProbe(ctx, cwd, "rev-parse", "--short", "--verify", "--end-of-options", oid)
		if err != nil || strings.TrimSpace(head) == "" {
			return GitState{}, false
		}
		g.Head = strings.TrimSpace(head)
	}
	return g, ctx.Err() == nil
}

// Message 渲染为对话首条 user 消息(Origin=env);文本由 prompts.EnvBlock 提供。
func (s Snapshot) Message() llm.Message {
	return llm.Message{
		Role:   llm.RoleUser,
		Origin: llm.OriginEnv,
		Blocks: []llm.Block{{Kind: llm.BlockText, Text: prompts.EnvBlock(
			s.Cwd, s.OS, s.Date, s.Git.Repo, s.Git.Branch, s.Git.Head, s.Git.Dirty, s.GitUnknown,
		)}},
	}
}

func runGitProbe(parent context.Context, cwd string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", cwd}, args...)...)
	cmd.Env = append(cmd.Environ(), "LC_ALL=C")
	cmd.WaitDelay = 100 * time.Millisecond
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return string(out), err
}

// Summary 单行人类可读摘要(状态行/日志用)。
func (s Snapshot) Summary() string {
	if s.GitUnknown {
		return fmt.Sprintf("%s · Git 状态未知", s.Cwd)
	}
	if !s.Git.Repo {
		return fmt.Sprintf("%s · 非 git 仓库", s.Cwd)
	}
	return fmt.Sprintf("%s · %s@%s · %d 处变更", s.Cwd, s.Git.Branch, s.Git.Head, s.Git.Dirty)
}
