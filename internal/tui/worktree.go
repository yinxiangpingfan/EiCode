// worktree.go TUI 侧的 Worktree 控制器接口、/worktree 子命令落地与退出/删除保护确认卡。
// 本包不依赖 internal/worktree，全部实际操作通过 cmd 注入的 WorktreeController 完成。
package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"eicode/internal/store"
)

// ErrWorktreeTargetChanged 表示确认卡打开后 Worktree 的 Git 目标分支已变化，需要重新确认。
var ErrWorktreeTargetChanged = errors.New("Worktree 目标已变化，请重新确认")

// WorktreeActive 表示当前激活的托管 Worktree 展示快照。
type WorktreeActive struct {
	Name           string
	Branch         string
	Head           string // 经 Git 核验的当前 HEAD 提交 ID（detached HEAD 时仍为实际提交）
	Path           string
	MainRepo       string
	OriginalBranch string
}

// WorktreeStatus 表示一个托管 Worktree 的改动与新提交检测结果。
type WorktreeStatus struct {
	Dirty          bool
	ModifiedFiles  int
	UntrackedFiles int
	Ahead          int
	AheadUnknown   bool
}

// HasChanges 报告是否存在未提交改动、未追踪文件、新提交或状态未知。
func (s WorktreeStatus) HasChanges() bool {
	return s.Dirty || s.Ahead > 0 || s.AheadUnknown
}

// WorktreeItem 表示 /worktree list 的单行展示快照。
type WorktreeItem struct {
	Name          string
	Branch        string
	Path          string
	Active        bool
	LockedByOther bool
	Missing       bool
	LastActiveAt  time.Time
	Status        WorktreeStatus
}

// WorktreeExitAction 表示退出或删除 Worktree 时经确认后的明确动作。
// 自动清理与强制删除刻意区分，防止状态在检查后变脏导致未经确认丢弃改动。
type WorktreeExitAction string

const (
	WorktreeActionKeep            WorktreeExitAction = "keep"              // k: 保留目录与分支
	WorktreeActionBranchKept      WorktreeExitAction = "branch_kept"       // b(干净领先): 仅删目录保留分支(force=false)
	WorktreeActionBranchKeptForce WorktreeExitAction = "branch_kept_force" // b+y(脏态确认): 强删目录保留分支(force=true)
	WorktreeActionRemoveClean     WorktreeExitAction = "remove_clean"      // 干净且 0 领先自动清理(force=false, 底层二次核验)
	WorktreeActionForceRemove     WorktreeExitAction = "force_remove"      // d+y(显式确认): 强制删除目录与分支(force=true)
	WorktreeActionCancel          WorktreeExitAction = "cancel"            // Esc/n/取消: 中止操作
)

// WorktreePromptRequest 由后台工具（如 LLM exit_worktree(action="remove")）向 TUI 主循环发起的退出确认请求。
type WorktreePromptRequest struct {
	Ctx    context.Context
	TurnID uint64
	Name   string
	Branch string
	Head   string
	Path   string
	Status WorktreeStatus
	Reply  chan<- WorktreeExitAction
}

// WorktreeTarget 描述经 Git 核验的非活跃托管 Worktree 目标快照（用于删除确认与防漂移校验）。
type WorktreeTarget struct {
	Branch string
	Head   string
	Path   string
	Status WorktreeStatus
}

// WorktreeController 是 TUI 对 Worktree 协调器的只读/动作抽象。
type WorktreeController interface {
	MainRepo() string
	Active() *WorktreeActive
	List() (mainRepo string, items []WorktreeItem, err error)
	Enter(name string) (notice string, status string, err error)
	InspectActive() (WorktreeActive, WorktreeStatus, error)
	Inspect(name string) (WorktreeTarget, error)
	// ExitVerified 以确认卡（或自动清理前的即时快照）记录的 branch/head 为前置条件退出当前 Worktree：
	// 执行前重新核验，分支或 HEAD 与快照不一致时返回 ErrWorktreeTargetChanged 且不执行任何删除。
	ExitVerified(action WorktreeExitAction, expectedBranch, expectedHead string) (notice string, status string, err error)
	Remove(name, expectedBranch, expectedHead string, action WorktreeExitAction) (notice string, status string, err error)
	Prune() (notice string, status string, err error)
	OnTurnDone()
	OnSessionSwitch(session *store.Session) string
	OnNewSession(reset func())
}

type worktreeConfirm struct {
	kind       string // "exit" | "remove" | "tool_exit"
	name       string
	branch     string
	head       string
	path       string
	status     WorktreeStatus
	confirmKey rune // 进入第二阶段确认的源动作（脏态 'b' 或任意 'd'），须按独立键 'y' 确认
	ctx        context.Context
	reply      chan<- WorktreeExitAction
}

// SetWorktree 注入 Worktree 控制器（可为 nil：非 Git 目录或未装配）。
func (c *ChatApp) SetWorktree(wt WorktreeController) {
	c.wt = wt
}

// AddNotice 在启动阶段（Run 之前）向转录区追加一条界面通知（不写入会话历史）。
func (c *ChatApp) AddNotice(text string) {
	if text != "" {
		c.notice(text)
	}
}

func (c *ChatApp) beginWorktreePrompts() {
	c.wtRunMu.Lock()
	c.wtRunDone = make(chan struct{})
	c.wtRunMu.Unlock()
}

func (c *ChatApp) endWorktreePrompts() {
	c.wtRunMu.Lock()
	runCh := c.wtRunDone
	c.wtRunDone = nil
	turnCh := c.wtTurnDone
	c.wtTurnDone = nil
	c.wtRunMu.Unlock()
	if runCh != nil {
		close(runCh)
	}
	if turnCh != nil {
		close(turnCh)
	}
	c.dismissWorktreePrompt()
	c.drainWorktreePrompts()
}

type worktreeTurnKey struct{}

type worktreeTurnToken struct {
	app *ChatApp
	id  uint64
}

func (c *ChatApp) beginWorktreeTurn(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	c.wtRunMu.Lock()
	if c.wtTurnDone != nil {
		close(c.wtTurnDone)
	}
	c.wtTurnID++
	id := c.wtTurnID
	c.wtTurnDone = make(chan struct{})
	c.wtRunMu.Unlock()
	return context.WithValue(ctx, worktreeTurnKey{}, worktreeTurnToken{app: c, id: id})
}

func (c *ChatApp) endWorktreeTurn() {
	c.wtRunMu.Lock()
	turnCh := c.wtTurnDone
	c.wtTurnDone = nil
	c.wtRunMu.Unlock()
	if turnCh != nil {
		close(turnCh)
	}
}

func (c *ChatApp) worktreeTurnSnapshot() (runDone <-chan struct{}, turnID uint64, turnDone <-chan struct{}) {
	c.wtRunMu.Lock()
	runDone = c.wtRunDone
	turnID = c.wtTurnID
	turnDone = c.wtTurnDone
	c.wtRunMu.Unlock()
	return runDone, turnID, turnDone
}

// PromptWorktreeExit 供后台工具 goroutine 请求 TUI 主循环弹出退出保护确认卡并阻塞等待结果。
// 调用方 ctx 必须携带由 beginWorktreeTurn 在工具派发前绑定的发起回合标识；
// 若 TUI 未运行、缺少回合标识、发起回合已过期/结束或 ctx 已取消，立即返回 WorktreeActionCancel，绝不跨轮绑定、弹出或永久阻塞。
func (c *ChatApp) PromptWorktreeExit(ctx context.Context, name, branch, head, path string, st WorktreeStatus) WorktreeExitAction {
	if c.wtPrompts == nil || ctx == nil || ctx.Err() != nil {
		return WorktreeActionCancel
	}
	tok, ok := ctx.Value(worktreeTurnKey{}).(worktreeTurnToken)
	if !ok || tok.app != c || tok.id == 0 {
		return WorktreeActionCancel
	}
	c.wtRunMu.Lock()
	runDone := c.wtRunDone
	curTurnID := c.wtTurnID
	turnDone := c.wtTurnDone
	onBeforeEnqueue := c.wtOnBeforeEnqueue
	onBeforeWaitReply := c.wtOnBeforeWaitReply
	c.wtRunMu.Unlock()
	if runDone == nil || turnDone == nil || curTurnID == 0 || tok.id != curTurnID {
		return WorktreeActionCancel
	}
	reply := make(chan WorktreeExitAction, 1)
	req := WorktreePromptRequest{
		Ctx:    ctx,
		TurnID: tok.id,
		Name:   name,
		Branch: branch,
		Head:   head,
		Path:   path,
		Status: st,
		Reply:  reply,
	}
	if onBeforeEnqueue != nil {
		onBeforeEnqueue()
	}
	select {
	case c.wtPrompts <- req:
	case <-ctx.Done():
		return WorktreeActionCancel
	case <-turnDone:
		return WorktreeActionCancel
	case <-runDone:
		return WorktreeActionCancel
	}
	if onBeforeWaitReply != nil {
		onBeforeWaitReply()
	}
	select {
	case act := <-reply:
		return act
	case <-ctx.Done():
		return WorktreeActionCancel
	case <-turnDone:
		return WorktreeActionCancel
	case <-runDone:
		return WorktreeActionCancel
	}
}

func (c *ChatApp) openToolWorktreePrompt(req WorktreePromptRequest) {
	// 拒绝已取消的调用、已结束的回合、旧回合晚到请求或已退出运行的过期请求，避免跨轮弹出僵尸确认卡。
	runDone, curTurnID, turnDone := c.worktreeTurnSnapshot()
	if (req.Ctx != nil && req.Ctx.Err() != nil) || c.turn == nil || runDone == nil || turnDone == nil || req.TurnID == 0 || req.TurnID != curTurnID {
		sendWorktreeReply(req.Reply, WorktreeActionCancel)
		return
	}
	c.dismissWorktreePrompt()
	c.pendingWT = &worktreeConfirm{
		kind:   "tool_exit",
		name:   req.Name,
		branch: req.Branch,
		head:   req.Head,
		path:   req.Path,
		status: req.Status,
		ctx:    req.Ctx,
		reply:  req.Reply,
	}
	c.notice(formatWorktreeConfirmCard("退出 Worktree（工具请求）", req.Name, req.Branch, req.Path, req.Status))
	c.setStatus(worktreeConfirmStatus("tool_exit", req.Branch))
	c.redraw()
}

// openExitConfirmWithSnapshot 以当前核验的 branch/head 快照（重）打开 exit 或 tool_exit 确认卡，
// 用于目标漂移后要求用户重新确认；title 传入警告前缀时替换默认标题。
func (c *ChatApp) openExitConfirmWithSnapshot(name, branch, head, path string, st WorktreeStatus, kind, warn string, origin *worktreeConfirm) {
	title := "退出 Worktree 保护确认"
	if kind == "tool_exit" {
		title = "退出 Worktree（工具请求）"
	}
	if warn != "" {
		title = warn + " " + title
	}
	c.pendingWT = &worktreeConfirm{
		kind:   kind,
		name:   name,
		branch: branch,
		head:   head,
		path:   path,
		status: st,
	}
	if origin != nil {
		// 工具确认卡重开时必须继承原请求的 ctx/reply，否则等待应答的工具 goroutine 会永久阻塞。
		c.pendingWT.ctx = origin.ctx
		c.pendingWT.reply = origin.reply
	}
	c.notice(formatWorktreeConfirmCard(title, name, branch, path, st))
	c.setStatus(worktreeConfirmStatus(kind, branch))
	c.redraw()
}

func (c *ChatApp) pendingWorktreeCancelCh() <-chan struct{} {
	if c.pendingWT != nil && c.pendingWT.ctx != nil {
		return c.pendingWT.ctx.Done()
	}
	return nil
}

func (c *ChatApp) drainWorktreePrompts() {
	if c.wtPrompts == nil {
		return
	}
	for {
		select {
		case req := <-c.wtPrompts:
			sendWorktreeReply(req.Reply, WorktreeActionCancel)
		default:
			return
		}
	}
}

func (c *ChatApp) dismissWorktreePrompt() {
	if c.pendingWT == nil {
		return
	}
	sendWorktreeReply(c.pendingWT.reply, WorktreeActionCancel)
	c.pendingWT = nil
}

func (c *ChatApp) worktreeListReport() string {
	if c.wt == nil {
		return "当前目录不是 Git 仓库，无法使用 Git Worktree 隔离。"
	}
	mainRepo, items, err := c.wt.List()
	if err != nil {
		return "读取 Worktree 列表失败: " + err.Error()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "主仓库: %s\n", mainRepo)
	if len(items) == 0 {
		b.WriteString("当前没有托管 Worktree。使用 /worktree enter [名称] 创建隔离工作区。")
		return b.String()
	}
	fmt.Fprintf(&b, "托管 Worktree（共 %d 个）:\n", len(items))
	for _, it := range items {
		mark := "  "
		if it.Active {
			mark = "* "
		}
		state := formatWorktreeItemState(it)
		age := ""
		if !it.LastActiveAt.IsZero() {
			age = " · 最近活动 " + it.LastActiveAt.Local().Format("01-02 15:04")
		}
		fmt.Fprintf(&b, "%s%s (%s) · %s%s\n    %s\n", mark, it.Name, it.Branch, state, age, it.Path)
	}
	return strings.TrimRight(b.String(), "\n")
}

func formatWorktreeItemState(it WorktreeItem) string {
	var parts []string
	if it.Active {
		parts = append(parts, "当前活跃")
	} else if it.LockedByOther {
		parts = append(parts, "他进程占用")
	} else {
		parts = append(parts, "空闲")
	}
	if it.Missing {
		parts = append(parts, "目录已缺失")
		return strings.Join(parts, ", ")
	}
	parts = append(parts, formatWorktreeStatusShort(it.Status))
	return strings.Join(parts, ", ")
}

func formatWorktreeStatusShort(st WorktreeStatus) string {
	if !st.HasChanges() {
		return "干净"
	}
	var parts []string
	if st.ModifiedFiles > 0 {
		parts = append(parts, fmt.Sprintf("%d 修改", st.ModifiedFiles))
	}
	if st.UntrackedFiles > 0 {
		parts = append(parts, fmt.Sprintf("%d 未追踪", st.UntrackedFiles))
	}
	if st.AheadUnknown {
		parts = append(parts, "领先提交未知")
	} else if st.Ahead > 0 {
		parts = append(parts, fmt.Sprintf("领先 %d 提交", st.Ahead))
	}
	return strings.Join(parts, " / ")
}

func formatBranchLabel(branch string) string {
	if branch == "" {
		return "detached HEAD（不删分支）"
	}
	return branch
}

func shortWorktreeHead(head string) string {
	if len(head) > 7 {
		return head[:7]
	}
	if head == "" {
		return "none"
	}
	return head
}

func formatTargetSnapshot(branch, head string) string {
	label := formatBranchLabel(branch)
	if head == "" {
		return label
	}
	return fmt.Sprintf("%s@%s", label, shortWorktreeHead(head))
}

func worktreeConfirmStatus(kind, branch string) string {
	prefix := "Worktree 退出确认"
	keepLabel := "k 保留"
	if kind == "remove" {
		prefix = "Worktree 删除确认"
		keepLabel = "k 保留取消"
	}
	if branch == "" {
		return fmt.Sprintf("%s(detached HEAD): %s / d 强制删除 / n 或 Esc 取消（b 已禁用，请先为提交创建分支）", prefix, keepLabel)
	}
	return fmt.Sprintf("%s: %s / b 删目录留分支 / d 强制删除 / n 或 Esc 取消", prefix, keepLabel)
}

func formatWorktreeConfirmCard(title, name, branch, path string, st WorktreeStatus) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s（分支 %s）\n", title, name, formatBranchLabel(branch))
	fmt.Fprintf(&b, "路径: %s\n", path)
	fmt.Fprintf(&b, "检测到未合并内容: %s\n", formatWorktreeStatusShort(st))
	b.WriteString("请选择处理方式:\n")
	if branch == "" {
		b.WriteString("  [k] 保留目录与提交（当前为 detached HEAD，如需保留提交请先创建分支）\n")
		b.WriteString("  [b] 已禁用（detached HEAD 无关联分支；请先执行 git switch -c <分支名> 创建分支，或通过 d+y 确认丢弃）\n")
		b.WriteString("  [d] 强制彻底删除目录（当前为 detached HEAD，无分支引用的提交将丢弃，按 d 后再按 y 确认）\n")
	} else {
		b.WriteString("  [k] 保留目录与分支并返回主仓库\n")
		if st.Dirty {
			b.WriteString("  [b] 仅删目录保留分支（将丢弃未提交改动，按 b 后再按 y 确认）\n")
		} else {
			b.WriteString("  [b] 仅删目录保留分支（提交保留在分支中）\n")
		}
		fmt.Fprintf(&b, "  [d] 强制彻底删除目录与分支 %s（不可恢复，按 d 后再按 y 确认）\n", branch)
	}
	b.WriteString("  [Esc]/[n] 取消操作")
	return b.String()
}

func (c *ChatApp) openRemoveConfirm(name string, target WorktreeTarget, headerPrefix string) {
	c.pendingWT = &worktreeConfirm{
		kind:   "remove",
		name:   name,
		branch: target.Branch,
		head:   target.Head,
		path:   target.Path,
		status: target.Status,
	}
	card := formatWorktreeConfirmCard("删除 Worktree 保护确认", name, target.Branch, target.Path, target.Status)
	if headerPrefix != "" {
		card = headerPrefix + "\n" + card
	}
	c.notice(card)
	c.setStatus(worktreeConfirmStatus("remove", target.Branch))
	c.redraw()
}

func (c *ChatApp) worktreeEnterCommand(name string) {
	if c.wt == nil {
		c.setStatus("当前目录不是 Git 仓库，无法进入 Worktree")
		return
	}
	notice, status, err := c.wt.Enter(name)
	if err != nil {
		c.setStatus("进入 Worktree 失败: " + err.Error())
		return
	}
	if notice != "" {
		c.notice(notice)
	}
	if status != "" {
		c.setStatus(status)
	}
	c.redraw()
}

func (c *ChatApp) worktreeExitCommand() {
	if c.wt == nil {
		c.setStatus("当前目录不是 Git 仓库")
		return
	}
	act, st, err := c.wt.InspectActive()
	if err != nil {
		c.setStatus(err.Error())
		return
	}
	if !st.HasChanges() {
		// 自动清理也以本次 InspectActive 的即时快照为前置条件，防止检查后、执行前被外部推进。
		notice, status, err := c.wt.ExitVerified(WorktreeActionRemoveClean, act.Branch, act.Head)
		if err != nil {
			c.setStatus("退出 Worktree 失败: " + err.Error())
			return
		}
		if notice != "" {
			c.notice(notice)
		}
		c.setStatus(status)
		c.redraw()
		return
	}
	c.pendingWT = &worktreeConfirm{
		kind:   "exit",
		name:   act.Name,
		branch: act.Branch,
		head:   act.Head,
		path:   act.Path,
		status: st,
	}
	c.notice(formatWorktreeConfirmCard("退出 Worktree 保护确认", act.Name, act.Branch, act.Path, st))
	c.setStatus(worktreeConfirmStatus("exit", act.Branch))
	c.redraw()
}

func (c *ChatApp) worktreeRemoveCommand(name string) {
	if c.wt == nil {
		c.setStatus("当前目录不是 Git 仓库")
		return
	}
	if act := c.wt.Active(); act != nil && act.Name == name {
		c.setStatus(fmt.Sprintf("Worktree %s 当前正在使用中，请先执行 /worktree exit", name))
		return
	}
	target, err := c.wt.Inspect(name)
	if err != nil {
		c.setStatus("无法删除 Worktree: " + err.Error())
		return
	}
	if !target.Status.HasChanges() {
		notice, status, err := c.wt.Remove(name, target.Branch, target.Head, WorktreeActionRemoveClean)
		if err != nil {
			if errors.Is(err, ErrWorktreeTargetChanged) {
				if nt, ierr := c.wt.Inspect(name); ierr == nil {
					c.openRemoveConfirm(name, nt, fmt.Sprintf("警告: Worktree %s 删除目标已变化（原 %s → 现 %s），请确认删除目标:", name, formatTargetSnapshot(target.Branch, target.Head), formatTargetSnapshot(nt.Branch, nt.Head)))
					return
				}
			}
			c.setStatus("删除 Worktree 失败: " + err.Error())
			return
		}
		if notice != "" {
			c.notice(notice)
		}
		c.setStatus(status)
		c.redraw()
		return
	}
	c.openRemoveConfirm(name, target, "")
}

func (c *ChatApp) worktreePruneCommand() {
	if c.wt == nil {
		c.setStatus("当前目录不是 Git 仓库")
		return
	}
	notice, status, err := c.wt.Prune()
	if err != nil {
		c.setStatus("清理 Worktree 失败: " + err.Error())
		return
	}
	if notice != "" {
		c.notice(notice)
	}
	c.setStatus(status)
	c.redraw()
}

// handleWorktreeKey 处理 Worktree 退出/删除确认卡的单键输入；返回是否消费该按键。
// 高危删除第二阶段使用独立确认键 y（而非重复按 b/d），避免终端按键自动重复误删。
func (c *ChatApp) handleWorktreeKey(r rune, isEsc bool) bool {
	if c.pendingWT == nil {
		return false
	}
	p := c.pendingWT
	if p.kind == "tool_exit" && p.ctx != nil && p.ctx.Err() != nil {
		c.dismissWorktreePrompt()
		return false
	}
	if strings.TrimSpace(c.editor.Text()) != "" {
		return false
	}
	if isEsc || r == 27 {
		c.dismissWorktreePrompt()
		c.setStatus("已取消 Worktree 操作")
		return true
	}
	if r == '/' && p.kind != "tool_exit" {
		c.dismissWorktreePrompt()
		return false
	}

	// 第二阶段二次确认：仅接受独立确认键 y；重复按源键 b/d 绝不误触发；n 取消；其他键退回第一阶段。
	if p.confirmKey != 0 {
		switch r {
		case 'y', 'Y':
			if p.confirmKey == 'b' && p.branch == "" {
				p.confirmKey = 0
				c.setStatus(fmt.Sprintf("当前 %s 处于 detached HEAD，[b] 已禁用；请先创建分支，或按 k 保留 / d 后按 y 强制丢弃 / n 或 Esc 取消", p.name))
				return true
			}
			c.pendingWT = nil
			action := WorktreeActionForceRemove
			statusMsg := "已确认强制删除 Worktree " + p.name
			if p.confirmKey == 'b' {
				action = WorktreeActionBranchKeptForce
				statusMsg = "已确认删除目录并保留分支 " + formatBranchLabel(p.branch)
			}
			if p.kind == "tool_exit" {
				sendWorktreeReply(p.reply, action)
				c.setStatus(statusMsg)
				return true
			}
			c.executeWorktreeAction(p, action)
			return true
		case 'n', 'N':
			c.dismissWorktreePrompt()
			c.setStatus("已取消 Worktree 操作")
			return true
		case 'b', 'B':
			if p.confirmKey == 'b' {
				c.setStatus(fmt.Sprintf("警告: %s 存在未提交改动，请按 y 确认删目录留分支（防止按键重复误删），或按 n/Esc 取消", p.name))
				return true
			}
		case 'd', 'D':
			if p.confirmKey == 'd' {
				if p.branch == "" {
					c.setStatus(fmt.Sprintf("危险: %s 处于 detached HEAD，请按 y 确认强制删除目录并丢弃无分支引用的提交（防止按键重复误删），或按 n/Esc 取消", p.name))
				} else {
					c.setStatus(fmt.Sprintf("危险: 请按 y 确认强制删除 %s 及分支 %s（防止按键重复误删），或按 n/Esc 取消", p.name, formatBranchLabel(p.branch)))
				}
				return true
			}
		}
		p.confirmKey = 0
		c.setStatus("已退出二次确认，" + worktreeConfirmStatus(p.kind, p.branch))
		return true
	}

	switch r {
	case 'n', 'N':
		c.dismissWorktreePrompt()
		c.setStatus("已取消 Worktree 操作")
		return true

	case 'k', 'K':
		c.pendingWT = nil
		if p.kind == "tool_exit" {
			sendWorktreeReply(p.reply, WorktreeActionKeep)
			c.setStatus("已选择保留 Worktree " + p.name)
			return true
		}
		if p.kind == "remove" {
			c.setStatus("已保留 Worktree " + p.name)
			return true
		}
		c.executeWorktreeAction(p, WorktreeActionKeep)
		return true

	case 'b', 'B':
		if p.branch == "" {
			c.setStatus(fmt.Sprintf("当前 %s 处于 detached HEAD，无关联分支，[b] 已禁用；请先创建分支（git switch -c <分支名>），或按 k 保留 / d 后按 y 强制丢弃 / n 或 Esc 取消", p.name))
			return true
		}
		if p.status.Dirty {
			p.confirmKey = 'b'
			c.setStatus(fmt.Sprintf("警告: %s 存在未提交改动，删目录将丢弃未提交文件（分支 %s 保留）。请按 y 确认 / n 或 Esc 取消", p.name, formatBranchLabel(p.branch)))
			return true
		}
		c.pendingWT = nil
		if p.kind == "tool_exit" {
			sendWorktreeReply(p.reply, WorktreeActionBranchKept)
			c.setStatus("已确认删除目录并保留分支 " + formatBranchLabel(p.branch))
			return true
		}
		c.executeWorktreeAction(p, WorktreeActionBranchKept)
		return true

	case 'd', 'D':
		p.confirmKey = 'd'
		if p.branch == "" {
			c.setStatus(fmt.Sprintf("危险: %s 当前为 detached HEAD，强制删除目录将丢弃无分支引用的提交。请按 y 确认 / n 或 Esc 取消", p.name))
		} else {
			c.setStatus(fmt.Sprintf("危险: 将强制删除 %s 目录与分支 %s，改动不可恢复。请按 y 确认 / n 或 Esc 取消", p.name, formatBranchLabel(p.branch)))
		}
		return true

	default:
		if p.kind == "tool_exit" {
			return true // 等待工具退出确认期间不让杂键流入输入框
		}
		c.setStatus(worktreeConfirmStatus(p.kind, p.branch))
		return true
	}
}

func (c *ChatApp) executeWorktreeAction(p *worktreeConfirm, action WorktreeExitAction) {
	var notice, status string
	var err error
	if p.kind == "remove" {
		// 执行删除前重新核验目标（含当前 Git 分支、HEAD 提交 ID 与跨进程占用锁）；目标变化时拒绝执行并要求重新确认。
		cur, ierr := c.wt.Inspect(p.name)
		if ierr != nil {
			c.setStatus("操作失败: " + ierr.Error())
			return
		}
		if cur.Branch != p.branch || cur.Head != p.head || cur.Path != p.path {
			c.openRemoveConfirm(
				p.name, cur,
				fmt.Sprintf("警告: Worktree %s 目标已变化（原 %s → 现 %s），操作已中止，请重新确认:", p.name, formatTargetSnapshot(p.branch, p.head), formatTargetSnapshot(cur.Branch, cur.Head)),
			)
			return
		}
		notice, status, err = c.wt.Remove(p.name, p.branch, p.head, action)
		if err != nil && errors.Is(err, ErrWorktreeTargetChanged) {
			if nt, rerr := c.wt.Inspect(p.name); rerr == nil {
				c.openRemoveConfirm(
					p.name, nt,
					fmt.Sprintf("警告: Worktree %s 目标在执行瞬间发生变化（原 %s → 现 %s），操作已中止，请重新确认:", p.name, formatTargetSnapshot(p.branch, p.head), formatTargetSnapshot(nt.Branch, nt.Head)),
				)
				return
			}
		}
	} else {
		// /wt exit 与工具退出：执行前重新核验活跃 Worktree 的实际分支与 HEAD，
		// 与确认卡快照不一致（如 d 与 y 之间切了分支）时中止并要求重新确认，绝不删除卡片所示之外的分支。
		if p.head != "" || p.branch != "" {
			// 重弹卡必须用本次检查返回的最新状态渲染（提交数、未追踪文件等）并决定 b 是否需二次确认，
			// 不能沿用旧卡的 p.status，否则用户再次按 d+y 会丢弃新卡未披露的改动。
			cur, curStatus, ierr := c.wt.InspectActive()
			if ierr != nil {
				c.setStatus("操作失败: " + ierr.Error())
				return
			}
			if cur.Branch != p.branch || cur.Head != p.head {
				c.openExitConfirmWithSnapshot(cur.Name, cur.Branch, cur.Head, cur.Path, curStatus, p.kind,
					fmt.Sprintf("警告: Worktree %s 目标已变化（原 %s → 现 %s），操作已中止，请重新确认:", p.name, formatTargetSnapshot(p.branch, p.head), formatTargetSnapshot(cur.Branch, cur.Head)), p)
				return
			}
		}
		notice, status, err = c.wt.ExitVerified(action, p.branch, p.head)
		if err != nil && errors.Is(err, ErrWorktreeTargetChanged) {
			if nt, ntStatus, rerr := c.wt.InspectActive(); rerr == nil {
				c.openExitConfirmWithSnapshot(nt.Name, nt.Branch, nt.Head, nt.Path, ntStatus, p.kind,
					fmt.Sprintf("警告: Worktree %s 目标在执行瞬间发生变化（原 %s → 现 %s），操作已中止，请重新确认:", p.name, formatTargetSnapshot(p.branch, p.head), formatTargetSnapshot(nt.Branch, nt.Head)), p)
				return
			}
		}
	}
	if err != nil {
		c.setStatus("操作失败: " + err.Error())
		return
	}
	if notice != "" {
		c.notice(notice)
	}
	c.setStatus(status)
}

func sendWorktreeReply(ch chan<- WorktreeExitAction, act WorktreeExitAction) {
	if ch == nil {
		return
	}
	select {
	case ch <- act:
	default:
	}
}
