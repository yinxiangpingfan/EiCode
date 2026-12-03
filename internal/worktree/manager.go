package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"eicode/internal/logx"
)

// CleanupMode 表示退出或删除 Worktree 时的清理方式。
type CleanupMode string

const (
	CleanupRemoved    CleanupMode = "removed"
	CleanupKept       CleanupMode = "kept"
	CleanupBranchKept CleanupMode = "branch_kept"
)

// Active 表示当前进程正处于并持锁的托管 Worktree。
type Active struct {
	Name           string
	Path           string
	Branch         string
	BaseCommit     string
	OriginalCwd    string
	OriginalBranch string
}

// EnterResult 描述进入或恢复 Worktree 的结果与初始化告警。
type EnterResult struct {
	Active        Active
	Reused        bool // 是否复用了已存在的 Worktree 目录
	CreatedDir    bool // 本次 Enter 是否新建了 Worktree 目录
	CreatedBranch bool // 本次 Enter 是否新建了 Git 分支
	Init          InitReport
	Warnings      []string
}

// ExitResult 描述退出 Worktree 的结果。
type ExitResult struct {
	Name        string
	Branch      string
	Path        string
	Cleanup     CleanupMode
	RestoredCwd string
}

// Info 用于 /worktree list 展示单条托管 Worktree 的状态快照。
type Info struct {
	Name           string
	Path           string
	Branch         string
	BaseCommit     string
	OriginalBranch string
	CreatedAt      time.Time
	LastActiveAt   time.Time
	Active         bool
	LockedByOther  bool
	Status         Status
	Missing        bool
}

// PruneReport 汇报一次过期惰性清理的成果与跳过原因。
type PruneReport struct {
	StaleDays int
	Removed   []string
	Skipped   map[string]string
}

// Manager 负责单一 Git 主仓库内全部托管 Worktree 的生命周期与文件锁管理。
type Manager struct {
	mu                sync.Mutex
	repo              RepoInfo
	startCwd          string
	userConfigPath    string
	trusted           func() bool
	now               func() time.Time
	startedInWorktree bool

	active     *Active
	activeLock *Lock

	onPruneBeforeLock         func(name string) // 仅用于单元测试模拟加锁前竞态窗口
	onPruneAfterHeadRead      func(name string) // 仅用于单元测试模拟 HEAD 读取后、ahead 核验前的竞态窗口
	onEnterExistingBeforeLock func(name string) // 仅用于单元测试模拟复用取锁前竞态窗口
	onExitAfterRemoveDir      func(name string) // 仅用于单元测试模拟目录删除后、分支确认前的取消窗口
	onRemoveAfterDir          func(name string) // 仅用于单元测试模拟 /wt remove 目录删除后、删分支前的竞态窗口
}

// NewManager 构造主仓库的 Worktree Manager；非 Git 目录返回 ErrNotGitRepo。
func NewManager(ctx context.Context, cwd, userConfigPath string, trusted func() bool) (*Manager, error) {
	info, err := DetectRepo(ctx, cwd)
	if err != nil {
		return nil, err
	}
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		absCwd = cwd
	}
	return &Manager{
		repo:              info,
		startCwd:          canonicalPath(absCwd),
		userConfigPath:    userConfigPath,
		trusted:           trusted,
		now:               time.Now,
		startedInWorktree: info.IsWorktree,
	}, nil
}

// MainRoot 返回主仓库工作树根目录。
func (m *Manager) MainRoot() string { return m.repo.MainRoot }

// CommonDir 返回公共 .git 目录。
func (m *Manager) CommonDir() string { return m.repo.CommonDir }

// StartedInWorktree 报告进程启动时本身是否就位于外部或子 Worktree 目录中。
func (m *Manager) StartedInWorktree() bool { return m.startedInWorktree }

// Active 返回当前活跃的托管 Worktree 副本（不在 Worktree 中时返回 nil）。
func (m *Manager) Active() *Active {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil {
		return nil
	}
	cp := *m.active
	return &cp
}

func (m *Manager) isTrusted() bool {
	return m.trusted != nil && m.trusted()
}

func (m *Manager) currentTime() time.Time {
	if m.now != nil {
		return m.now().UTC()
	}
	return time.Now().UTC()
}

func (m *Manager) projectConfigPath() string {
	return filepath.Join(m.repo.MainRoot, ".eicode", "worktree.yaml")
}

// Enter 创建并进入新的托管 Worktree，或进入已存在的空闲同名托管 Worktree。
// 省略 name 时自动生成唯一短名。禁止在 Worktree 内嵌套调用。
func (m *Manager) Enter(ctx context.Context, name, createdBy string) (*EnterResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.startedInWorktree || m.active != nil {
		return nil, ErrNestedWorktree
	}
	now := m.currentTime()
	if strings.TrimSpace(name) == "" {
		gen, err := GenerateName(m.repo.MainRoot, now)
		if err != nil {
			return nil, err
		}
		name = gen
	}
	wtPath, err := ManagedPath(m.repo.MainRoot, name)
	if err != nil {
		return nil, err
	}
	branch := BranchName(name)
	if err := CheckBranchName(ctx, m.repo.MainRoot, branch); err != nil {
		return nil, err
	}
	registered, err := ListRegistered(ctx, m.repo.MainRoot)
	if err != nil {
		return nil, err
	}

	canonTarget := canonicalPath(wtPath)
	// 情况 1：同名托管 Worktree 已存在且已登记 → 取锁后重新核验目录与登记并复用进入
	if reg, exists := registered[canonTarget]; exists && !reg.Prunable {
		if _, statErr := os.Stat(wtPath); statErr == nil {
			return m.enterExistingLocked(ctx, name, wtPath, now)
		}
	}

	// 检查目标目录是否已被非 Worktree 文件/目录占用
	if _, statErr := os.Lstat(wtPath); statErr == nil {
		return nil, fmt.Errorf("目标路径 %s 已存在但不是已登记的 Git Worktree", wtPath)
	}
	// 检查同名本地分支是否已被其他 Worktree 检出
	for _, reg := range registered {
		if reg.Branch == branch && !reg.Prunable {
			return nil, fmt.Errorf("分支 %s 已被其他 Worktree（%s）检出", branch, reg.Path)
		}
	}

	// 写入 .git/info/exclude（零污染，不改 .gitignore）
	if err := EnsureInfoExclude(m.repo.CommonDir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(WorktreesRoot(m.repo.MainRoot), 0o755); err != nil {
		return nil, fmt.Errorf("创建 Worktree 根目录失败: %w", err)
	}
	lock, err := tryAcquireLock(m.repo.MainRoot, name)
	if err != nil {
		return nil, err
	}

	origBranch := CurrentBranch(ctx, m.repo.MainRoot)
	mainHead, err := HeadCommit(ctx, m.repo.MainRoot)
	if err != nil {
		lock.Release()
		return nil, err
	}

	reusedBranch, err := checkBranchExists(ctx, m.repo.MainRoot, branch)
	if err != nil {
		lock.Release()
		return nil, err
	}
	var addArgs []string
	if reusedBranch {
		addArgs = []string{"worktree", "add", wtPath, branch}
	} else {
		addArgs = []string{"worktree", "add", "-b", branch, wtPath}
	}
	if _, err := gitOutput(ctx, m.repo.MainRoot, addArgs...); err != nil {
		lock.Release()
		return nil, fmt.Errorf("创建 Worktree 失败: %w", err)
	}

	baseCommit := mainHead
	if reusedBranch {
		// 复用已有分支（如选 b 保留分支后同名重入）绝不能以保留分支顶端或主仓库 detached HEAD 作新基线：
		// 仅从已验证存在的原元数据 base_commit 或主仓库持久分支（非 detached HEAD 且非目标分支本身）的 merge-base 推导，
		// 无法验证时留空（触发 AheadUnknown）以禁止自动删分支。
		baseCommit = ""
		if oldMeta, err := readMetadata(m.repo.MainRoot, name); err == nil && commitExists(ctx, m.repo.MainRoot, oldMeta.BaseCommit) {
			baseCommit = oldMeta.BaseCommit
		} else if origBranch != "" && origBranch != branch {
			if mainBranchCommit, err := resolveBranchCommit(ctx, m.repo.MainRoot, origBranch); err == nil {
				baseCommit = mergeBase(ctx, m.repo.MainRoot, mainBranchCommit, branch)
			}
		}
	} else if newHead, err := HeadCommit(ctx, wtPath); err == nil && newHead != "" {
		baseCommit = newHead
	}

	cfg, cfgWarnings := LoadConfig(m.userConfigPath, m.projectConfigPath(), m.isTrusted())
	initRep := InitWorkspace(ctx, m.repo.MainRoot, wtPath, name, cfg)
	var warnings []string
	warnings = append(warnings, cfgWarnings...)
	warnings = append(warnings, initRep.Warnings...)
	if hookWarn := ConfigureGitHooks(ctx, m.repo.MainRoot, wtPath); hookWarn != "" {
		warnings = append(warnings, hookWarn)
	}

	meta := Metadata{
		Name:           name,
		Path:           canonicalPath(wtPath),
		Branch:         branch,
		BaseCommit:     baseCommit,
		OriginalBranch: origBranch,
		CreatedAt:      now,
		LastActiveAt:   now,
		CreatedBy:      createdBy,
	}
	if err := writeMetadata(m.repo.MainRoot, meta); err != nil {
		warnings = append(warnings, fmt.Sprintf("写入 Worktree 元数据失败: %v", err))
	}

	act := Active{
		Name:           name,
		Path:           canonicalPath(wtPath),
		Branch:         branch,
		BaseCommit:     baseCommit,
		OriginalCwd:    m.repo.MainRoot,
		OriginalBranch: origBranch,
	}
	m.active = &act
	m.activeLock = lock
	logx.Usage().Info("worktree enter", "name", name, "branch", branch, "path", act.Path)
	return &EnterResult{
		Active:        act,
		Reused:        false,
		CreatedDir:    true,
		CreatedBranch: !reusedBranch,
		Init:          initRep,
		Warnings:      warnings,
	}, nil
}

func (m *Manager) enterExistingLocked(ctx context.Context, name, wtPath string, now time.Time) (*EnterResult, error) {
	if m.onEnterExistingBeforeLock != nil {
		m.onEnterExistingBeforeLock(name)
	}
	lock, err := tryAcquireLock(m.repo.MainRoot, name)
	if err != nil {
		return nil, err
	}
	// 取得同名锁后重新核验目录存在性与 Git Worktree 登记，防止预检后被他进程清理留下失效目标。
	if _, statErr := os.Stat(wtPath); statErr != nil {
		lock.Release()
		if errors.Is(statErr, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, name)
		}
		return nil, statErr
	}
	registered, err := ListRegistered(ctx, m.repo.MainRoot)
	if err != nil {
		lock.Release()
		return nil, err
	}
	canonTarget := canonicalPath(wtPath)
	reg, ok := registered[canonTarget]
	if !ok || reg.Prunable {
		lock.Release()
		return nil, fmt.Errorf("路径 %s 未登记为当前仓库的有效 Git Worktree", wtPath)
	}

	branch := reg.Branch
	if branch == "" && !reg.Detached {
		branch = BranchName(name)
	}
	origBranch := CurrentBranch(ctx, m.repo.MainRoot)
	meta, err := readMetadata(m.repo.MainRoot, name)
	if err != nil {
		// 元数据丢失时保守留空 BaseCommit，避免把已有新提交误判为 ahead=0。
		meta = Metadata{
			Name:           name,
			Path:           canonTarget,
			Branch:         branch,
			BaseCommit:     "",
			OriginalBranch: origBranch,
			CreatedAt:      now,
		}
	}
	meta.Path = canonTarget
	meta.Branch = branch
	meta.LastActiveAt = now
	var warnings []string
	if err := writeMetadata(m.repo.MainRoot, meta); err != nil {
		warnings = append(warnings, fmt.Sprintf("更新 Worktree 元数据失败: %v", err))
	}
	act := Active{
		Name:           name,
		Path:           meta.Path,
		Branch:         branch,
		BaseCommit:     meta.BaseCommit,
		OriginalCwd:    m.repo.MainRoot,
		OriginalBranch: origBranch,
	}
	m.active = &act
	m.activeLock = lock
	logx.Usage().Info("worktree enter (reused)", "name", name, "branch", branch, "path", act.Path)
	return &EnterResult{
		Active:        act,
		Reused:        true,
		CreatedDir:    false,
		CreatedBranch: false,
		Warnings:      warnings,
	}, nil
}

// Restore 在会话恢复（启动自动恢复 / --resume / /resume）时执行三重身份核验并切入目标 Worktree：
//  1. 规范化路径位于当前主仓库托管根 .eicode/worktrees/ 内；
//  2. 在主仓库 git worktree list --porcelain 中合法登记且目录真实存在；
//  3. 成功非阻塞获取（或已持有并经重新核验的）.meta/<name>.lock 独占锁。
func (m *Manager) Restore(ctx context.Context, name, recordedPath string) (*EnterResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.startedInWorktree {
		return nil, ErrNestedWorktree
	}
	expectedPath, err := ManagedPath(m.repo.MainRoot, name)
	if err != nil {
		if m.active != nil && m.active.Name == name {
			m.releaseActiveNoTouchLocked()
		}
		return nil, err
	}
	canonExpected := canonicalPath(expectedPath)

	// 即使当前进程已持有同名锁，仍必须按契约重新核验归档路径、目录存在性与 Git 登记，
	// 防止目录被外部删除或归档路径伪造后继续在失效目录中工作。
	if m.active != nil && m.active.Name == name {
		if recordedPath != "" && canonicalPath(recordedPath) != canonExpected {
			m.releaseActiveNoTouchLocked()
			return nil, fmt.Errorf("记录的 Worktree 路径 %s 不属于当前主仓库托管目录", recordedPath)
		}
		if _, statErr := os.Stat(expectedPath); statErr != nil {
			m.releaseActiveNoTouchLocked()
			if errors.Is(statErr, os.ErrNotExist) {
				return nil, fmt.Errorf("%w: %s", ErrNotFound, name)
			}
			return nil, statErr
		}
		registered, regErr := ListRegistered(ctx, m.repo.MainRoot)
		if regErr != nil {
			m.releaseActiveNoTouchLocked()
			return nil, regErr
		}
		reg, ok := registered[canonExpected]
		if !ok || reg.Prunable {
			m.releaseActiveNoTouchLocked()
			return nil, fmt.Errorf("路径 %s 未登记为当前仓库的有效 Git Worktree", expectedPath)
		}
		if reg.Detached {
			m.active.Branch = ""
		} else if reg.Branch != "" {
			m.active.Branch = reg.Branch
		}
		m.touchLocked(name)
		return &EnterResult{Active: *m.active, Reused: true}, nil
	}
	if m.active != nil {
		return nil, ErrNestedWorktree
	}
	if recordedPath != "" && canonicalPath(recordedPath) != canonExpected {
		return nil, fmt.Errorf("记录的 Worktree 路径 %s 不属于当前主仓库托管目录", recordedPath)
	}
	if _, err := os.Stat(expectedPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, name)
		}
		return nil, err
	}
	registered, err := ListRegistered(ctx, m.repo.MainRoot)
	if err != nil {
		return nil, err
	}
	reg, ok := registered[canonExpected]
	if !ok || reg.Prunable {
		return nil, fmt.Errorf("路径 %s 未登记为当前仓库的有效 Git Worktree", expectedPath)
	}
	return m.enterExistingLocked(ctx, name, expectedPath, m.currentTime())
}

func (m *Manager) releaseActiveNoTouchLocked() {
	if m.activeLock != nil {
		m.activeLock.Release()
		m.activeLock = nil
	}
	m.active = nil
}

// TouchActive 原子刷新当前活跃 Worktree 的 last_active_at 心跳（如 TurnDone 时调用）。
func (m *Manager) TouchActive() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil {
		return
	}
	m.touchLocked(m.active.Name)
}

func (m *Manager) touchLocked(name string) {
	meta, err := readMetadata(m.repo.MainRoot, name)
	if err != nil {
		return
	}
	meta.LastActiveAt = m.currentTime()
	if err := writeMetadata(m.repo.MainRoot, meta); err != nil {
		logx.Dev().Info("刷新 worktree 心跳失败", "name", name, "err", err.Error())
	}
}

// ReleaseActive 释放当前持有的 Worktree 独占锁并刷新心跳，但不删除目录或分支。
// 用于切换会话或进程退出静默保留场景。
func (m *Manager) ReleaseActive() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil {
		return
	}
	m.touchLocked(m.active.Name)
	if m.activeLock != nil {
		m.activeLock.Release()
		m.activeLock = nil
	}
	m.active = nil
}

// InspectActive 检查当前活跃 Worktree 的未提交改动与新提交数。
func (m *Manager) InspectActive(ctx context.Context) (Status, error) {
	m.mu.Lock()
	if m.active == nil {
		m.mu.Unlock()
		return Status{}, errors.New("当前不在任何托管 Worktree 中")
	}
	act := *m.active
	m.mu.Unlock()
	st, err := InspectStatus(ctx, act.Path, act.BaseCommit)
	if err != nil {
		return Status{}, err
	}
	// 若目录内已切换到非托管分支（不再是 eicode/<name>）或 detached HEAD，即使工作区干净且与基线同提交，
	// 也必须禁止自动清理，强制走人工确认或静默保留。
	if CurrentBranch(ctx, act.Path) != BranchName(act.Name) && !st.HasChanges() {
		st.AheadUnknown = true
	}
	return st, nil
}

// TargetInfo 描述经 Git 与文件锁核验后的托管 Worktree 删除目标信息。
type TargetInfo struct {
	Name          string
	Path          string
	Branch        string // 经 Git 核验的当前检出分支（detached HEAD 时为空，表示不删分支）
	Head          string // 经 Git 核验的当前 HEAD 提交 ID（未注册/目录缺失时若分支存在则取分支 tip）
	LockedByOther bool
	Status        Status
}

func resolveTargetBranch(reg RegisteredWorktree, isReg bool, meta Metadata, metaErr error, name string) string {
	if isReg {
		if reg.Branch != "" {
			return reg.Branch
		}
		if reg.Detached {
			return ""
		}
	}
	if metaErr == nil && meta.Branch != "" {
		return meta.Branch
	}
	return BranchName(name)
}

func resolveTargetHead(ctx context.Context, mainRoot string, reg RegisteredWorktree, isReg bool, branch string) string {
	if isReg && reg.Head != "" {
		return reg.Head
	}
	if branch != "" {
		if sha, err := resolveBranchCommit(ctx, mainRoot, branch); err == nil {
			return sha
		}
	}
	return ""
}

func shortCommit(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	if sha == "" {
		return "none"
	}
	return sha
}

func displayTargetBranch(branch string) string {
	if branch == "" {
		return "detached HEAD"
	}
	return branch
}

// Inspect 检查指定托管 Worktree 的状态。
func (m *Manager) Inspect(ctx context.Context, name string) (Status, error) {
	info, err := m.InspectTarget(ctx, name)
	if err != nil {
		return Status{}, err
	}
	return info.Status, nil
}

// InspectTarget 核验指定托管 Worktree 的实际 Git 分支、HEAD 提交 ID、跨进程占用锁状态与改动摘要。
func (m *Manager) InspectTarget(ctx context.Context, name string) (TargetInfo, error) {
	m.mu.Lock()
	activeName := ""
	if m.active != nil {
		activeName = m.active.Name
	}
	m.mu.Unlock()
	if activeName == name {
		return TargetInfo{}, fmt.Errorf("Worktree %s 当前正在使用中，请先执行 /worktree exit", name)
	}
	wtPath, err := ManagedPath(m.repo.MainRoot, name)
	if err != nil {
		return TargetInfo{}, err
	}
	registered, err := ListRegistered(ctx, m.repo.MainRoot)
	if err != nil {
		return TargetInfo{}, err
	}
	canonTarget := canonicalPath(wtPath)
	reg, isReg := registered[canonTarget]
	_, statErr := os.Lstat(wtPath)
	meta, metaErr := readMetadata(m.repo.MainRoot, name)
	if !isReg && errors.Is(statErr, os.ErrNotExist) && errors.Is(metaErr, os.ErrNotExist) {
		return TargetInfo{}, fmt.Errorf("%w: %s", ErrNotFound, name)
	}

	branch := resolveTargetBranch(reg, isReg, meta, metaErr, name)
	head := resolveTargetHead(ctx, m.repo.MainRoot, reg, isReg, branch)
	info := TargetInfo{
		Name:   name,
		Path:   wtPath,
		Branch: branch,
		Head:   head,
	}

	lock, lockErr := tryAcquireLock(m.repo.MainRoot, name)
	if lockErr != nil {
		if errors.Is(lockErr, ErrLocked) {
			info.LockedByOther = true
			return info, nil
		}
		return TargetInfo{}, lockErr
	}
	lock.Release()

	if statErr == nil {
		base := ""
		if metaErr == nil {
			base = meta.BaseCommit
		}
		st, err := InspectStatus(ctx, wtPath, base)
		if err != nil {
			return TargetInfo{}, err
		}
		// 若目录内已切换到非托管分支（不再是 eicode/<name>）或 detached HEAD，即使工作区干净且与基线同提交，
		// 也必须标记状态不可自动清理，强制走人工确认卡展示真实目标分支与 HEAD。
		if branch != BranchName(name) && !st.HasChanges() {
			st.AheadUnknown = true
		}
		info.Status = st
	} else if branch != "" {
		// 目录已被外部删除（如 git worktree remove）但 EiCode 元数据与分支残留：分支上的提交未经任何核验，
		// 可能有未合并内容（旧 git branch -d 也会拒绝），必须强制走人工确认卡，绝不能无卡自动删分支。
		info.Status = Status{AheadUnknown: true}
	}
	return info, nil
}

// ExitVerified 以确认卡快照为前置条件退出当前活跃 Worktree：在 Manager 锁内重新核验实际检出分支与 HEAD，
// 与 expectedBranch/expectedHead 任一不一致时返回 ErrTargetChanged 且不执行任何删除（由 TUI 重新弹卡确认）。
func (m *Manager) ExitVerified(ctx context.Context, mode CleanupMode, force bool, expectedBranch, expectedHead string) (*ExitResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil {
		return nil, errors.New("当前不在任何托管 Worktree 中")
	}
	curBranch := CurrentBranch(ctx, m.active.Path)
	curHead, err := HeadCommit(ctx, m.active.Path)
	if err != nil {
		return nil, fmt.Errorf("退出前读取 Worktree HEAD 失败: %w", err)
	}
	if curBranch != expectedBranch || curHead != expectedHead {
		return nil, fmt.Errorf("%w: 预期 %s (%s)，实际 %s (%s）",
			ErrTargetChanged,
			displayTargetBranch(expectedBranch), shortCommit(expectedHead),
			displayTargetBranch(curBranch), shortCommit(curHead))
	}
	// 已核验的快照必须贯穿删除路径：exitLocked 删目录前复核、并以该 head 作为分支删除的 CAS 操作数，
	// 绝不在中途重新读取并采用新值。
	return m.exitLockedVerified(ctx, mode, force, verifiedTarget{branch: curBranch, head: curHead})
}

// verifiedTarget 表示已经核验、必须贯穿删除路径的 (branch, head) 快照。
type verifiedTarget struct {
	branch string
	head   string
}

// Exit 退出当前活跃 Worktree 并按 mode 处理目录与分支。
func (m *Manager) Exit(ctx context.Context, mode CleanupMode, force bool) (*ExitResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.exitLocked(ctx, mode, force)
}

// exitLocked 是 Exit/ExitVerified 的共享实现，调用方必须已持有 m.mu。
func (m *Manager) exitLocked(ctx context.Context, mode CleanupMode, force bool) (*ExitResult, error) {
	return m.exitLockedVerified(ctx, mode, force, verifiedTarget{})
}

// exitLockedVerified 是 Exit/ExitVerified 的共享实现；verified 非空时表示删除目标已经确认卡核验，
// 删目录前若实际检出与快照不一致必须中止，且分支删除固定使用 verified.head 作为 CAS 操作数。
func (m *Manager) exitLockedVerified(ctx context.Context, mode CleanupMode, force bool, verified verifiedTarget) (*ExitResult, error) {
	if m.active == nil {
		return nil, errors.New("当前不在任何托管 Worktree 中")
	}
	act := *m.active
	switch mode {
	case CleanupKept:
		act.Branch = CurrentBranch(ctx, act.Path)
		m.touchLocked(act.Name)
	case CleanupBranchKept:
		curBranch := CurrentBranch(ctx, act.Path)
		if curBranch == "" {
			return nil, fmt.Errorf("Worktree %s 当前处于 detached HEAD，没有关联分支可保留，请先为提交创建分支或显式强制删除", act.Name)
		}
		act.Branch = curBranch
		if err := removeWorktreeDir(ctx, m.repo.MainRoot, act.Path, force); err != nil {
			return nil, err
		}
		removeMetadata(m.repo.MainRoot, act.Name)
	case CleanupRemoved:
		// 删除目标以当前实际检出为准（与确认卡展示一致）：detached HEAD 时 Branch 置空、跳过删分支，
		// 避免用过期的 act.Branch 删掉卡片所示之外的分支。
		curBranch := CurrentBranch(ctx, act.Path)
		curHead, headErr := HeadCommit(ctx, act.Path)
		if headErr != nil {
			return nil, fmt.Errorf("退出前读取 Worktree HEAD 失败: %w", headErr)
		}
		// 已核验快照存在时：删目录前复核，任一不一致即中止，绝不用新值替换删除操作数。
		if verified.branch != "" || verified.head != "" {
			if curBranch != verified.branch || curHead != verified.head {
				return nil, fmt.Errorf("%w: 预期 %s (%s)，实际 %s (%s）",
					ErrTargetChanged,
					displayTargetBranch(verified.branch), shortCommit(verified.head),
					displayTargetBranch(curBranch), shortCommit(curHead))
			}
			// 分支删除的 CAS 操作数固定为已核验的 head。
			curHead = verified.head
		}
		if !force {
			if curBranch != BranchName(act.Name) {
				return nil, fmt.Errorf("Worktree %s 当前检出 %s（非托管分支 %s），已取消自动清理", act.Name, displayTargetBranch(curBranch), BranchName(act.Name))
			}
			st, err := InspectStatus(ctx, act.Path, act.BaseCommit)
			if err != nil {
				return nil, fmt.Errorf("退出前核验 Worktree 状态失败: %w", err)
			}
			if st.HasChanges() {
				return nil, fmt.Errorf("Worktree %s 存在未提交改动或新提交，已取消自动清理", act.Name)
			}
		}
		act.Branch = curBranch
		if err := removeWorktreeDir(ctx, m.repo.MainRoot, act.Path, force); err != nil {
			return nil, err
		}
		removeMetadata(m.repo.MainRoot, act.Name)
		if m.onExitAfterRemoveDir != nil {
			m.onExitAfterRemoveDir(act.Name)
		}
		var branchErr error
		if act.Branch != "" {
			// 目录已删除，使用独立有界上下文；以删除前确认的 HEAD 为原子前置条件删除分支，
			// 分支在目录删除后被其他 Git 进程推进时保留并报告。
			branchCtx, cancelBranch := detachedBranchCtx(ctx)
			defer cancelBranch()
			branchErr = deleteBranchAtCommit(branchCtx, m.repo.MainRoot, act.Branch, curHead)
		}
		if branchErr != nil {
			// 目录已删除，必须先清理活跃状态与锁，避免留下指向已删除目录的僵尸状态；
			// 同时返回已降级为 branch_kept 的 ExitResult 供上层落盘退出记录与提示用户。
			m.releaseActiveNoTouchLocked()
			return &ExitResult{
				Name:        act.Name,
				Branch:      act.Branch,
				Path:        act.Path,
				Cleanup:     CleanupBranchKept,
				RestoredCwd: m.repo.MainRoot,
			}, branchErr
		}
	default:
		return nil, fmt.Errorf("未知清理模式 %q", mode)
	}
	if m.activeLock != nil {
		m.activeLock.Release()
		m.activeLock = nil
	}
	m.active = nil
	logx.Usage().Info("worktree exit", "name", act.Name, "cleanup", string(mode))
	return &ExitResult{
		Name:        act.Name,
		Branch:      act.Branch,
		Path:        act.Path,
		Cleanup:     mode,
		RestoredCwd: m.repo.MainRoot,
	}, nil
}

// Remove 删除指定的非活跃托管 Worktree（当前活跃或被他进程锁定时拒绝）。
func (m *Manager) Remove(ctx context.Context, name string, mode CleanupMode, force bool) error {
	return m.removeInternal(ctx, name, "", "", false, mode, force)
}

// RemoveVerified 在持有独占锁后核验实际目标分支与 HEAD 提交 ID 均与用户确认快照一致再执行删除；
// 若目标分支或 HEAD 提交在确认后发生变化则返回 ErrTargetChanged，不做任何破坏性操作。
func (m *Manager) RemoveVerified(ctx context.Context, name, expectedBranch, expectedHead string, mode CleanupMode, force bool) error {
	return m.removeInternal(ctx, name, expectedBranch, expectedHead, true, mode, force)
}

func (m *Manager) removeInternal(ctx context.Context, name, expectedBranch, expectedHead string, checkExpected bool, mode CleanupMode, force bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if mode != CleanupRemoved && mode != CleanupBranchKept {
		return fmt.Errorf("Remove 不支持清理模式 %q", mode)
	}
	if m.active != nil && m.active.Name == name {
		return fmt.Errorf("Worktree %s 当前正在使用中，请先执行 /worktree exit", name)
	}
	wtPath, err := ManagedPath(m.repo.MainRoot, name)
	if err != nil {
		return err
	}
	preReg, err := ListRegistered(ctx, m.repo.MainRoot)
	if err != nil {
		return err
	}
	canonTarget := canonicalPath(wtPath)
	_, preIsReg := preReg[canonTarget]
	_, preStatErr := os.Lstat(wtPath)
	_, preMetaErr := readMetadata(m.repo.MainRoot, name)
	if !preIsReg && errors.Is(preStatErr, os.ErrNotExist) && errors.Is(preMetaErr, os.ErrNotExist) {
		return fmt.Errorf("%w: %s", ErrNotFound, name)
	}

	lock, err := tryAcquireLock(m.repo.MainRoot, name)
	if err != nil {
		return err
	}
	defer lock.Release()

	registered, err := ListRegistered(ctx, m.repo.MainRoot)
	if err != nil {
		return err
	}
	reg, isReg := registered[canonTarget]
	_, statErr := os.Lstat(wtPath)
	meta, metaErr := readMetadata(m.repo.MainRoot, name)
	if !isReg && errors.Is(statErr, os.ErrNotExist) && errors.Is(metaErr, os.ErrNotExist) {
		return fmt.Errorf("%w: %s", ErrNotFound, name)
	}

	branch := resolveTargetBranch(reg, isReg, meta, metaErr, name)
	head := resolveTargetHead(ctx, m.repo.MainRoot, reg, isReg, branch)
	if checkExpected && (branch != expectedBranch || head != expectedHead) {
		return fmt.Errorf("%w: 预期 %s (%s)，实际 %s (%s)",
			ErrTargetChanged,
			displayTargetBranch(expectedBranch), shortCommit(expectedHead),
			displayTargetBranch(branch), shortCommit(head),
		)
	}
	if mode == CleanupBranchKept && branch == "" {
		return fmt.Errorf("Worktree %s 当前处于 detached HEAD，没有关联分支可保留，请先为提交创建分支或显式强制删除", name)
	}

	if mode == CleanupRemoved && !force {
		if statErr != nil && errors.Is(statErr, os.ErrNotExist) && branch != "" {
			// 目录已被外部删除但分支残留：分支提交未经核验，非 force 一律拒绝（需用户在确认卡上显式 d+y）。
			return fmt.Errorf("Worktree %s 目录已不存在但分支 %s 仍保留且未经核验，已拒绝自动删除；请在确认卡上显式确认", name, displayTargetBranch(branch))
		}
		if isReg || statErr == nil {
			if branch != BranchName(name) {
				return fmt.Errorf("Worktree %s 当前检出 %s，已取消自动清理", name, displayTargetBranch(branch))
			}
			base := ""
			if metaErr == nil {
				base = meta.BaseCommit
			}
			st, err := InspectStatus(ctx, wtPath, base)
			if err != nil {
				return fmt.Errorf("删除前核验 Worktree 状态失败: %w", err)
			}
			if st.HasChanges() {
				return fmt.Errorf("Worktree %s 存在未提交改动或新提交，已取消自动清理", name)
			}
		}
	}

	if isReg || statErr == nil {
		if err := removeWorktreeDir(ctx, m.repo.MainRoot, wtPath, force); err != nil {
			return err
		}
	}
	if m.onRemoveAfterDir != nil {
		m.onRemoveAfterDir(name)
	}
	branchCtx, cancelBranch := detachedBranchCtx(ctx)
	defer cancelBranch()
	if mode == CleanupRemoved && branch != "" {
		// 目录删除后以锁内核验的 head 为原子前置条件删除分支：其他 Git 进程不受 EiCode 目录锁约束，
		// 若分支在核验后被推进，CAS 拒绝并保留分支（目录已删，由调用方按部分清理落盘与提示）。
		if err := deleteBranchAtCommit(branchCtx, m.repo.MainRoot, branch, head); err != nil {
			if errors.Is(err, ErrBranchMoved) {
				removeMetadata(m.repo.MainRoot, name)
				_, _ = gitOutput(branchCtx, m.repo.MainRoot, "worktree", "prune")
				return fmt.Errorf("%w: 目录已删除，但分支 %s 保留", err, branch)
			}
			return err
		}
	}
	removeMetadata(m.repo.MainRoot, name)
	_, _ = gitOutput(branchCtx, m.repo.MainRoot, "worktree", "prune")
	logx.Usage().Info("worktree remove", "name", name, "mode", string(mode), "branch", branch)
	return nil
}

// SetPruneAfterHeadReadHookForTest 设置 Prune 在读取 HEAD 之后、ahead 核验之前的回调，仅供测试模拟并发竞态窗口。
func (m *Manager) SetPruneAfterHeadReadHookForTest(fn func(name string)) {
	m.onPruneAfterHeadRead = fn
}

// SetRemoveAfterDirHookForTest 设置 /wt remove 在目录删除后、删分支前的回调，仅供测试模拟并发竞态窗口。
func (m *Manager) SetRemoveAfterDirHookForTest(fn func(name string)) {
	m.onRemoveAfterDir = fn
}

// List 返回本仓库全部托管 Worktree 的状态快照（按名称排序）。
func (m *Manager) List(ctx context.Context) ([]Info, error) {
	m.mu.Lock()
	activeName := ""
	if m.active != nil {
		activeName = m.active.Name
	}
	m.mu.Unlock()

	registered, err := ListRegistered(ctx, m.repo.MainRoot)
	if err != nil {
		return nil, err
	}
	wtRoot := canonicalPath(WorktreesRoot(m.repo.MainRoot))

	byName := map[string]*Info{}
	// 1. 扫描 .meta/*.json
	if entries, err := os.ReadDir(MetaDir(m.repo.MainRoot)); err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			name := strings.TrimSuffix(e.Name(), ".json")
			if ValidateName(name) != nil {
				continue
			}
			meta, err := readMetadata(m.repo.MainRoot, name)
			if err != nil {
				continue
			}
			byName[name] = &Info{
				Name:           name,
				Path:           canonicalPath(filepath.Join(wtRoot, name)),
				Branch:         meta.Branch,
				BaseCommit:     meta.BaseCommit,
				OriginalBranch: meta.OriginalBranch,
				CreatedAt:      meta.CreatedAt,
				LastActiveAt:   meta.LastActiveAt,
			}
		}
	}
	// 2. 合并 git worktree list --porcelain 中位于托管根下的 Worktree
	for p, reg := range registered {
		if !isWithinDir(wtRoot, p) || p == wtRoot {
			continue
		}
		rel, err := filepath.Rel(wtRoot, p)
		if err != nil || strings.ContainsRune(rel, filepath.Separator) || ValidateName(rel) != nil {
			continue
		}
		it, ok := byName[rel]
		if !ok {
			it = &Info{Name: rel, Path: p, Branch: reg.Branch}
			byName[rel] = it
		}
		if reg.Detached {
			it.Branch = ""
		} else if reg.Branch != "" {
			it.Branch = reg.Branch
		}
	}

	out := make([]Info, 0, len(byName))
	for _, it := range byName {
		it.Active = it.Name == activeName
		if _, err := os.Stat(it.Path); err != nil {
			it.Missing = true
		} else {
			st, _ := InspectStatus(ctx, it.Path, it.BaseCommit)
			it.Status = st
		}
		if !it.Active {
			if lk, err := tryAcquireLock(m.repo.MainRoot, it.Name); err != nil {
				if errors.Is(err, ErrLocked) {
					it.LockedByOther = true
				}
			} else {
				lk.Release()
			}
		}
		out = append(out, *it)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Prune 按四条硬安全条件惰性清理过期的托管 Worktree（超时 + 无锁 + 干净 + 无新提交）。
func (m *Manager) Prune(ctx context.Context) PruneReport {
	cfg, _ := LoadConfig(m.userConfigPath, m.projectConfigPath(), m.isTrusted())
	rep := PruneReport{StaleDays: cfg.StaleDays, Skipped: map[string]string{}}
	defer func() {
		_, _ = gitOutput(ctx, m.repo.MainRoot, "worktree", "prune")
	}()
	if cfg.StaleDays <= 0 {
		return rep
	}

	now := m.currentTime()
	cutoff := time.Duration(cfg.StaleDays) * 24 * time.Hour

	m.mu.Lock()
	activeName := ""
	if m.active != nil {
		activeName = m.active.Name
	}
	m.mu.Unlock()

	entries, err := os.ReadDir(MetaDir(m.repo.MainRoot))
	if err != nil {
		return rep
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".json")
		if ValidateName(name) != nil {
			continue
		}
		meta, err := readMetadata(m.repo.MainRoot, name)
		if err != nil {
			rep.Skipped[name] = "元数据不可读"
			continue
		}
		// 条件 1：超时
		if meta.LastActiveAt.IsZero() || now.Sub(meta.LastActiveAt) <= cutoff {
			rep.Skipped[name] = "未超期"
			continue
		}
		// 条件 2：无人占用
		if name == activeName {
			rep.Skipped[name] = "当前会话正在使用"
			continue
		}
		if m.onPruneBeforeLock != nil {
			m.onPruneBeforeLock(name)
		}
		lk, err := tryAcquireLock(m.repo.MainRoot, name)
		if err != nil {
			rep.Skipped[name] = "正被其他进程占用"
			continue
		}
		func() {
			defer lk.Release()
			// 加锁后重新核验本进程活跃状态与锁内最新元数据，防止加锁前间隙被他进程恢复并刷新心跳。
			m.mu.Lock()
			isActive := m.active != nil && m.active.Name == name
			m.mu.Unlock()
			if isActive {
				rep.Skipped[name] = "当前会话正在使用"
				return
			}
			lockedMeta, err := readMetadata(m.repo.MainRoot, name)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					rep.Skipped[name] = "已被其他进程清理"
				} else {
					rep.Skipped[name] = "元数据不可读"
				}
				return
			}
			// 锁内重新核验条件 1：超时
			if lockedMeta.LastActiveAt.IsZero() || m.currentTime().Sub(lockedMeta.LastActiveAt) <= cutoff {
				rep.Skipped[name] = "未超期"
				return
			}
			wtPath, err := ManagedPath(m.repo.MainRoot, name)
			if err != nil {
				rep.Skipped[name] = "路径非法"
				return
			}
			if _, statErr := os.Stat(wtPath); errors.Is(statErr, os.ErrNotExist) {
				// 目录已不存在：仅回收失效元数据（分支保留以免误删历史提交）
				removeMetadata(m.repo.MainRoot, name)
				rep.Removed = append(rep.Removed, name)
				return
			}
			// 安全兜底：已切换到非托管分支或 detached HEAD 时绝不自动清理。
			if curBranch := CurrentBranch(ctx, wtPath); curBranch != BranchName(name) {
				rep.Skipped[name] = fmt.Sprintf("当前检出 %s（非托管分支）", displayTargetBranch(curBranch))
				return
			}
			// 先读 HEAD，再用这个精确 SHA 计算 ahead：CAS 操作数必须就是经过 ahead 检查的那个提交，
			// 否则 ahead 检查与 HeadCommit 之间落地的新提交会成为未经检查的删除依据。
			lockedHead, headErr := HeadCommit(ctx, wtPath)
			if headErr != nil || lockedHead == "" {
				rep.Skipped[name] = "读取 HEAD 失败"
				return
			}
			if m.onPruneAfterHeadRead != nil {
				m.onPruneAfterHeadRead(name)
			}
			base := lockedMeta.BaseCommit
			if base == "" {
				rep.Skipped[name] = "存在新提交或基线未知"
				return
			}
			ahead, aheadErr := commitsBetween(ctx, wtPath, base, lockedHead)
			if aheadErr != nil || ahead != 0 {
				rep.Skipped[name] = "存在新提交或基线未知"
				return
			}
			st, err := InspectStatus(ctx, wtPath, base) // 只取 Dirty；ahead 已用精确 SHA 单独核验
			if err != nil {
				rep.Skipped[name] = "状态检查失败"
				return
			}
			// 条件 3：工作区干净
			if st.Dirty {
				rep.Skipped[name] = "存在未提交改动或未追踪文件"
				return
			}
			// 执行前复核：HEAD 已被推进或已切到其他分支，则本次检查作废。
			if curBranch := CurrentBranch(ctx, wtPath); curBranch != BranchName(name) {
				rep.Skipped[name] = fmt.Sprintf("当前检出 %s（非托管分支）", displayTargetBranch(curBranch))
				return
			}
			if curHead, _ := HeadCommit(ctx, wtPath); curHead != lockedHead {
				rep.Skipped[name] = "HEAD 在检查期间已变化"
				return
			}
			if err := removeWorktreeDir(ctx, m.repo.MainRoot, wtPath, false); err != nil {
				logx.Dev().Info("惰性清理 worktree 目录失败", "name", name, "err", err.Error())
				rep.Skipped[name] = "删除目录失败"
				return
			}
			branch := BranchName(name)
			branchCtx, cancelBranch := detachedBranchCtx(ctx)
			if err := deleteBranchAtCommit(branchCtx, m.repo.MainRoot, branch, lockedHead); err != nil {
				// 分支已不存在属正常；仍存在但已变动则保留并记日志。
				if branchExists(branchCtx, m.repo.MainRoot, branch) {
					logx.Dev().Info("惰性清理 worktree 分支已保留", "name", name, "branch", branch, "err", err.Error())
				}
			}
			cancelBranch()
			removeMetadata(m.repo.MainRoot, name)
			rep.Removed = append(rep.Removed, name)
			logx.Usage().Info("worktree pruned", "name", name)
		}()
	}
	sort.Strings(rep.Removed)
	return rep
}

func detachedBranchCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		return context.WithTimeout(context.Background(), gitCmdTimeout)
	}
	return context.WithTimeout(context.WithoutCancel(ctx), gitCmdTimeout)
}

func removeWorktreeDir(ctx context.Context, mainRoot, wtPath string, force bool) error {
	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	args = append(args, wtPath)
	if _, err := gitOutput(ctx, mainRoot, args...); err != nil {
		// 若已不在 git worktree 登记里，尝试仅在托管目录下安全删除目录
		if _, statErr := os.Stat(wtPath); errors.Is(statErr, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("删除 Worktree 目录失败: %w", err)
	}
	return nil
}

// ErrBranchMoved 表示分支在确认后被其他 Git 进程推进或正处于检出/bisect 占用状态，已确认的 SHA 不再匹配，分支被保留。
var ErrBranchMoved = errors.New("分支在确认后已被更新或仍被占用，已保留")

// deleteBranchAtCommit 以已确认的 commit 为原子前置条件删除分支，并同时保留 Git 自身的 Worktree/bisect 占用保护。
//
// 两个 Git 原语各只有一半保证：`update-ref -d <ref> <sha>` 有原子的 SHA 比较删除但不检查占用；
// `branch -D` 有占用保护却不校验 SHA（核验与删除之间被推进会误删未确认提交）。
// 因此把两种保证拆开各自强制：
//  1. 占用预检（见 branchInUse）：覆盖 porcelain 可见的附着检出，以及 detached bisect 通过
//     .git/worktrees/<id>/BISECT_START|BISECT_NAMES 与主仓库 .git/BISECT_* 记录的占用——后者在 bisect
//     推进到中点后 Worktree 变为 detached，porcelain 看不到分支名，但 Git 自身仍会拒绝删除；
//  2. 原子比较删除：`update-ref -d refs/heads/<branch> <expectedCommit>`，当且仅当分支仍指向确认时提交才删除，
//     彻底消除核验与删除之间被外部 Git 进程推进的窗口。
//
// 占用预检与原子删除之间仍有极短窗口，但与 Git 自身 branch -D 的实现是同一级别的外部进程竞态，
// 且本进程持有的 .meta/<name>.lock 已排除其他 EiCode 进程。任一检查失败一律保留并返回 ErrBranchMoved。
func deleteBranchAtCommit(ctx context.Context, mainRoot, branch, expectedCommit string) error {
	expectedCommit = strings.TrimSpace(expectedCommit)
	if expectedCommit == "" {
		return fmt.Errorf("%w: %s（缺少已确认的提交）", ErrBranchMoved, branch)
	}
	// 步骤 1：占用预检。被任何 Worktree 附着检出或被任意 bisect 命名使用时保留。
	if inUse, where, err := branchInUse(ctx, mainRoot, branch); err != nil {
		return fmt.Errorf("%w: %s（核验占用状态失败: %v）", ErrBranchMoved, branch, err)
	} else if inUse {
		return fmt.Errorf("%w: %s（仍被 %s 使用）", ErrBranchMoved, branch, where)
	}
	// 步骤 2：原子比较删除。分支已不存在视为已清理（幂等）；SHA 不匹配则 Git 拒绝并保留。
	if _, err := gitOutput(ctx, mainRoot, "update-ref", "-d", "refs/heads/"+branch, expectedCommit); err != nil {
		if !branchExists(ctx, mainRoot, branch) {
			return nil
		}
		return fmt.Errorf("%w: %s: %v", ErrBranchMoved, branch, err)
	}
	return nil
}

// branchInUse 判断分支是否正被任意 Worktree 附着检出（含主仓库），或被任意位置的 bisect 命名使用。
// 返回占用位置描述供错误信息使用。它复现 Git 自身在 branch -D 中执行的占用判定，使 update-ref 的原子删除
// 不会绕过这层保护。
func branchInUse(ctx context.Context, mainRoot, branch string) (bool, string, error) {
	ref := "refs/heads/" + branch
	registered, err := ListRegistered(ctx, mainRoot)
	if err != nil {
		return false, "", err
	}
	for _, reg := range registered {
		if reg.Branch == branch {
			return true, reg.Path + " 检出", nil
		}
	}
	// bisect：附着检出阶段 porcelain 能看到；推进到中点后 Worktree 变为 detached，只能读 BISECT_* 文件。
	commonDir, err := gitOutput(ctx, mainRoot, "rev-parse", "--git-common-dir")
	if err != nil {
		return false, "", err
	}
	commonDir = strings.TrimSpace(commonDir)
	if abs, err := filepath.Abs(filepath.Join(mainRoot, commonDir)); err == nil {
		commonDir = abs
	}
	candidates := []string{filepath.Join(commonDir, "BISECT_START"), filepath.Join(commonDir, "BISECT_NAMES")}
	if entries, err := os.ReadDir(filepath.Join(commonDir, "worktrees")); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			candidates = append(candidates,
				filepath.Join(commonDir, "worktrees", e.Name(), "BISECT_START"),
				filepath.Join(commonDir, "worktrees", e.Name(), "BISECT_NAMES"),
			)
		}
	}
	for _, p := range candidates {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
			// BISECT_NAMES 可能为 "branch" 或 "refs/heads/branch"（或带 good/bad 术语前缀）
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if line == branch || line == ref || strings.HasSuffix(line, "/"+branch) {
				return true, "bisect（" + p + "）", nil
			}
		}
	}
	return false, "", nil
}
