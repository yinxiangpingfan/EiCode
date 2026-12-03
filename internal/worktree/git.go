// Package worktree 实现基于原生 git worktree 的仓库内零污染隔离工作区管理。
// 契约权威见本目录 SPEC.md。本包不依赖 agent/tui/perm/hook/store/memory/instructions/command，
// 且绝不调用 os.Chdir。
package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const gitCmdTimeout = 15 * time.Second

// ErrNotGitRepo 表示目录不在任何 Git 仓库中。
var ErrNotGitRepo = errors.New("当前目录不是 Git 仓库")

// ErrNestedWorktree 表示已在 Worktree 内，禁止嵌套创建或进入其他 Worktree。
var ErrNestedWorktree = errors.New("当前已处于 Worktree 中，禁止嵌套；请先退出当前 Worktree")

// ErrLocked 表示目标 Worktree 正被另一个进程占用。
var ErrLocked = errors.New("Worktree 正被其他进程占用")

// ErrInvalidName 表示 Worktree 名称不符合安全白名单。
var ErrInvalidName = errors.New("Worktree 名称不合法")

// ErrNotFound 表示找不到指定的托管 Worktree。
var ErrNotFound = errors.New("未找到指定的托管 Worktree")

// ErrTargetChanged 表示确认后 Worktree 的实际 Git 目标分支发生变化，需要重新确认。
var ErrTargetChanged = errors.New("Worktree 删除目标已变化，请重新确认")

// RepoInfo 记录当前目录解析到的 Git 仓库锚点信息。
type RepoInfo struct {
	MainRoot    string // 主仓库工作树根目录（规范化绝对路径）
	CommonDir   string // 公共 .git 目录（规范化绝对路径）
	CurrentRoot string // 当前所在工作树根目录（规范化绝对路径）
	IsWorktree  bool   // 当前目录是否位于子 worktree 而非主仓库
}

// RegisteredWorktree 表示 git worktree list --porcelain 中的一条记录。
type RegisteredWorktree struct {
	Path     string // 规范化后的目录路径
	Head     string
	Branch   string // 短分支名（去掉 refs/heads/ 前缀）
	Detached bool
	Bare     bool
	Prunable bool
}

// Status 描述一个 Worktree 的未提交改动与相对基线的领先提交数。
type Status struct {
	Dirty          bool
	ModifiedFiles  int
	UntrackedFiles int
	Ahead          int
	AheadUnknown   bool // 无法确认相对 base_commit 的领先数（保守视为可能有改动）
}

// HasChanges 报告是否存在未提交改动、未追踪文件、新提交或状态未知。
func (s Status) HasChanges() bool {
	return s.Dirty || s.Ahead > 0 || s.AheadUnknown
}

// DetectRepo 解析 cwd 所属的 Git 仓库锚点；非 Git 目录返回 ErrNotGitRepo。
func DetectRepo(ctx context.Context, cwd string) (RepoInfo, error) {
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		return RepoInfo{}, err
	}
	top, err := gitOutput(ctx, absCwd, "rev-parse", "--show-toplevel")
	if err != nil {
		return RepoInfo{}, ErrNotGitRepo
	}
	top = strings.TrimSpace(top)
	if top == "" || !filepath.IsAbs(top) {
		return RepoInfo{}, ErrNotGitRepo
	}
	gitDirRaw, err := gitOutput(ctx, absCwd, "rev-parse", "--git-dir")
	if err != nil {
		return RepoInfo{}, ErrNotGitRepo
	}
	commonDirRaw, err := gitOutput(ctx, absCwd, "rev-parse", "--git-common-dir")
	if err != nil {
		return RepoInfo{}, ErrNotGitRepo
	}
	resolveGitPath := func(raw string) string {
		p := strings.TrimSpace(raw)
		if !filepath.IsAbs(p) {
			p = filepath.Join(absCwd, p)
		}
		return canonicalPath(p)
	}
	currentRoot := canonicalPath(top)
	gitDir := resolveGitPath(gitDirRaw)
	commonDir := resolveGitPath(commonDirRaw)
	isWT := gitDir != commonDir

	mainRoot := currentRoot
	if isWT {
		if list, listErr := listPorcelain(ctx, absCwd); listErr == nil && len(list) > 0 && !list[0].Bare {
			mainRoot = list[0].Path
		} else if filepath.Base(commonDir) == ".git" {
			mainRoot = canonicalPath(filepath.Dir(commonDir))
		}
	}
	return RepoInfo{
		MainRoot:    mainRoot,
		CommonDir:   commonDir,
		CurrentRoot: currentRoot,
		IsWorktree:  isWT,
	}, nil
}

// EnsureInfoExclude 幂等确保 <commonDir>/info/exclude 包含 ".eicode/worktrees/"，
// 全程绝不读写项目 .gitignore。
func EnsureInfoExclude(commonDir string) error {
	const entry = ".eicode/worktrees/"
	infoDir := filepath.Join(commonDir, "info")
	if err := os.MkdirAll(infoDir, 0o755); err != nil {
		return fmt.Errorf("创建 %s 失败: %w", infoDir, err)
	}
	excludePath := filepath.Join(infoDir, "exclude")
	data, err := os.ReadFile(excludePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("读取 %s 失败: %w", excludePath, err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == entry {
			return nil
		}
	}
	var buf bytes.Buffer
	buf.Write(data)
	if len(data) > 0 && data[len(data)-1] != '\n' {
		buf.WriteByte('\n')
	}
	buf.WriteString(entry)
	buf.WriteByte('\n')
	if err := atomicWriteFile(excludePath, buf.Bytes(), 0o644); err != nil {
		return fmt.Errorf("写入 %s 失败: %w", excludePath, err)
	}
	return nil
}

// ListRegistered 返回主仓库当前注册的全部 Git Worktree（键为规范化路径）。
func ListRegistered(ctx context.Context, mainRoot string) (map[string]RegisteredWorktree, error) {
	items, err := listPorcelain(ctx, mainRoot)
	if err != nil {
		return nil, err
	}
	out := make(map[string]RegisteredWorktree, len(items))
	for _, it := range items {
		out[it.Path] = it
	}
	return out, nil
}

func listPorcelain(ctx context.Context, dir string) ([]RegisteredWorktree, error) {
	raw, err := gitOutput(ctx, dir, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	var out []RegisteredWorktree
	var cur *RegisteredWorktree
	flush := func() {
		if cur != nil && cur.Path != "" {
			out = append(out, *cur)
		}
		cur = nil
	}
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		switch {
		case strings.HasPrefix(line, "worktree "):
			flush()
			p := strings.TrimPrefix(line, "worktree ")
			cur = &RegisteredWorktree{Path: canonicalPath(p)}
		case cur == nil:
			continue
		case strings.HasPrefix(line, "HEAD "):
			cur.Head = strings.TrimSpace(strings.TrimPrefix(line, "HEAD "))
		case strings.HasPrefix(line, "branch "):
			ref := strings.TrimSpace(strings.TrimPrefix(line, "branch "))
			cur.Branch = strings.TrimPrefix(ref, "refs/heads/")
		case line == "detached":
			cur.Detached = true
		case line == "bare":
			cur.Bare = true
		case strings.HasPrefix(line, "prunable"):
			cur.Prunable = true
		}
	}
	flush()
	return out, nil
}

// CheckBranchName 使用 git check-ref-format --branch 校验分支名合法性。
func CheckBranchName(ctx context.Context, mainRoot, branch string) error {
	if _, err := gitOutput(ctx, mainRoot, "check-ref-format", "--branch", branch); err != nil {
		return fmt.Errorf("分支名 %q 不合法: %w", branch, err)
	}
	return nil
}

// checkBranchExists 区分分支确实不存在（返回 false, nil）与 Git 查询失败/被取消（返回 false, err）。
func checkBranchExists(ctx context.Context, mainRoot, branch string) (bool, error) {
	if strings.TrimSpace(branch) == "" {
		return false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, gitCmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", "-C", mainRoot, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	if runCtx.Err() != nil {
		return false, fmt.Errorf("检查分支 %s 失败: %w", branch, runCtx.Err())
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" || strings.Contains(msg, "not a valid ref") {
			return false, nil
		}
	}
	msg := strings.TrimSpace(stderr.String())
	if msg != "" {
		return false, fmt.Errorf("检查分支 %s 失败: %s", branch, msg)
	}
	return false, fmt.Errorf("检查分支 %s 失败: %w", branch, err)
}

func branchExists(ctx context.Context, mainRoot, branch string) bool {
	ok, err := checkBranchExists(ctx, mainRoot, branch)
	return err == nil && ok
}

func commitExists(ctx context.Context, mainRoot, commit string) bool {
	commit = strings.TrimSpace(commit)
	if commit == "" {
		return false
	}
	_, err := gitOutput(ctx, mainRoot, "rev-parse", "--verify", "--quiet", commit+"^{commit}")
	return err == nil
}

func resolveBranchCommit(ctx context.Context, mainRoot, branch string) (string, error) {
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return "", errors.New("分支名为空")
	}
	out, err := gitOutput(ctx, mainRoot, "rev-parse", "--verify", "refs/heads/"+branch)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// commitsBetween 返回 baseCommit..tip 之间的提交数；任一参数为空或 Git 失败时返回 error。
// 与 InspectStatus 的区别是它以显式 tip（而非隐式 HEAD）计算，供需要把检查结果与后续 CAS 操作数绑定的场景使用。
func commitsBetween(ctx context.Context, dir, baseCommit, tip string) (int, error) {
	if strings.TrimSpace(baseCommit) == "" || strings.TrimSpace(tip) == "" {
		return 0, fmt.Errorf("base 或 tip 为空")
	}
	out, err := gitOutput(ctx, dir, "rev-list", "--count", baseCommit+".."+tip)
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil || n < 0 {
		return 0, fmt.Errorf("rev-list 计数无效: %q", out)
	}
	return n, nil
}

func mergeBase(ctx context.Context, mainRoot, commitA, commitB string) string {
	if strings.TrimSpace(commitA) == "" || strings.TrimSpace(commitB) == "" {
		return ""
	}
	out, err := gitOutput(ctx, mainRoot, "merge-base", commitA, commitB)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// CurrentBranch 返回当前检出的短分支名（detached HEAD 返回空串）。
func CurrentBranch(ctx context.Context, dir string) string {
	out, err := gitOutput(ctx, dir, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// HeadCommit 返回当前 HEAD 的完整 commit SHA。
func HeadCommit(ctx context.Context, dir string) (string, error) {
	out, err := gitOutput(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("读取 HEAD 提交失败（请确认仓库至少有一次提交）: %w", err)
	}
	return strings.TrimSpace(out), nil
}

// InspectStatus 检测工作区是否干净以及相对 baseCommit 领先多少个新提交。
func InspectStatus(ctx context.Context, wtPath, baseCommit string) (Status, error) {
	out, err := gitOutput(ctx, wtPath, "status", "--porcelain")
	if err != nil {
		return Status{AheadUnknown: true}, fmt.Errorf("检查工作区状态失败: %w", err)
	}
	var st Status
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		if line == "" {
			continue
		}
		st.Dirty = true
		if strings.HasPrefix(line, "??") {
			st.UntrackedFiles++
		} else {
			st.ModifiedFiles++
		}
	}
	if strings.TrimSpace(baseCommit) == "" {
		st.AheadUnknown = true
		return st, nil
	}
	countRaw, err := gitOutput(ctx, wtPath, "rev-list", "--count", baseCommit+"..HEAD")
	if err != nil {
		st.AheadUnknown = true
		return st, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(countRaw))
	if err != nil || n < 0 {
		st.AheadUnknown = true
		return st, nil
	}
	st.Ahead = n
	return st, nil
}

// ConfigureGitHooks 兼容主仓库相对路径 core.hooksPath：
// 若主仓库设置了相对路径且新 Worktree 中不存在该目录，通过 worktreeConfig 指向主仓库绝对路径。
func ConfigureGitHooks(ctx context.Context, mainRoot, wtPath string) string {
	hooksPathRaw, err := gitOutput(ctx, mainRoot, "config", "--get", "core.hooksPath")
	if err != nil {
		return "" // 未设置 core.hooksPath：Git Worktree 原生共享 commonDir/hooks
	}
	hooksPath := strings.TrimSpace(hooksPathRaw)
	if hooksPath == "" || filepath.IsAbs(hooksPath) {
		return ""
	}
	wtTarget := filepath.Join(wtPath, hooksPath)
	if _, err := os.Stat(wtTarget); err == nil {
		return "" // 相对路径目录已随 Git 检出存在于新 Worktree
	}
	mainTarget := filepath.Join(mainRoot, hooksPath)
	if _, err := os.Stat(mainTarget); err != nil {
		return "" // 主仓库中也不存在，无需配置
	}
	absMainHooks := canonicalPath(mainTarget)
	if _, err := gitOutput(ctx, mainRoot, "config", "extensions.worktreeConfig", "true"); err != nil {
		return fmt.Sprintf("开启 Git worktreeConfig 失败（已跳过 core.hooksPath 适配）: %v", err)
	}
	if _, err := gitOutput(ctx, wtPath, "config", "--worktree", "core.hooksPath", absMainHooks); err != nil {
		return fmt.Sprintf("配置 Worktree core.hooksPath 失败（Git 版本可能过旧）: %v", err)
	}
	return ""
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, gitCmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", append([]string{"-C", dir}, args...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg != "" {
			return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
		}
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.String(), nil
}

// canonicalPath 返回尽量解析符号链接后的绝对干净路径；路径不存在时解析最近存在祖先。
func canonicalPath(p string) string {
	if p == "" {
		return ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(real)
	}
	var tail []string
	cur := abs
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(abs)
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{real}, tail...)
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
