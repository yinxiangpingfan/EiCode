// worktree.go TUI 侧的 Worktree 控制器接口、/worktree 子命令落地与退出/删除保护确认卡。
// 本包不依赖 internal/worktree，全部实际操作通过 cmd 注入的 WorktreeController 完成。
package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	"eicode/internal/store"
)

// WorktreeActive 表示当前激活的托管 Worktree 展示快照。
type WorktreeActive struct {
	Name           string
	Branch         string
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

// WorktreeExitAction 表示用户在退出或删除确认卡上做出的决策。
type WorktreeExitAction string

const (
	WorktreeActionKeep       WorktreeExitAction = "keep"        // k: 保留目录与分支
	WorktreeActionBranchKept WorktreeExitAction = "branch_kept" // b: 仅删目录保留分支
	WorktreeActionRemove     WorktreeExitAction = "remove"      // d: 强制删除目录与分支
	WorktreeActionCancel     WorktreeExitAction = "cancel"      // Esc: 取消
)

// WorktreePromptRequest 由后台工具（如 LLM exit_worktree(action="remove")）向 TUI 主循环发起的退出确认请求。
type WorktreePromptRequest struct {
	Name   string
	Branch string
	Path   string
	Status WorktreeStatus
	Reply  chan<- WorktreeExitAction
}

// WorktreeController 是 TUI 对 Worktree 协调器的只读/动作抽象。
type WorktreeController interface {
	Active() *WorktreeActive
	List() (mainRepo string, items []WorktreeItem, err error)
	Enter(name string) (notice string, status string, err error)
	InspectActive() (WorktreeActive, WorktreeStatus, error)
	Inspect(name string) (branch string, path string, st WorktreeStatus, err error)
	Exit(action WorktreeExitAction) (notice string, status string, err error)
	Remove(name string, action WorktreeExitAction) (notice string, status string, err error)
	Prune() (notice string, status string, err error)
	OnTurnDone()
	OnSessionSwitch(session *store.Session) string
}

type worktreeConfirm struct {
	kind       string // "exit" | "remove" | "tool_exit"
	name       string
	branch     string
	path       string
	status     WorktreeStatus
	confirmKey rune // 二次确认按键（脏态 'b' 或任意 'd'）
	reply      chan<- WorktreeExitAction
}

// SetWorktree 注入 Worktree 控制器（可为 nil：非 Git 目录或未装配）。
func (c *ChatApp) SetWorktree(wt WorktreeController) {
	c.wt = wt
}

// PromptWorktreeExit 供后台工具 goroutine 请求 TUI 主循环弹出退出保护确认卡并阻塞等待结果。
// 若 TUI 未运行或 ctx 取消，返回 WorktreeActionCancel。
func (c *ChatApp) PromptWorktreeExit(ctx context.Context, name, branch, path string, st WorktreeStatus) WorktreeExitAction {
	if c.wtPrompts == nil {
		return WorktreeActionCancel
	}
	reply := make(chan WorktreeExitAction, 1)
	req := WorktreePromptRequest{
		Name:   name,
		Branch: branch,
		Path:   path,
		Status: st,
		Reply:  reply,
	}
	select {
	case c.wtPrompts <- req:
	case <-ctx.Done():
		return WorktreeActionCancel
	}
	select {
	case act := <-reply:
		return act
	case <-ctx.Done():
		return WorktreeActionCancel
	}
}

func (c *ChatApp) openToolWorktreePrompt(req WorktreePromptRequest) {
	c.dismissWorktreePrompt()
	c.pendingWT = &worktreeConfirm{
		kind:   "tool_exit",
		name:   req.Name,
		branch: req.Branch,
		path:   req.Path,
		status: req.Status,
		reply:  req.Reply,
	}
	c.notice(formatWorktreeConfirmCard("退出 Worktree（工具请求）", req.Name, req.Branch, req.Path, req.Status))
	c.setStatus("Worktree 退出确认: k 保留 / b 删目录留分支 / d 强制删除 / Esc 取消")
	c.redraw()
}

func (c *ChatApp) dismissWorktreePrompt() {
	if c.pendingWT == nil {
		return
	}
	if c.pendingWT.reply != nil {
		select {
		case c.pendingWT.reply <- WorktreeActionCancel:
		default:
		}
	}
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

func formatWorktreeConfirmCard(title, name, branch, path string, st WorktreeStatus) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s（分支 %s）\n", title, name, branch)
	fmt.Fprintf(&b, "路径: %s\n", path)
	fmt.Fprintf(&b, "检测到未合并内容: %s\n", formatWorktreeStatusShort(st))
	b.WriteString("请选择处理方式:\n")
	b.WriteString("  [k] 保留目录与分支并返回主仓库\n")
	if st.Dirty {
		b.WriteString("  [b] 仅删目录保留分支（将丢弃未提交改动，需按两次 b 确认）\n")
	} else {
		b.WriteString("  [b] 仅删目录保留分支（提交保留在分支中）\n")
	}
	b.WriteString("  [d] 强制彻底删除目录与分支（不可恢复，需按两次 d 确认）\n")
	b.WriteString("  [Esc] 取消操作")
	return b.String()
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
		notice, status, err := c.wt.Exit(WorktreeActionRemove)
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
		path:   act.Path,
		status: st,
	}
	c.notice(formatWorktreeConfirmCard("退出 Worktree 保护确认", act.Name, act.Branch, act.Path, st))
	c.setStatus("Worktree 退出确认: k 保留 / b 删目录留分支 / d 强制删除 / Esc 取消")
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
	branch, path, st, err := c.wt.Inspect(name)
	if err != nil {
		c.setStatus("检查 Worktree 失败: " + err.Error())
		return
	}
	if !st.HasChanges() {
		notice, status, err := c.wt.Remove(name, WorktreeActionRemove)
		if err != nil {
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
	c.pendingWT = &worktreeConfirm{
		kind:   "remove",
		name:   name,
		branch: branch,
		path:   path,
		status: st,
	}
	c.notice(formatWorktreeConfirmCard("删除 Worktree 保护确认", name, branch, path, st))
	c.setStatus("Worktree 删除确认: k 保留取消 / b 删目录留分支 / d 强制删除 / Esc 取消")
	c.redraw()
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
func (c *ChatApp) handleWorktreeKey(r rune, isEsc bool) bool {
	if c.pendingWT == nil {
		return false
	}
	if strings.TrimSpace(c.editor.Text()) != "" {
		return false
	}
	p := c.pendingWT
	if isEsc || r == 27 {
		c.dismissWorktreePrompt()
		c.setStatus("已取消 Worktree 操作")
		return true
	}
	if r == '/' && p.kind != "tool_exit" {
		c.dismissWorktreePrompt()
		return false
	}
	switch r {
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
		notice, status, err := c.wt.Exit(WorktreeActionKeep)
		if err != nil {
			c.setStatus("退出 Worktree 失败: " + err.Error())
			return true
		}
		if notice != "" {
			c.notice(notice)
		}
		c.setStatus(status)
		return true

	case 'b', 'B':
		if p.status.Dirty && p.confirmKey != 'b' {
			p.confirmKey = 'b'
			c.setStatus(fmt.Sprintf("警告: %s 存在未提交改动，删目录将丢弃未提交文件（分支 %s 保留）。再按一次 b 确认 / Esc 取消", p.name, p.branch))
			return true
		}
		c.pendingWT = nil
		if p.kind == "tool_exit" {
			sendWorktreeReply(p.reply, WorktreeActionBranchKept)
			c.setStatus("已确认删除目录并保留分支 " + p.branch)
			return true
		}
		var notice, status string
		var err error
		if p.kind == "remove" {
			notice, status, err = c.wt.Remove(p.name, WorktreeActionBranchKept)
		} else {
			notice, status, err = c.wt.Exit(WorktreeActionBranchKept)
		}
		if err != nil {
			c.setStatus("操作失败: " + err.Error())
			return true
		}
		if notice != "" {
			c.notice(notice)
		}
		c.setStatus(status)
		return true

	case 'd', 'D':
		if p.confirmKey != 'd' {
			p.confirmKey = 'd'
			c.setStatus(fmt.Sprintf("危险: 将强制删除 %s 目录与分支 %s，改动不可恢复。再按一次 d 确认 / Esc 取消", p.name, p.branch))
			return true
		}
		c.pendingWT = nil
		if p.kind == "tool_exit" {
			sendWorktreeReply(p.reply, WorktreeActionRemove)
			c.setStatus("已确认强制删除 Worktree " + p.name)
			return true
		}
		var notice, status string
		var err error
		if p.kind == "remove" {
			notice, status, err = c.wt.Remove(p.name, WorktreeActionRemove)
		} else {
			notice, status, err = c.wt.Exit(WorktreeActionRemove)
		}
		if err != nil {
			c.setStatus("强制删除失败: " + err.Error())
			return true
		}
		if notice != "" {
			c.notice(notice)
		}
		c.setStatus(status)
		return true

	default:
		if p.kind == "tool_exit" {
			return true // 等待工具退出确认期间不让杂键流入输入框
		}
		p.confirmKey = 0
		c.setStatus("请按 k 保留 / b 删目录留分支 / d 强制删除 / Esc 取消")
		return true
	}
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
