// worktree.go cmd/eicode 的 Worktree 协调器：CLI 参数归一化、运行时组件联动切换、
// TUI WorktreeController 适配、LLM 工具（enter_worktree / exit_worktree）注册与进程退出清理。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"eicode/internal/agent"
	"eicode/internal/hook"
	"eicode/internal/logx"
	"eicode/internal/perm"
	"eicode/internal/prompts"
	"eicode/internal/store"
	"eicode/internal/tool"
	"eicode/internal/tui"
	"eicode/internal/worktree"
)

// cliOptions 保存解析后的命令行启动参数。
type cliOptions struct {
	configPath   string
	worktreeSet  bool
	worktreeName string
	resumeSet    bool
	resumeID     string
}

// parseCLIArgs 解析 CLI 参数，支持可选值参数 --worktree/-w [name] 与 --resume [id]
// （既兼容 --flag=val、--flag val，也兼容无值裸标志而不吞掉后续以 - 开头的其他参数）。
func parseCLIArgs(args []string) (cliOptions, error) {
	var opts cliOptions
	var rest []string

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		if name, val, ok := splitOptFlag(arg, "worktree", "w"); ok {
			opts.worktreeSet = true
			if ok && val != "" {
				opts.worktreeName = val
			} else if !strings.Contains(arg, "=") && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				opts.worktreeName = args[i+1]
				i++
			}
			_ = name
			continue
		}
		if _, val, ok := splitOptFlag(arg, "resume"); ok {
			opts.resumeSet = true
			if val != "" {
				opts.resumeID = val
			} else if !strings.Contains(arg, "=") && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				opts.resumeID = args[i+1]
				i++
			}
			continue
		}
		rest = append(rest, arg)
	}

	fs := flag.NewFlagSet("eicode", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cfgPath := fs.String("config", "", "配置文件路径(默认 ~/.eicode/config.yaml)")
	if err := fs.Parse(rest); err != nil {
		return cliOptions{}, err
	}
	if fs.NArg() > 0 {
		return cliOptions{}, fmt.Errorf("不支持的位置参数: %s", strings.Join(fs.Args(), " "))
	}
	opts.configPath = *cfgPath
	return opts, nil
}

func splitOptFlag(arg string, names ...string) (matched, val string, ok bool) {
	trimmed := arg
	switch {
	case strings.HasPrefix(arg, "--"):
		trimmed = arg[2:]
	case strings.HasPrefix(arg, "-"):
		trimmed = arg[1:]
	default:
		return "", "", false
	}
	key, after, hasEq := strings.Cut(trimmed, "=")
	for _, n := range names {
		if key == n {
			if hasEq {
				return n, after, true
			}
			return n, "", true
		}
	}
	return "", "", false
}

func printCLIUsage(w io.Writer) {
	fmt.Fprintln(w, "用法: eicode [选项]")
	fmt.Fprintln(w, "  --config <路径>          配置文件路径（默认 ~/.eicode/config.yaml）")
	fmt.Fprintln(w, "  --worktree, -w [名称]    在隔离的 Git Worktree 中启动（省略名称自动生成）")
	fmt.Fprintln(w, "  --resume [会话ID|前缀]   恢复最近会话或指定 ID/前缀的会话")
}

// openInitialSession 根据 CLI 参数打开初始会话：
//   - --resume <id|前缀>：按 ID 或唯一前缀调用 store.OpenByID；
//   - --resume（无值）：恢复当前项目最近一条非空会话；
//   - 其余情况：沿用 store.Open（恢复最近会话或新建草稿）。
func openInitialSession(cwd, provider, model string, opts cliOptions) (*store.Session, error) {
	if opts.resumeSet && opts.resumeID != "" {
		id, err := resolveSessionID(cwd, opts.resumeID)
		if err != nil {
			return nil, err
		}
		return store.OpenByID(cwd, id, provider, model)
	}
	return store.Open(cwd, provider, model)
}

func resolveSessionID(cwd, query string) (string, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return "", errors.New("会话 ID 不能为空")
	}
	items, err := store.List(cwd)
	if err != nil {
		return "", err
	}
	var matches []string
	for _, it := range items {
		if it.ID == query {
			return it.ID, nil
		}
		if strings.HasPrefix(it.ID, query) {
			matches = append(matches, it.ID)
		}
	}
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("未找到 ID 或前缀为 %q 的会话", query)
	case 1:
		return matches[0], nil
	default:
		return "", fmt.Errorf("前缀 %q 匹配到 %d 个会话，请提供更长前缀", query, len(matches))
	}
}

// restoreStatus 描述一次会话 Worktree 恢复尝试的结构化结果。
type restoreStatus int

const (
	restoreNoop restoreStatus = iota
	restoreRestored
	restoreMissing
	restoreLocked
	restoreFailed
)

type restoreOutcome struct {
	status restoreStatus
	notice string
}

// worktreeCoord 负责把 internal/worktree 与全部运行时组件（tool、perm、hook、contextSource、agent、store、tui）串联起来。
type worktreeCoord struct {
	opMu     sync.Mutex // 串行化 Enter/Exit/Remove/Restore/Shutdown，防止强制脱离后与 /resume 或 /exit 交错
	mu       sync.Mutex // 仅保护 session / closing / promptExit 等轻量字段（禁止在持 mu 时获取 opMu）
	mgr      *worktree.Manager
	mainRoot string // Git 主仓库根（非 Git 时为启动 cwd）
	model    string
	tools    *tool.Registry
	engine   *perm.Engine
	hooks    *hook.Engine
	hookAdp  *hooksAdapter
	ctxSrc   *contextSource
	ag       *agent.Agent
	session  *store.Session
	epoch    uint64

	promptExit                   func(ctx context.Context, name, branch, head, path string, st tui.WorktreeStatus) tui.WorktreeExitAction
	beforeWorkspace, onWorkspace func()
}

func newWorktreeCoord(
	mgr *worktree.Manager,
	mainRoot, model string,
	tools *tool.Registry,
	engine *perm.Engine,
	hooks *hook.Engine,
	hookAdp *hooksAdapter,
	ctxSrc *contextSource,
	ag *agent.Agent,
	session *store.Session,
) *worktreeCoord {
	return &worktreeCoord{
		mgr:      mgr,
		mainRoot: mainRoot,
		model:    model,
		tools:    tools,
		engine:   engine,
		hooks:    hooks,
		hookAdp:  hookAdp,
		ctxSrc:   ctxSrc,
		ag:       ag,
		session:  session,
	}
}

func (w *worktreeCoord) SetPromptExit(fn func(ctx context.Context, name, branch, head, path string, st tui.WorktreeStatus) tui.WorktreeExitAction) {
	w.mu.Lock()
	w.promptExit = fn
	w.mu.Unlock()
}

func (w *worktreeCoord) switchTargetSession(s *store.Session) {
	w.mu.Lock()
	w.session = s
	w.epoch++
	w.mu.Unlock()
}

func (w *worktreeCoord) snapshotOrigin() (*store.Session, uint64) {
	w.mu.Lock()
	s, ep := w.session, w.epoch
	w.mu.Unlock()
	return s, ep
}

func (w *worktreeCoord) currentSession() *store.Session {
	w.mu.Lock()
	s := w.session
	w.mu.Unlock()
	return s
}

func (w *worktreeCoord) bumpEpoch() {
	w.mu.Lock()
	w.epoch++
	w.mu.Unlock()
}

func (w *worktreeCoord) originInvalid(originSession *store.Session, originEpoch uint64) bool {
	w.mu.Lock()
	invalid := w.session != originSession || w.epoch != originEpoch
	w.mu.Unlock()
	return invalid
}

func sessionHasHistory(s *store.Session) bool {
	return s != nil && len(s.History) > 0
}

// MainRepo 返回主仓库根目录（实现 tui.WorktreeController）。
func (w *worktreeCoord) MainRepo() string {
	if w.mgr != nil {
		return w.mgr.MainRoot()
	}
	return w.mainRoot
}

// Active 返回当前活跃的托管 Worktree 快照（实现 tui.WorktreeController）。
func (w *worktreeCoord) Active() *tui.WorktreeActive {
	if w.mgr == nil {
		return nil
	}
	act := w.mgr.Active()
	if act == nil {
		return nil
	}
	return &tui.WorktreeActive{
		Name:           act.Name,
		Branch:         act.Branch,
		Path:           act.Path,
		MainRepo:       w.mgr.MainRoot(),
		OriginalBranch: act.OriginalBranch,
	}
}

// List 返回本主仓库全部托管 Worktree 快照（实现 tui.WorktreeController）。
func (w *worktreeCoord) List() (string, []tui.WorktreeItem, error) {
	if w.mgr == nil {
		return "", nil, worktree.ErrNotGitRepo
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	infos, err := w.mgr.List(ctx)
	if err != nil {
		return w.mgr.MainRoot(), nil, err
	}
	items := make([]tui.WorktreeItem, 0, len(infos))
	for _, info := range infos {
		items = append(items, tui.WorktreeItem{
			Name:          info.Name,
			Branch:        info.Branch,
			Path:          info.Path,
			Active:        info.Active,
			LockedByOther: info.LockedByOther,
			Missing:       info.Missing,
			LastActiveAt:  info.LastActiveAt,
			Status:        toTUIStatus(info.Status),
		})
	}
	return w.mgr.MainRoot(), items, nil
}

// Enter 响应 /worktree enter [name]（实现 tui.WorktreeController）。
func (w *worktreeCoord) Enter(name string) (string, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	res, err := w.enterInternal(ctx, name, "slash", true)
	if err != nil {
		return "", "", err
	}
	notice := formatEnterNotice(res)
	status := fmt.Sprintf("已进入 Worktree %s（分支 %s）", res.Active.Name, displayBranch(res.Active.Branch))
	return notice, status, nil
}

// EnterStartup 供 CLI --worktree 在进入 TUI 之前创建/切入目标 Worktree：
// 新草稿首轮 <env> 直接采集 Worktree 目录，无需额外提醒；已有历史会话的旧 <env> 指向主仓库，需追加模型目录提醒。
func (w *worktreeCoord) EnterStartup(ctx context.Context, name string) (string, error) {
	enqueueNotice := sessionHasHistory(w.currentSession())
	res, err := w.enterInternal(ctx, name, "cli", enqueueNotice)
	if err != nil {
		return "", err
	}
	return formatEnterNotice(res), nil
}

func (w *worktreeCoord) enterInternal(ctx context.Context, name, createdBy string, enqueueNotice bool) (*worktree.EnterResult, error) {
	if w.mgr == nil {
		return nil, worktree.ErrNotGitRepo
	}
	originSession, originEpoch := w.snapshotOrigin()
	w.opMu.Lock()
	defer w.opMu.Unlock()

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if w.originInvalid(originSession, originEpoch) {
		return nil, errors.New("Worktree 切换已因会话切换或退出而中止")
	}

	res, err := w.mgr.Enter(ctx, name, createdBy)
	if err != nil {
		return nil, err
	}

	// 若在 Enter（含 post_create）执行期间被取消、强制脱离并切到新会话或正在退出，
	// 严禁把旧调用的目录切换与进入记录应用到新会话；必须就地回滚并释放锁。
	if ctx.Err() != nil || w.originInvalid(originSession, originEpoch) {
		w.rollbackEnteredLocked(res)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("Worktree 切换已因会话切换或退出而中止")
	}

	w.applyWorkspace(res.Active.Path)
	if originSession != nil {
		if err := originSession.AppendWorktree(store.WorktreeRecord{
			Action:         "enter",
			Name:           res.Active.Name,
			Branch:         res.Active.Branch,
			Path:           res.Active.Path,
			OriginalBranch: res.Active.OriginalBranch,
			BaseCommit:     res.Active.BaseCommit,
		}); err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("写入会话 Worktree 记录失败: %v", err))
		}
	}
	if enqueueNotice && w.ag != nil {
		w.ag.EnqueueNotice(prompts.NoticeWorktreeEntered(res.Active.Name, displayBranch(res.Active.Branch), res.Active.Path, w.mgr.MainRoot()))
	}
	return res, nil
}

// rollbackEnteredLocked 在被取消或切走会话后回滚尚未提交给会话的 Manager.Enter 状态（调用方必须持有 opMu）。
// 严格按本次 Enter 实际创建的资源回滚：仅当本次新建了分支时才清理分支；复用既有分支时只清理本次新建目录并保留原分支。
func (w *worktreeCoord) rollbackEnteredLocked(res *worktree.EnterResult) {
	if res == nil || w.mgr == nil {
		return
	}
	if res.CreatedDir {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if res.CreatedBranch {
			if _, err := w.mgr.Exit(cleanCtx, worktree.CleanupRemoved, false); err == nil {
				return
			}
		} else {
			if _, err := w.mgr.Exit(cleanCtx, worktree.CleanupBranchKept, false); err == nil {
				return
			}
			// 目录系本次取消的 Enter 刚刚新建，即使 init/post_create 写入了临时文件，强制移除该新建目录仍严格保留原有分支。
			if _, err := w.mgr.Exit(cleanCtx, worktree.CleanupBranchKept, true); err == nil {
				return
			}
		}
	}
	w.mgr.ReleaseActive()
}

// InspectActive 检查当前活跃 Worktree 状态（实现 tui.WorktreeController）。
func (w *worktreeCoord) InspectActive() (tui.WorktreeActive, tui.WorktreeStatus, error) {
	if w.mgr == nil {
		return tui.WorktreeActive{}, tui.WorktreeStatus{}, worktree.ErrNotGitRepo
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return w.inspectActiveCtx(ctx)
}

func (w *worktreeCoord) inspectActiveCtx(ctx context.Context) (tui.WorktreeActive, tui.WorktreeStatus, error) {
	act := w.mgr.Active()
	if act == nil {
		return tui.WorktreeActive{}, tui.WorktreeStatus{}, errors.New("当前不在任何托管 Worktree 中")
	}
	st, err := w.mgr.InspectActive(ctx)
	if err != nil {
		return tui.WorktreeActive{}, tui.WorktreeStatus{}, err
	}
	branch := worktree.CurrentBranch(ctx, act.Path)
	// HEAD 必须采集成功：采集失败（如 ctx 超时）时若生成空快照，后续 d+y 会把"双空"当成无需校验而强删，
	// 因此宁可拒绝生成破坏性确认卡。
	head, err := worktree.HeadCommit(ctx, act.Path)
	if err != nil || strings.TrimSpace(head) == "" {
		return tui.WorktreeActive{}, tui.WorktreeStatus{}, fmt.Errorf("读取 Worktree HEAD 失败，已拒绝生成本次退出确认: %w", err)
	}
	return tui.WorktreeActive{
		Name:           act.Name,
		Branch:         branch,
		Head:           head,
		Path:           act.Path,
		MainRepo:       w.mgr.MainRoot(),
		OriginalBranch: act.OriginalBranch,
	}, toTUIStatus(st), nil
}

// Inspect 检查指定非活跃托管 Worktree 状态、跨进程占用锁及经 Git 核验的待删分支与 HEAD（实现 tui.WorktreeController）。
func (w *worktreeCoord) Inspect(name string) (tui.WorktreeTarget, error) {
	if w.mgr == nil {
		return tui.WorktreeTarget{}, worktree.ErrNotGitRepo
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	info, err := w.mgr.InspectTarget(ctx, name)
	if err != nil {
		return tui.WorktreeTarget{}, err
	}
	if info.LockedByOther {
		return tui.WorktreeTarget{}, fmt.Errorf("Worktree %s 正被其他进程占用，无法删除", name)
	}
	return tui.WorktreeTarget{
		Branch: info.Branch,
		Head:   info.Head,
		Path:   info.Path,
		Status: toTUIStatus(info.Status),
	}, nil
}

// Exit 退出当前活跃 Worktree 并按已确认动作清理（实现 tui.WorktreeController）。
// exitUnverified 不带快照地退出当前活跃 Worktree（仅供测试与 Shutdown 等无卡控制流使用；
// 对外的 WorktreeController.ExitVerified 必须校验快照，空快照会被拒绝）。
func (w *worktreeCoord) exitUnverified(action tui.WorktreeExitAction) (string, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	originSession, originEpoch := w.snapshotOrigin()
	res, err := w.exitForSession(ctx, originSession, originEpoch, action, true, false, "", "")
	if err != nil {
		if res != nil {
			return "", "", fmt.Errorf("已删除 Worktree %s 目录并回到主仓库，但分支 %s 删除失败已保留: %w", res.Name, res.Branch, err)
		}
		return "", "", err
	}
	if res == nil {
		return "", "已取消 Worktree 操作", nil
	}
	notice := formatExitNotice(res)
	status := fmt.Sprintf("已退出 Worktree %s（%s），回到主仓库", res.Name, cleanupLabel(res.Cleanup))
	return notice, status, nil
}

// ExitVerified 以确认卡快照为前置条件退出当前活跃 Worktree（实现 tui.WorktreeController）：
// 快照非空时在 Manager 锁内重新核验实际分支与 HEAD，不一致返回 tui.ErrWorktreeTargetChanged 且不执行任何删除。
func (w *worktreeCoord) ExitVerified(action tui.WorktreeExitAction, expectedBranch, expectedHead string) (string, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	originSession, originEpoch := w.snapshotOrigin()
	res, err := w.exitForSession(ctx, originSession, originEpoch, action, true, true, expectedBranch, expectedHead)
	if err != nil {
		if res != nil {
			return "", "", fmt.Errorf("已删除 Worktree %s 目录并回到主仓库，但分支 %s 删除失败已保留: %w", res.Name, res.Branch, err)
		}
		return "", "", err
	}
	if res == nil {
		return "", "已取消 Worktree 操作", nil
	}
	notice := formatExitNotice(res)
	status := fmt.Sprintf("已退出 Worktree %s（%s），回到主仓库", res.Name, cleanupLabel(res.Cleanup))
	return notice, status, nil
}

func (w *worktreeCoord) exitForSession(ctx context.Context, originSession *store.Session, originEpoch uint64, action tui.WorktreeExitAction, enqueueNotice bool, mustVerify bool, expectedBranch, expectedHead string) (*worktree.ExitResult, error) {
	if w.mgr == nil {
		return nil, worktree.ErrNotGitRepo
	}
	if action == tui.WorktreeActionCancel {
		return nil, nil
	}
	w.opMu.Lock()
	defer w.opMu.Unlock()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if w.originInvalid(originSession, originEpoch) {
		return nil, errors.New("Worktree 退出已因会话切换或退出而中止")
	}
	return w.exitInternalLocked(ctx, originSession, action, enqueueNotice, mustVerify, expectedBranch, expectedHead)
}

// exitInternalLocked 的 mustVerify 显式区分"无快照退出"（Shutdown 等无卡路径，false）与"必须以快照校验的退出"
// （确认卡路径，true）。必须校验而快照为空时直接拒绝，绝不能把空快照当成无需校验而强删。
func (w *worktreeCoord) exitInternalLocked(ctx context.Context, targetSession *store.Session, action tui.WorktreeExitAction, enqueueNotice bool, mustVerify bool, expectedBranch, expectedHead string) (*worktree.ExitResult, error) {
	if w.mgr == nil {
		return nil, worktree.ErrNotGitRepo
	}
	if action == tui.WorktreeActionCancel {
		return nil, nil
	}
	mode, force, err := mapExitAction(action)
	if err != nil {
		return nil, err
	}
	var res *worktree.ExitResult
	if mustVerify {
		if strings.TrimSpace(expectedHead) == "" {
			// 必须校验却没有可用快照（HEAD 采集失败等）：拒绝，不得退化为无校验强删。
			return nil, fmt.Errorf("%w: 缺少已核验的 HEAD 快照，已拒绝执行删除", tui.ErrWorktreeTargetChanged)
		}
		// 带确认卡快照：在 Manager 锁内校验实际检出分支与 HEAD 未变，变化则拒绝且不执行任何删除。
		res, err = w.mgr.ExitVerified(ctx, mode, force, expectedBranch, expectedHead)
		if err != nil && errors.Is(err, worktree.ErrTargetChanged) {
			return nil, fmt.Errorf("%w: %v", tui.ErrWorktreeTargetChanged, err)
		}
	} else {
		res, err = w.mgr.Exit(ctx, mode, force)
	}
	if res != nil {
		// 即使 deleteBranch 失败返回了部分 ExitResult（目录已删、分支保留），也必须同步切回主仓库、落盘 exit(branch_kept) 并通知模型。
		w.applyWorkspace(res.RestoredCwd)
		if targetSession != nil {
			_ = targetSession.AppendWorktree(store.WorktreeRecord{
				Action:  "exit",
				Name:    res.Name,
				Branch:  res.Branch,
				Path:    res.Path,
				Cleanup: string(res.Cleanup),
			})
		}
		if enqueueNotice && w.ag != nil && (targetSession == nil || w.currentSession() == targetSession) {
			w.ag.EnqueueNotice(prompts.NoticeWorktreeExited(res.Name, string(res.Cleanup), res.RestoredCwd))
		}
	}
	if err != nil {
		if res == nil && w.mgr.Active() == nil {
			w.applyWorkspace(w.mgr.MainRoot())
		}
		return res, err
	}
	return res, nil
}

// Remove 删除指定的非活跃托管 Worktree（实现 tui.WorktreeController），在持锁后再次核验目标分支与 HEAD 提交 ID 未变更。
func (w *worktreeCoord) Remove(name, expectedBranch, expectedHead string, action tui.WorktreeExitAction) (string, string, error) {
	if w.mgr == nil {
		return "", "", worktree.ErrNotGitRepo
	}
	if action == tui.WorktreeActionCancel || action == tui.WorktreeActionKeep {
		return "", "已保留 Worktree " + name, nil
	}
	mode, force, err := mapExitAction(action)
	if err != nil {
		return "", "", err
	}
	w.opMu.Lock()
	defer w.opMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := w.mgr.RemoveVerified(ctx, name, expectedBranch, expectedHead, mode, force); err != nil {
		if errors.Is(err, worktree.ErrTargetChanged) {
			return "", "", fmt.Errorf("%w: %v", tui.ErrWorktreeTargetChanged, err)
		}
		if errors.Is(err, worktree.ErrBranchMoved) {
			// 目录已删除但分支在核验后被其他 Git 进程推进：按部分成功处理，明确告知分支已保留。
			msg := fmt.Sprintf("已删除 Worktree %s 目录，但分支 %s 在确认后已被更新，已保留（如不再需要请手动 git branch -D）", name, displayBranch(expectedBranch))
			return msg, msg, nil
		}
		return "", "", err
	}
	msg := fmt.Sprintf("已删除 Worktree %s（%s）", name, cleanupLabel(mode))
	return msg, msg, nil
}

// Prune 立即按过期五条件清理本仓库过期 Worktree（实现 tui.WorktreeController）。
func (w *worktreeCoord) Prune() (string, string, error) {
	if w.mgr == nil {
		return "", "", worktree.ErrNotGitRepo
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rep := w.mgr.Prune(ctx)
	var b strings.Builder
	if rep.StaleDays <= 0 {
		b.WriteString("当前已关闭过期自动清理（cleanup.stale_days = 0），仅同步执行了 git worktree prune。")
		return b.String(), "Worktree 清理完成（自动清理已禁用）", nil
	}
	fmt.Fprintf(&b, "Worktree 清理完成（过期阈值 %d 天）：删除 %d 个，跳过 %d 个。", rep.StaleDays, len(rep.Removed), len(rep.Skipped))
	if len(rep.Removed) > 0 {
		fmt.Fprintf(&b, "\n已清理: %s", strings.Join(rep.Removed, ", "))
	}
	if len(rep.Skipped) > 0 {
		b.WriteString("\n跳过明细:")
		for name, reason := range rep.Skipped {
			fmt.Fprintf(&b, "\n  - %s: %s", name, reason)
		}
	}
	status := fmt.Sprintf("Worktree 清理完成：已删 %d 个，跳过 %d 个", len(rep.Removed), len(rep.Skipped))
	return b.String(), status, nil
}

// OnTurnDone 每轮结束后原子刷新活跃 Worktree 心跳（实现 tui.WorktreeController）。
func (w *worktreeCoord) OnTurnDone() {
	if w.mgr != nil {
		w.mgr.TouchActive()
	}
}

// OnSessionSwitch 响应 TUI /resume 切换会话，按目标会话的末条 Worktree 记录恢复或回退主仓库。
func (w *worktreeCoord) OnSessionSwitch(session *store.Session) string {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return w.RestoreSession(ctx, session)
}

// OnNewSession 响应 TUI /new 开启草稿会话：先递增代次使在途被脱离的 Enter 回滚，
// 再持 opMu 等待在途 Exit 写完旧归档后才执行 reset（NewDraft 与清空旧会话提醒），
// 并按协调器确认仍活跃的 Worktree 同步草稿状态，防止恢复失败后把失效目录写入新归档。
func (w *worktreeCoord) OnNewSession(reset func()) {
	w.bumpEpoch()
	w.opMu.Lock()
	defer w.opMu.Unlock()
	if reset != nil {
		reset()
	}
	w.syncDraftWorktreeLocked()
	if w.ag != nil {
		w.ag.ClearNotices()
	}
}

func (w *worktreeCoord) syncDraftWorktreeLocked() {
	s := w.currentSession()
	if s == nil {
		return
	}
	if w.mgr == nil {
		s.SetDraftWorktree(nil)
		return
	}
	act := w.mgr.Active()
	if act == nil {
		s.SetDraftWorktree(nil)
		return
	}
	s.SetDraftWorktree(&store.WorktreeState{
		Name:           act.Name,
		Branch:         act.Branch,
		Path:           act.Path,
		OriginalBranch: act.OriginalBranch,
		BaseCommit:     act.BaseCommit,
	})
}

// RestoreSession 在启动自动恢复、--resume 或 /resume 时按会话 Worktree 状态同步工作区。
func (w *worktreeCoord) RestoreSession(ctx context.Context, session *store.Session) string {
	return w.restoreSessionDetail(ctx, session).notice
}

func (w *worktreeCoord) restoreSessionDetail(ctx context.Context, session *store.Session) restoreOutcome {
	// 先更新目标会话并递增代次再等待 opMu：若此前有被 Ctrl+C 强制脱离的 enterInternal 在途，
	// 使其能感知会话已切换并在释放 opMu 前完成回滚，再执行本次恢复。
	w.switchTargetSession(session)
	if w.mgr == nil || session == nil {
		if w.ag != nil {
			w.ag.ClearNotices()
		}
		return restoreOutcome{status: restoreNoop}
	}

	w.opMu.Lock()
	defer w.opMu.Unlock()

	// 持 opMu 后（所有先前的在途操作均已提交或回滚）清空残留的旧会话提醒，
	// 再按新会话恢复结果入队本次提醒，避免跨会话泄漏过期 Worktree 提醒。
	if w.ag != nil {
		w.ag.ClearNotices()
	}

	aw := session.ActiveWorktree()
	cur := w.mgr.Active()

	if aw == nil {
		if cur != nil {
			w.mgr.ReleaseActive()
			w.applyWorkspace(w.mgr.MainRoot())
			return restoreOutcome{
				status: restoreNoop,
				notice: fmt.Sprintf("已释放 Worktree %s 锁并切回主仓库（目录与分支已保留）", cur.Name),
			}
		}
		return restoreOutcome{status: restoreNoop}
	}

	sameActive := cur != nil && cur.Name == aw.Name
	if cur != nil && !sameActive {
		w.mgr.ReleaseActive()
	}

	res, err := w.mgr.Restore(ctx, aw.Name, aw.Path)
	if err != nil {
		w.applyWorkspace(w.mgr.MainRoot())
		out := restoreOutcome{status: restoreFailed}
		reasonCode := "unavailable"
		switch {
		case errors.Is(err, worktree.ErrNotFound):
			out.status = restoreMissing
			reasonCode = "missing"
			out.notice = fmt.Sprintf("上次所在 Worktree %s 已不存在，已回到主仓库。", aw.Name)
		case errors.Is(err, worktree.ErrLocked):
			out.status = restoreLocked
			reasonCode = "locked"
			out.notice = fmt.Sprintf("上次所在 Worktree %s 正被其他进程占用，已回到主仓库。", aw.Name)
		default:
			out.notice = fmt.Sprintf("无法恢复上次所在 Worktree %s（%v），已回到主仓库。", aw.Name, err)
		}
		if sessionHasHistory(session) && w.ag != nil {
			w.ag.EnqueueNotice(prompts.NoticeWorktreeExited(aw.Name, reasonCode, w.mgr.MainRoot()))
		}
		return out
	}
	w.applyWorkspace(res.Active.Path)
	// 只要目标会话已有历史（即使当前进程仍在同名 Worktree，先前 /new 也可能已清空待发送提醒），
	// 恢复成功后都必须重新入队 NoticeWorktreeEntered，确保模型下一轮知晓当前工作区位于 Worktree。
	if sessionHasHistory(session) && w.ag != nil {
		w.ag.EnqueueNotice(prompts.NoticeWorktreeEntered(res.Active.Name, displayBranch(res.Active.Branch), res.Active.Path, w.mgr.MainRoot()))
	}
	if sameActive {
		return restoreOutcome{status: restoreRestored}
	}
	return restoreOutcome{
		status: restoreRestored,
		notice: fmt.Sprintf("已恢复到 Worktree %s（分支 %s）", res.Active.Name, displayBranch(res.Active.Branch)),
	}
}

// maxExitReconfirmRounds 限制工具退出在目标反复漂移时的重新确认次数，防止无限弹卡。
const maxExitReconfirmRounds = 5

// Shutdown 在整个进程退出时执行（幂等）：
//   - 干净且无新提交：静默自动清理目录、分支与元数据，并向 JSONL 追加 worktree: exit(removed)；
//   - 目录已删但删分支失败：记录 worktree: exit(branch_kept)，提示分支保留；
//   - 有未提交改动、新提交或已切换非托管分支：静默保留目录与分支（释放 .lock 锁，保持 JSONL 末条为 enter），
//     并区分已归档会话（--resume <id>）与草稿（--worktree <name>）返回准确提示。
func (w *worktreeCoord) Shutdown(ctx context.Context) string {
	if w == nil || w.mgr == nil {
		return ""
	}
	// 先递增代次再等 opMu，确保任何早于 Shutdown 发起的被强制脱离 Enter 完成回滚后再退出。
	w.bumpEpoch()
	w.opMu.Lock()
	defer w.opMu.Unlock()

	act := w.mgr.Active()
	if act == nil {
		return ""
	}
	s := w.currentSession()
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	st, err := w.mgr.InspectActive(cctx)
	if err == nil && !st.HasChanges() {
		res, exitErr := w.exitInternalLocked(cctx, s, tui.WorktreeActionRemoveClean, false, false, "", "")
		if exitErr == nil {
			return ""
		}
		if res != nil {
			return fmt.Sprintf("已清理 Worktree %s 目录，但分支 %s 删除失败已保留（%v）", res.Name, displayBranch(res.Branch), exitErr)
		}
	}
	// 脏态、领先提交、非托管分支或检查/目录删除失败：保守静默保留，释放独占锁。
	keptBranch := act.Branch
	if _, statErr := os.Stat(act.Path); statErr == nil {
		keptBranch = worktree.CurrentBranch(cctx, act.Path)
	}
	branchLabel := displayBranch(keptBranch)
	w.mgr.ReleaseActive()
	// 保留目录时同样必须把运行时切回主仓库：Shutdown 可能被恢复回退等路径复用，不能让组件继续绑定隔离目录。
	w.applyWorkspace(w.mgr.MainRoot())
	if s != nil && s.Archive() != "" {
		if s.ID != "" {
			return fmt.Sprintf("已保留 Worktree %s（路径: %s，分支: %s），下次可用 eicode --resume %s 继续", act.Name, act.Path, branchLabel, s.ID)
		}
		return fmt.Sprintf("已保留 Worktree %s（路径: %s，分支: %s），下次可用 eicode --resume 继续", act.Name, act.Path, branchLabel)
	}
	return fmt.Sprintf("已保留 Worktree %s（路径: %s，分支: %s），当前为未归档草稿，下次可用 eicode --worktree %s 重入", act.Name, act.Path, branchLabel, act.Name)
}

// applyWorkspace 统一无 Chdir 切换全部目录绑定运行时组件。
// 托管 Worktree 与主仓库共享锚定主仓库的信任标记，因此 keepTrust 始终传 true。
func (w *worktreeCoord) applyWorkspace(targetRoot string) {
	if w.beforeWorkspace != nil && w.tools != nil && w.tools.Cwd() != targetRoot {
		w.beforeWorkspace()
	}
	if w.tools != nil {
		w.tools.SetCwd(targetRoot)
	}
	if w.engine != nil {
		if err := w.engine.Rebind(targetRoot, targetRoot, true); err != nil {
			logx.Dev().Info("worktree perm rebind 失败", "target", targetRoot, "err", err.Error())
		}
	}
	if w.hooks != nil {
		w.hooks.Rebind(targetRoot, targetRoot)
		if w.hookAdp != nil {
			if errs := w.hookAdp.LoadErrors(); len(errs) > 0 {
				w.hookAdp.postHookError(errs)
			}
		}
	}
	if w.ctxSrc != nil {
		w.ctxSrc.SetInstructionsRoot(targetRoot)
	}
	if w.ag != nil {
		w.ag.SetRuntime(targetRoot, w.model)
		w.ag.ResetGitWatch()
	}
	if w.onWorkspace != nil {
		w.onWorkspace()
	}
}

// registerWorktreeTools 向工具注册表注册 enter_worktree 与 exit_worktree。
// 无论当前是否在 Git 仓库内都固定注册（保护模型请求前缀缓存），非 Git 目录下执行时返回明确错误。
func (w *worktreeCoord) registerWorktreeTools(reg *tool.Registry) error {
	enterSchema, _ := json.Marshal(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{
				"type":        "string",
				"description": prompts.EnterWorktreeName,
			},
		},
		"additionalProperties": false,
	})
	exitSchema, _ := json.Marshal(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{
				"type":        "string",
				"enum":        []string{"remove", "keep"},
				"description": prompts.ExitWorktreeAction,
			},
		},
		"additionalProperties": false,
	})

	enterTool := tool.Tool{
		Name:        "enter_worktree",
		Description: prompts.EnterWorktreeDescription,
		Schema:      enterSchema,
		CanParallel: false,
		ReadOnly:    false,
		Destructive: false,
		Plan:        false,
		Validate: func(args json.RawMessage) error {
			var in struct {
				Name string `json:"name"`
			}
			if len(args) > 0 {
				if err := json.Unmarshal(args, &in); err != nil {
					return fmt.Errorf("参数 JSON 无效: %w", err)
				}
			}
			if strings.TrimSpace(in.Name) != "" {
				if err := worktree.ValidateName(in.Name); err != nil {
					return err
				}
			}
			if w.mgr == nil {
				return worktree.ErrNotGitRepo
			}
			if w.mgr.StartedInWorktree() || w.mgr.Active() != nil {
				return worktree.ErrNestedWorktree
			}
			return nil
		},
		Execute: func(ctx context.Context, args json.RawMessage) (tool.Output, error) {
			var in struct {
				Name string `json:"name"`
			}
			if len(args) > 0 {
				_ = json.Unmarshal(args, &in)
			}
			res, err := w.enterInternal(ctx, strings.TrimSpace(in.Name), "tool", true)
			if err != nil {
				return tool.Output{}, err
			}
			return tool.Output{Content: formatEnterToolOutput(res)}, nil
		},
	}

	exitTool := tool.Tool{
		Name:        "exit_worktree",
		Description: prompts.ExitWorktreeDescription,
		Schema:      exitSchema,
		CanParallel: false,
		ReadOnly:    false,
		Destructive: true,
		Plan:        false,
		Validate: func(args json.RawMessage) error {
			var in struct {
				Action string `json:"action"`
			}
			if len(args) > 0 {
				if err := json.Unmarshal(args, &in); err != nil {
					return fmt.Errorf("参数 JSON 无效: %w", err)
				}
			}
			act := strings.TrimSpace(in.Action)
			if act != "" && act != "remove" && act != "keep" {
				return fmt.Errorf("无效的 action %q（仅支持 remove 或 keep）", act)
			}
			if w.mgr == nil {
				return worktree.ErrNotGitRepo
			}
			if w.mgr.Active() == nil {
				return errors.New("当前不在任何托管 Worktree 中")
			}
			return nil
		},
		Execute: func(ctx context.Context, args json.RawMessage) (tool.Output, error) {
			var in struct {
				Action string `json:"action"`
			}
			if len(args) > 0 {
				_ = json.Unmarshal(args, &in)
			}
			originSession, originEpoch := w.snapshotOrigin()
			reqAction := strings.TrimSpace(in.Action)
			if reqAction == "" {
				reqAction = "remove"
			}
			if reqAction == "keep" {
				res, err := w.exitForSession(ctx, originSession, originEpoch, tui.WorktreeActionKeep, true, false, "", "")
				if err != nil {
					return tool.Output{}, err
				}
				return tool.Output{Content: formatExitToolOutput(res)}, nil
			}
			// action == "remove"：先检查状态；干净无提交走非强制自动清理，有改动或提交必须经用户确认！
			act, st, err := w.inspectActiveCtx(ctx)
			if err != nil {
				return tool.Output{}, err
			}
			if !st.HasChanges() {
				res, err := w.exitForSession(ctx, originSession, originEpoch, tui.WorktreeActionRemoveClean, true, true, act.Branch, act.Head)
				if err == nil {
					return tool.Output{Content: formatExitToolOutput(res)}, nil
				}
				if res != nil {
					return tool.Output{}, fmt.Errorf("Worktree %s 目录已删除并回到主仓库，但分支 %s 删除失败已保留: %w", res.Name, res.Branch, err)
				}
				// 并发写导致瞬间变脏：重新检查并转入用户确认流程。
				if act2, st2, ierr := w.inspectActiveCtx(ctx); ierr == nil && st2.HasChanges() {
					act, st = act2, st2
				} else {
					return tool.Output{}, err
				}
			}
			w.mu.Lock()
			prompter := w.promptExit
			w.mu.Unlock()
			if prompter == nil {
				return tool.Output{}, fmt.Errorf("Worktree %s 存在未提交改动或新提交，且当前无交互确认通道，拒绝自动删除；请使用 action=\"keep\" 保留或由用户手动处理", act.Name)
			}
			// 确认卡循环：以卡片快照执行；若 d 与 y 之间目标漂移（ErrWorktreeTargetChanged），
			// 刷新快照并重新弹卡展示新旧目标，用新卡确认的快照执行，绝不拿旧快照或新值替代删除操作数。
			for round := 0; round < maxExitReconfirmRounds; round++ {
				chosen := prompter(ctx, act.Name, act.Branch, act.Head, act.Path, st)
				if chosen == tui.WorktreeActionCancel {
					return tool.Output{
						Content: fmt.Sprintf("User canceled exiting worktree %q (branch %s). Remaining in %s.", act.Name, displayBranch(act.Branch), act.Path),
					}, nil
				}
				res, err := w.exitForSession(ctx, originSession, originEpoch, chosen, true, true, act.Branch, act.Head)
				if err == nil {
					return tool.Output{Content: formatExitToolOutput(res)}, nil
				}
				if res != nil {
					return tool.Output{}, fmt.Errorf("Worktree %s 目录已删除并回到主仓库，但分支 %s 删除失败已保留: %w", res.Name, res.Branch, err)
				}
				if !errors.Is(err, tui.ErrWorktreeTargetChanged) {
					return tool.Output{}, err
				}
				// 目标已漂移：刷新快照（含最新状态）后重弹确认卡。
				act2, st2, ierr := w.inspectActiveCtx(ctx)
				if ierr != nil {
					return tool.Output{}, fmt.Errorf("Worktree %s 目标已变化且无法重新核验（%v）；已中止，未执行删除", act.Name, ierr)
				}
				act, st = act2, st2
			}
			return tool.Output{}, fmt.Errorf("Worktree %s 目标连续 %d 次在确认期间发生变化，已中止；请稍后重试或手动处理", act.Name, maxExitReconfirmRounds)
		},
	}

	if err := reg.Register(enterTool); err != nil {
		return err
	}
	return reg.Register(exitTool)
}

// resolveStartupWorktree 按 CLI 参数与初始会话状态执行启动期 Worktree 恢复或切入：
//   - --resume <ID> --worktree <同原名> 遇到锁冲突/目录缺失等恢复失败时遵循 internal/store/SPEC.md 约定，
//     留在主仓库并展示原因，绝不再次强行 EnterStartup 导致进程退出；
//   - 显式 --worktree（非 --resume）且目标为新 Worktree 或同名目录已删时执行 EnterStartup；
//   - 未传 --worktree 时走 RestoreSession 自动恢复或回退主仓库。
func resolveStartupWorktree(ctx context.Context, opts cliOptions, session *store.Session, wtCoord *worktreeCoord) (string, error) {
	if opts.worktreeSet {
		if aw := session.ActiveWorktree(); aw != nil && opts.worktreeName != "" && aw.Name == opts.worktreeName {
			out := wtCoord.restoreSessionDetail(ctx, session)
			if out.status == restoreRestored {
				return out.notice, nil
			}
			if opts.resumeSet {
				return out.notice, nil
			}
			return wtCoord.EnterStartup(ctx, opts.worktreeName)
		}
		return wtCoord.EnterStartup(ctx, opts.worktreeName)
	}
	return wtCoord.RestoreSession(ctx, session), nil
}

func mapExitAction(action tui.WorktreeExitAction) (worktree.CleanupMode, bool, error) {
	switch action {
	case tui.WorktreeActionKeep:
		return worktree.CleanupKept, false, nil
	case tui.WorktreeActionBranchKept:
		return worktree.CleanupBranchKept, false, nil
	case tui.WorktreeActionBranchKeptForce:
		return worktree.CleanupBranchKept, true, nil
	case tui.WorktreeActionRemoveClean:
		return worktree.CleanupRemoved, false, nil
	case tui.WorktreeActionForceRemove:
		return worktree.CleanupRemoved, true, nil
	default:
		return "", false, fmt.Errorf("不支持的 Worktree 动作 %q", action)
	}
}

func toTUIStatus(st worktree.Status) tui.WorktreeStatus {
	return tui.WorktreeStatus{
		Dirty:          st.Dirty,
		ModifiedFiles:  st.ModifiedFiles,
		UntrackedFiles: st.UntrackedFiles,
		Ahead:          st.Ahead,
		AheadUnknown:   st.AheadUnknown,
	}
}

func displayBranch(branch string) string {
	if branch == "" {
		return "detached HEAD"
	}
	return branch
}

func cleanupLabel(m worktree.CleanupMode) string {
	switch m {
	case worktree.CleanupKept:
		return "保留目录与分支"
	case worktree.CleanupBranchKept:
		return "已删目录、保留分支"
	case worktree.CleanupRemoved:
		return "已清理目录与分支"
	default:
		return string(m)
	}
}

func formatEnterNotice(res *worktree.EnterResult) string {
	var b strings.Builder
	verb := "已创建并进入"
	if res.Reused {
		verb = "已复用并进入"
	}
	fmt.Fprintf(&b, "%s Worktree %s（分支 %s）\n路径: %s", verb, res.Active.Name, displayBranch(res.Active.Branch), res.Active.Path)
	if len(res.Init.Copied) > 0 {
		fmt.Fprintf(&b, "\n已复制: %s", strings.Join(res.Init.Copied, ", "))
	}
	if len(res.Init.Symlinked) > 0 {
		fmt.Fprintf(&b, "\n已软链接: %s", strings.Join(res.Init.Symlinked, ", "))
	}
	if len(res.Init.RanCmds) > 0 {
		fmt.Fprintf(&b, "\n已执行 post_create: %d 条", len(res.Init.RanCmds))
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(&b, "\n警告: %s", w)
	}
	return b.String()
}

func formatExitNotice(res *worktree.ExitResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "已退出 Worktree %s（%s）\n主仓库: %s", res.Name, cleanupLabel(res.Cleanup), res.RestoredCwd)
	if res.Cleanup == worktree.CleanupKept {
		fmt.Fprintf(&b, "\n保留路径: %s（分支 %s）", res.Path, displayBranch(res.Branch))
	} else if res.Cleanup == worktree.CleanupBranchKept {
		fmt.Fprintf(&b, "\n保留分支: %s", displayBranch(res.Branch))
	}
	return b.String()
}

func formatEnterToolOutput(res *worktree.EnterResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Entered isolated Git worktree %q\nbranch: %s\npath: %s\nbase_commit: %s\nreused: %v",
		res.Active.Name, displayBranch(res.Active.Branch), res.Active.Path, res.Active.BaseCommit, res.Reused)
	if len(res.Init.Copied) > 0 {
		fmt.Fprintf(&b, "\ncopied: %s", strings.Join(res.Init.Copied, ", "))
	}
	if len(res.Init.Symlinked) > 0 {
		fmt.Fprintf(&b, "\nsymlinked: %s", strings.Join(res.Init.Symlinked, ", "))
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(&b, "\nwarning: %s", w)
	}
	return b.String()
}

func formatExitToolOutput(res *worktree.ExitResult) string {
	return fmt.Sprintf("Exited Git worktree %q (cleanup=%s, branch=%s). Working directory restored to %s.",
		res.Name, res.Cleanup, displayBranch(res.Branch), res.RestoredCwd)
}
