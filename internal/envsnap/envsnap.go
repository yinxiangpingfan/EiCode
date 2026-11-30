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
	Branch string // 空仓库无提交时为 "(no commits yet)" 的语义,见 Gather
	Head   string // 短 SHA;尚无提交时为空
	Dirty  int    // 变更文件数(porcelain 行数)
}

// Same 报告两份状态是否一致(是否需要向模型补发变更)。
func (g GitState) Same(other GitState) bool {
	return g.Repo == other.Repo && g.Branch == other.Branch && g.Head == other.Head && g.Dirty == other.Dirty
}

// Gather 采集 cwd 的环境快照;git 探测失败按非仓库处理,不报错。
func Gather(cwd string) Snapshot {
	return GatherContext(context.Background(), cwd)
}

// GatherContext lets the first turn cancel its Git probes from the TUI.
func GatherContext(ctx context.Context, cwd string) Snapshot {
	git := ProbeGitContext(ctx, cwd)
	return Snapshot{
		Cwd: cwd, OS: runtime.GOOS + "/" + runtime.GOARCH,
		Date: time.Now().Format("2006-01-02 15:04"), Git: git, GitUnknown: ctx.Err() != nil,
	}
}

// ProbeGit 探测 cwd 的 git 状态;每条子命令 2s 超时,失败视为非仓库。
func ProbeGit(cwd string) GitState {
	return ProbeGitContext(context.Background(), cwd)
}

// ProbeGitContext bounds each probe and also stops on turn cancellation.
func ProbeGitContext(ctx context.Context, cwd string) GitState {
	inside, err := runGitProbe(ctx, cwd, "rev-parse", "--is-inside-work-tree")
	if err != nil || strings.TrimSpace(inside) != "true" {
		return GitState{}
	}
	g := GitState{Repo: true}
	branch, _ := runGitProbe(ctx, cwd, "rev-parse", "--abbrev-ref", "HEAD")
	g.Branch = strings.TrimSpace(branch)
	if g.Branch == "" {
		g.Branch = "unnamed"
	}
	head, _ := runGitProbe(ctx, cwd, "rev-parse", "--short", "HEAD")
	g.Head = strings.TrimSpace(head)
	if out, _ := runGitProbe(ctx, cwd, "status", "--porcelain"); out != "" {
		g.Dirty = len(strings.Split(strings.TrimRight(out, "\n"), "\n"))
	}
	if ctx.Err() != nil {
		return GitState{}
	}
	return g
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
	cmd.WaitDelay = 100 * time.Millisecond
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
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
