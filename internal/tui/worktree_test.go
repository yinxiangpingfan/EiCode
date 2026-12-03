package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"eicode/internal/agent"
	"eicode/internal/llm"
	"eicode/internal/store"
	"eicode/internal/tool"
)

type fakeWorktreeController struct {
	active             *WorktreeActive
	mainRepo           string
	items              []WorktreeItem
	activeStatus       WorktreeStatus
	inspectByName      map[string]WorktreeTarget
	inspectErrByName   map[string]error
	enterCalls         []string
	exitCalls          []WorktreeExitAction
	exitExpected       []string
	exitExpectedHead   []string
	exitVerifiedErr    error
	exitVerifiedHook   func() // 返回前回调，用于在"执行瞬间"推进真实目标以模拟漂移
	removeCalls        []string
	removeExpected     []string
	removeExpectedHead []string
	pruneCalls         int
	turnDone           int
	switchCalls        []*store.Session
	switchNotice       string
	newSessionCalls    int
	enterErr           error
	exitErr            error
	removeErr          error
}

func (f *fakeWorktreeController) MainRepo() string        { return f.mainRepo }
func (f *fakeWorktreeController) Active() *WorktreeActive { return f.active }

func (f *fakeWorktreeController) List() (string, []WorktreeItem, error) {
	return f.mainRepo, f.items, nil
}

func (f *fakeWorktreeController) Enter(name string) (string, string, error) {
	f.enterCalls = append(f.enterCalls, name)
	if f.enterErr != nil {
		return "", "", f.enterErr
	}
	if name == "" {
		name = "auto-wt"
	}
	f.active = &WorktreeActive{
		Name:           name,
		Branch:         "eicode/" + name,
		Path:           f.mainRepo + "/.eicode/worktrees/" + name,
		MainRepo:       f.mainRepo,
		OriginalBranch: "main",
	}
	return "已进入 Worktree " + name, "Worktree: " + name, nil
}

func (f *fakeWorktreeController) InspectActive() (WorktreeActive, WorktreeStatus, error) {
	if f.active == nil {
		return WorktreeActive{}, WorktreeStatus{}, errors.New("当前不在任何 Worktree 中")
	}
	return *f.active, f.activeStatus, nil
}

func (f *fakeWorktreeController) Inspect(name string) (WorktreeTarget, error) {
	if err := f.inspectErrByName[name]; err != nil {
		return WorktreeTarget{}, err
	}
	info, ok := f.inspectByName[name]
	if !ok {
		return WorktreeTarget{}, errors.New("未找到 Worktree " + name)
	}
	return info, nil
}

// ExitVerified 记录快照并支持按需注入 ErrWorktreeTargetChanged，模拟执行瞬间目标漂移。
func (f *fakeWorktreeController) ExitVerified(action WorktreeExitAction, expectedBranch, expectedHead string) (string, string, error) {
	f.exitCalls = append(f.exitCalls, action)
	f.exitExpected = append(f.exitExpected, expectedBranch)
	f.exitExpectedHead = append(f.exitExpectedHead, expectedHead)
	if hook := f.exitVerifiedHook; hook != nil {
		hook()
	}
	if err := f.exitVerifiedErr; err != nil {
		err := err
		f.exitVerifiedErr = nil
		return "", "", err
	}
	if f.exitErr != nil {
		return "", "", f.exitErr
	}
	f.active = nil
	return "已退出 Worktree (" + string(action) + ")", "已返回主仓库", nil
}

func (f *fakeWorktreeController) Remove(name, expectedBranch, expectedHead string, action WorktreeExitAction) (string, string, error) {
	f.removeCalls = append(f.removeCalls, name+":"+string(action))
	f.removeExpected = append(f.removeExpected, expectedBranch)
	f.removeExpectedHead = append(f.removeExpectedHead, expectedHead)
	if f.removeErr != nil {
		err := f.removeErr
		f.removeErr = nil
		return "", "", err
	}
	return "已删除 " + name, "已删除 " + name, nil
}

func (f *fakeWorktreeController) Prune() (string, string, error) {
	f.pruneCalls++
	return "已清理 1 个过期 Worktree", "清理完成", nil
}

func (f *fakeWorktreeController) OnTurnDone() { f.turnDone++ }

func (f *fakeWorktreeController) OnSessionSwitch(session *store.Session) string {
	f.switchCalls = append(f.switchCalls, session)
	return f.switchNotice
}

func (f *fakeWorktreeController) OnNewSession(reset func()) {
	f.newSessionCalls++
	if reset != nil {
		reset()
	}
}

func TestWorktreeTitleBadgeAndStatusReport(t *testing.T) {
	c, _ := newTrustTestApp(t, true, false)
	// 会话目录（子目录）、主仓库根目录、Worktree 路径三者各不相同，验证 /status 全部准确呈现。
	c.session.Cwd = "/repo/packages/sub"
	wt := &fakeWorktreeController{mainRepo: "/repo"}
	c.SetWorktree(wt)

	if strings.Contains(c.title(), "[wt:") {
		t.Fatalf("未进入 Worktree 时标题不应含徽标: %q", c.title())
	}
	inactiveRep := c.statusReport()
	for _, want := range []string{"目录: /repo/packages/sub", "主仓库: /repo", "Worktree: 未激活（主仓库）"} {
		if !strings.Contains(inactiveRep, want) {
			t.Fatalf("未激活时 /status 缺少 %q:\n%s", want, inactiveRep)
		}
	}

	c.worktreeEnterCommand("feat-a")
	if !strings.Contains(c.title(), "[wt:feat-a · eicode/feat-a]") {
		t.Fatalf("激活后标题应包含 Worktree 徽标: %q", c.title())
	}
	activeRep := c.statusReport()
	for _, want := range []string{
		"目录: /repo/packages/sub",
		"主仓库: /repo",
		"Worktree: feat-a (分支 eicode/feat-a) · /repo/.eicode/worktrees/feat-a",
	} {
		if !strings.Contains(activeRep, want) {
			t.Fatalf("激活后 /status 缺少 %q:\n%s", want, activeRep)
		}
	}
}

func TestWorktreeListAndPruneCommands(t *testing.T) {
	c, _ := newTrustTestApp(t, true, false)
	if !strings.Contains(c.worktreeListReport(), "不是 Git 仓库") {
		t.Fatalf("未配置 controller 时应提示非 Git 仓库: %q", c.worktreeListReport())
	}

	wt := &fakeWorktreeController{
		mainRepo: "/repo",
		items: []WorktreeItem{
			{
				Name:         "feat-a",
				Branch:       "eicode/feat-a",
				Path:         "/repo/.eicode/worktrees/feat-a",
				Active:       true,
				LastActiveAt: time.Date(2026, 4, 1, 10, 30, 0, 0, time.Local),
				Status:       WorktreeStatus{Dirty: true, ModifiedFiles: 2, Ahead: 1},
			},
			{
				Name:          "feat-b",
				Branch:        "eicode/feat-b",
				Path:          "/repo/.eicode/worktrees/feat-b",
				LockedByOther: true,
				Status:        WorktreeStatus{},
			},
		},
	}
	c.SetWorktree(wt)

	out := c.worktreeListReport()
	for _, want := range []string{"主仓库: /repo", "* feat-a (eicode/feat-a)", "当前活跃", "2 修改 / 领先 1 提交", "feat-b (eicode/feat-b)", "他进程占用", "干净"} {
		if !strings.Contains(out, want) {
			t.Fatalf("列表输出缺少 %q:\n%s", want, out)
		}
	}

	c.worktreePruneCommand()
	if wt.pruneCalls != 1 {
		t.Fatalf("pruneCalls = %d, want 1", wt.pruneCalls)
	}
}

func TestWorktreeExitCleanAutoRemovesWithoutForce(t *testing.T) {
	c, _ := newTrustTestApp(t, true, false)
	wt := &fakeWorktreeController{
		mainRepo:     "/repo",
		activeStatus: WorktreeStatus{}, // 干净且 0 领先
	}
	c.SetWorktree(wt)
	c.worktreeEnterCommand("clean-wt")

	c.worktreeExitCommand()
	if c.pendingWT != nil {
		t.Fatal("干净无提交的 worktree 退出不应弹确认卡")
	}
	if len(wt.exitCalls) != 1 || wt.exitCalls[0] != WorktreeActionRemoveClean {
		t.Fatalf("自动清理必须使用非强制动作 remove_clean，got %v", wt.exitCalls)
	}
}

func TestWorktreeExitConfirmCardKeys(t *testing.T) {
	t.Run("keep with k", func(t *testing.T) {
		c, _ := newTrustTestApp(t, true, false)
		wt := &fakeWorktreeController{
			mainRepo:     "/repo",
			activeStatus: WorktreeStatus{Dirty: true, ModifiedFiles: 1},
		}
		c.SetWorktree(wt)
		c.worktreeEnterCommand("dirty-k")
		c.worktreeExitCommand()
		if c.pendingWT == nil {
			t.Fatal("脏 worktree 退出应弹确认卡")
		}
		if !c.handleWorktreeKey('k', false) {
			t.Fatal("k 应被消费")
		}
		if c.pendingWT != nil || len(wt.exitCalls) != 1 || wt.exitCalls[0] != WorktreeActionKeep {
			t.Fatalf("k 后状态异常: pending=%v exitCalls=%v", c.pendingWT, wt.exitCalls)
		}
	})

	t.Run("dirty b requires distinct y confirm and ignores repeated b; clean ahead b is single-press", func(t *testing.T) {
		c, _ := newTrustTestApp(t, true, false)
		wt := &fakeWorktreeController{
			mainRepo:     "/repo",
			activeStatus: WorktreeStatus{Dirty: true, UntrackedFiles: 1},
		}
		c.SetWorktree(wt)
		c.worktreeEnterCommand("dirty-b")
		c.worktreeExitCommand()
		if !c.handleWorktreeKey('b', false) || c.pendingWT == nil || len(wt.exitCalls) != 0 {
			t.Fatalf("脏态第一次按 b 应只进入二次确认: pending=%v exitCalls=%v", c.pendingWT, wt.exitCalls)
		}
		// 模拟终端自动重复上报 b：绝不能触发删除！
		if !c.handleWorktreeKey('b', false) || c.pendingWT == nil || len(wt.exitCalls) != 0 {
			t.Fatalf("重复按 b 不应触发删除: pending=%v exitCalls=%v", c.pendingWT, wt.exitCalls)
		}
		// 按独立确认键 y 才执行 branch_kept_force
		if !c.handleWorktreeKey('y', false) || c.pendingWT != nil || len(wt.exitCalls) != 1 || wt.exitCalls[0] != WorktreeActionBranchKeptForce {
			t.Fatalf("按 y 应执行 branch_kept_force: pending=%v exitCalls=%v", c.pendingWT, wt.exitCalls)
		}

		// 仅领先提交但工作区干净时，按一次 b 走非强制 branch_kept
		wt.activeStatus = WorktreeStatus{Dirty: false, Ahead: 2}
		wt.exitCalls = nil
		c.worktreeEnterCommand("ahead-b")
		c.worktreeExitCommand()
		if !c.handleWorktreeKey('b', false) || c.pendingWT != nil || len(wt.exitCalls) != 1 || wt.exitCalls[0] != WorktreeActionBranchKept {
			t.Fatalf("干净领先提交按一次 b 应执行 branch_kept: pending=%v exitCalls=%v", c.pendingWT, wt.exitCalls)
		}
	})

	t.Run("force delete d requires distinct y confirm, ignores repeated d, and Esc/n cancels", func(t *testing.T) {
		c, _ := newTrustTestApp(t, true, false)
		wt := &fakeWorktreeController{
			mainRepo:     "/repo",
			activeStatus: WorktreeStatus{Ahead: 1},
		}
		c.SetWorktree(wt)
		c.worktreeEnterCommand("ahead-d")
		c.worktreeExitCommand()
		if !c.handleWorktreeKey('d', false) || c.pendingWT == nil || len(wt.exitCalls) != 0 {
			t.Fatalf("第一次按 d 应等待二次确认: pending=%v exitCalls=%v", c.pendingWT, wt.exitCalls)
		}
		// 模拟按键自动重复再次上报 d：绝不能触发删除！
		if !c.handleWorktreeKey('d', false) || c.pendingWT == nil || len(wt.exitCalls) != 0 {
			t.Fatalf("重复按 d 不应触发强删: pending=%v exitCalls=%v", c.pendingWT, wt.exitCalls)
		}
		if !c.handleWorktreeKey(27, true) || c.pendingWT != nil || len(wt.exitCalls) != 0 {
			t.Fatalf("按 Esc 应取消确认卡: pending=%v exitCalls=%v", c.pendingWT, wt.exitCalls)
		}

		c.worktreeExitCommand()
		c.handleWorktreeKey('d', false)
		if !c.handleWorktreeKey('n', false) || c.pendingWT != nil || len(wt.exitCalls) != 0 {
			t.Fatalf("第二阶段按 n 应取消确认卡: pending=%v exitCalls=%v", c.pendingWT, wt.exitCalls)
		}

		c.worktreeExitCommand()
		c.handleWorktreeKey('d', false)
		if !c.handleWorktreeKey('y', false) || c.pendingWT != nil || len(wt.exitCalls) != 1 || wt.exitCalls[0] != WorktreeActionForceRemove {
			t.Fatalf("按 d 再按 y 应执行 force_remove: pending=%v exitCalls=%v", c.pendingWT, wt.exitCalls)
		}
	})
}

func TestWorktreeRemoveRejectsActiveAndDistinguishesCleanVsForce(t *testing.T) {
	c, _ := newTrustTestApp(t, true, false)
	wt := &fakeWorktreeController{
		mainRepo: "/repo",
		inspectByName: map[string]WorktreeTarget{
			"other-dirty": {
				Branch: "eicode/other-dirty",
				Head:   "aaaa1111222233334444",
				Path:   "/repo/.eicode/worktrees/other-dirty",
				Status: WorktreeStatus{Dirty: true, ModifiedFiles: 1},
			},
			"other-clean": {
				Branch: "eicode/other-clean",
				Head:   "bbbb1111222233334444",
				Path:   "/repo/.eicode/worktrees/other-clean",
				Status: WorktreeStatus{},
			},
		},
	}
	c.SetWorktree(wt)
	c.worktreeEnterCommand("active-wt")

	// 拒绝删除当前活跃 worktree
	c.worktreeRemoveCommand("active-wt")
	if !strings.Contains(c.status.Get(), "/worktree exit") {
		t.Fatalf("应拒绝删除当前活跃 worktree: %q", c.status.Get())
	}

	// 干净的直接走非强制 remove_clean
	c.worktreeRemoveCommand("other-clean")
	if len(wt.removeCalls) != 1 || wt.removeCalls[0] != "other-clean:remove_clean" {
		t.Fatalf("removeCalls = %v, want [other-clean:remove_clean]", wt.removeCalls)
	}
	if wt.removeExpectedHead[0] != "bbbb1111222233334444" {
		t.Fatalf("removeExpectedHead[0] = %q, want bbbb1111222233334444", wt.removeExpectedHead[0])
	}

	// 脏的弹确认卡，按 d 再按 y 执行 force_remove
	c.worktreeRemoveCommand("other-dirty")
	if c.pendingWT == nil || c.pendingWT.kind != "remove" {
		t.Fatalf("应弹出 remove 确认卡: %+v", c.pendingWT)
	}
	c.handleWorktreeKey('d', false)
	c.handleWorktreeKey('y', false)
	if len(wt.removeCalls) != 2 || wt.removeCalls[1] != "other-dirty:force_remove" {
		t.Fatalf("removeCalls = %v", wt.removeCalls)
	}
	if wt.removeExpectedHead[1] != "aaaa1111222233334444" {
		t.Fatalf("removeExpectedHead[1] = %q, want aaaa1111222233334444", wt.removeExpectedHead[1])
	}
}

func TestWorktreeRemoveLockedRejectsBeforeConfirmAndReverifiesTarget(t *testing.T) {
	c, _ := newTrustTestApp(t, true, false)
	wt := &fakeWorktreeController{
		mainRepo: "/repo",
		inspectErrByName: map[string]error{
			"locked-wt": errors.New("Worktree locked-wt 正被其他进程占用，无法删除"),
		},
		inspectByName: map[string]WorktreeTarget{
			"switched-wt": {
				Branch: "other-branch",
				Head:   "1111111aaaaaaa",
				Path:   "/repo/.eicode/worktrees/switched-wt",
				Status: WorktreeStatus{Ahead: 1},
			},
		},
	}
	c.SetWorktree(wt)

	// 1. 被其他进程占用时必须在打开确认卡之前直接拒绝
	c.worktreeRemoveCommand("locked-wt")
	if c.pendingWT != nil {
		t.Fatalf("被其他进程占用时不得弹出确认卡: %+v", c.pendingWT)
	}
	if !strings.Contains(c.status.Get(), "正被其他进程占用") {
		t.Fatalf("状态栏应提示被其他进程占用: %q", c.status.Get())
	}
	if len(wt.removeCalls) != 0 {
		t.Fatalf("被占用时不得调用 Remove: %v", wt.removeCalls)
	}

	// 2. 切换到其他分支的 Worktree：确认卡必须展示实际 Git 分支 other-branch 而非 eicode/switched-wt
	c.worktreeRemoveCommand("switched-wt")
	if c.pendingWT == nil || c.pendingWT.branch != "other-branch" || c.pendingWT.head != "1111111aaaaaaa" {
		t.Fatalf("确认卡应记录实际 Git 分支与 HEAD，实际: %+v", c.pendingWT)
	}
	lastCard := ""
	if n := len(c.chat.entries); n > 0 {
		lastCard = c.chat.entries[n-1].Notice
	}
	if !strings.Contains(lastCard, "other-branch") || strings.Contains(lastCard, "eicode/switched-wt") {
		t.Fatalf("确认卡应展示真实分支 other-branch 且不误报 eicode/switched-wt:\n%s", lastCard)
	}

	// 3. 确认卡展示后、用户按 d+y 前同一分支新增了第 2 个提交（Branch 未变但 Head 推进）：
	//    执行前二次核验必须中止删除并重新弹出展示新 HEAD 的确认卡
	wt.inspectByName["switched-wt"] = WorktreeTarget{
		Branch: "other-branch",
		Head:   "2222222bbbbbbb",
		Path:   "/repo/.eicode/worktrees/switched-wt",
		Status: WorktreeStatus{Ahead: 2},
	}
	c.handleWorktreeKey('d', false)
	c.handleWorktreeKey('y', false)
	if len(wt.removeCalls) != 0 {
		t.Fatalf("同分支 HEAD 推进时不得调用 Remove: %v", wt.removeCalls)
	}
	if c.pendingWT == nil || c.pendingWT.branch != "other-branch" || c.pendingWT.head != "2222222bbbbbbb" {
		t.Fatalf("同分支 HEAD 推进后应重新打开携带新 HEAD 的确认卡，实际: %+v", c.pendingWT)
	}
	if n := len(c.chat.entries); n == 0 || !strings.Contains(c.chat.entries[n-1].Notice, "1111111") || !strings.Contains(c.chat.entries[n-1].Notice, "2222222") {
		t.Fatalf("重弹确认卡应展示旧/新 HEAD 变化提示: %q", c.chat.entries[len(c.chat.entries)-1].Notice)
	}

	// 4. 分支本身切换到 third-branch：同样中止并重弹
	wt.inspectByName["switched-wt"] = WorktreeTarget{
		Branch: "third-branch",
		Head:   "3333333ccccccc",
		Path:   "/repo/.eicode/worktrees/switched-wt",
		Status: WorktreeStatus{Ahead: 2},
	}
	c.handleWorktreeKey('d', false)
	c.handleWorktreeKey('y', false)
	if len(wt.removeCalls) != 0 {
		t.Fatalf("执行前核验发现分支变化时不得调用 Remove: %v", wt.removeCalls)
	}
	if c.pendingWT == nil || c.pendingWT.branch != "third-branch" || c.pendingWT.head != "3333333ccccccc" {
		t.Fatalf("分支变化后应重新打开展示 third-branch 的确认卡，实际: %+v", c.pendingWT)
	}

	// 5. 即使在 pre-inspect 之后、Remove 执行瞬间发生竞态漂移（ErrWorktreeTargetChanged），也应重新弹出确认卡
	wt.removeErr = ErrWorktreeTargetChanged
	wt.inspectByName["switched-wt"] = WorktreeTarget{
		Branch: "third-branch",
		Head:   "3333333ccccccc",
		Path:   "/repo/.eicode/worktrees/switched-wt",
		Status: WorktreeStatus{Ahead: 2},
	}
	c.handleWorktreeKey('d', false)
	c.handleWorktreeKey('y', false)
	if len(wt.removeCalls) != 1 || wt.removeExpected[0] != "third-branch" || wt.removeExpectedHead[0] != "3333333ccccccc" {
		t.Fatalf("应携带 expectedBranch+expectedHead 调用 Remove: calls=%v expected=%v heads=%v", wt.removeCalls, wt.removeExpected, wt.removeExpectedHead)
	}
	if c.pendingWT == nil {
		t.Fatal("Remove 返回 ErrWorktreeTargetChanged 时应重新弹出确认卡")
	}

	// 6. 再次确认后目标稳定，才真正完成删除
	c.handleWorktreeKey('d', false)
	c.handleWorktreeKey('y', false)
	if c.pendingWT != nil {
		t.Fatalf("二次确认目标未漂移后应关闭确认卡: %+v", c.pendingWT)
	}
	if len(wt.removeCalls) != 2 || wt.removeCalls[1] != "switched-wt:force_remove" || wt.removeExpected[1] != "third-branch" || wt.removeExpectedHead[1] != "3333333ccccccc" {
		t.Fatalf("最终删除调用异常: calls=%v expected=%v heads=%v", wt.removeCalls, wt.removeExpected, wt.removeExpectedHead)
	}
}

// /wt exit 确认卡：d 与 y 之间目标漂移（切分支 / 同分支推进 / 执行瞬间漂移）必须中止并重开确认卡，
// 且 ExitVerified 必须携带卡片快照 (branch, head)，绝不删除卡片所示之外的分支。
func TestWorktreeExitConfirmDriftRequiresReconfirmation(t *testing.T) {
	c, _ := newTrustTestApp(t, true, false)
	wt := &fakeWorktreeController{
		mainRepo:     "/repo",
		activeStatus: WorktreeStatus{Ahead: 1},
		active: &WorktreeActive{
			Name:   "exit-drift",
			Branch: "eicode/exit-drift",
			Head:   "1111111aaaaaaa",
			Path:   "/repo/.eicode/worktrees/exit-drift",
		},
	}
	c.SetWorktree(wt)
	c.worktreeExitCommand()
	if c.pendingWT == nil || c.pendingWT.head != "1111111aaaaaaa" {
		t.Fatalf("exit 确认卡应记录快照 head，实际: %+v", c.pendingWT)
	}

	// 1. d 与 y 之间切到 other-branch：执行前核验必须中止并重开展示新分支的确认卡
	wt.active.Branch = "other-branch"
	c.handleWorktreeKey('d', false)
	c.handleWorktreeKey('y', false)
	if len(wt.exitCalls) != 0 {
		t.Fatalf("切分支后不得执行 ExitVerified: %v", wt.exitCalls)
	}
	if c.pendingWT == nil || c.pendingWT.branch != "other-branch" {
		t.Fatalf("应重开展示 other-branch 的确认卡，实际: %+v", c.pendingWT)
	}

	// 2. 同分支新增提交（Head 推进）且新增未追踪文件：重开卡必须用最新状态渲染（披露未追踪文件、b 需二次确认），不得沿用旧卡状态
	wt.active.Head = "2222222bbbbbbb"
	wt.activeStatus = WorktreeStatus{Ahead: 2, Dirty: true, UntrackedFiles: 3}
	c.handleWorktreeKey('d', false)
	c.handleWorktreeKey('y', false)
	if len(wt.exitCalls) != 0 {
		t.Fatalf("同分支 HEAD 推进后不得执行 ExitVerified: %v", wt.exitCalls)
	}
	if c.pendingWT == nil || c.pendingWT.head != "2222222bbbbbbb" {
		t.Fatalf("应重开携带新 HEAD 的确认卡，实际: %+v", c.pendingWT)
	}
	if !c.pendingWT.status.Dirty || c.pendingWT.status.UntrackedFiles != 3 || c.pendingWT.status.Ahead != 2 {
		t.Fatalf("重开卡必须使用本次 InspectActive 返回的最新状态渲染，实际 status=%+v", c.pendingWT.status)
	}
	if n := len(c.chat.entries); n == 0 || !strings.Contains(c.chat.entries[n-1].Notice, "未追踪") {
		t.Fatalf("重开卡文案应披露新增的未追踪文件: %q", c.chat.entries[len(c.chat.entries)-1].Notice)
	}
	// 新卡为脏态：按 b 必须进入二次确认而非直接执行
	c.handleWorktreeKey('b', false)
	if c.pendingWT == nil || len(wt.exitCalls) != 0 {
		t.Fatalf("脏态重开卡按 b 应进入二次确认: pending=%v exitCalls=%v", c.pendingWT, wt.exitCalls)
	}
	// 取消二次确认回到第一阶段卡（快照 other-branch@2222222），并把状态恢复为非脏以便继续后续阶段
	wt.activeStatus = WorktreeStatus{Ahead: 1}
	c.pendingWT.confirmKey = 0
	if n := len(c.chat.entries); n == 0 || !strings.Contains(c.chat.entries[n-1].Notice, "1111111") || !strings.Contains(c.chat.entries[n-1].Notice, "2222222") {
		t.Fatalf("重弹确认卡应展示旧/新快照变化提示: %q", c.chat.entries[len(c.chat.entries)-1].Notice)
	}

	// 3. pre-inspect 通过（快照一致）但执行瞬间漂移（ExitVerified 返回 ErrWorktreeTargetChanged）：仍应重开而非报错。
	//    模拟方式：pre-inspect 时快照仍一致；ExitVerified 返回漂移错误的同时真实目标已推进到 3333333。
	wt.exitVerifiedErr = ErrWorktreeTargetChanged
	wt.exitVerifiedHook = func() { wt.active.Head = "3333333ccccccc" }
	c.handleWorktreeKey('d', false)
	c.handleWorktreeKey('y', false)
	if len(wt.exitCalls) != 1 || wt.exitExpected[0] != "other-branch" || wt.exitExpectedHead[0] != "2222222bbbbbbb" {
		t.Fatalf("应以卡片快照调用 ExitVerified: calls=%v expected=%v heads=%v", wt.exitCalls, wt.exitExpected, wt.exitExpectedHead)
	}
	if c.pendingWT == nil || c.pendingWT.head != "3333333ccccccc" {
		t.Fatalf("执行瞬间漂移应重开展示新 HEAD 的确认卡，实际: %+v", c.pendingWT)
	}

	// 4. 目标稳定后二次确认才真正执行
	c.handleWorktreeKey('d', false)
	c.handleWorktreeKey('y', false)
	if c.pendingWT != nil {
		t.Fatalf("目标稳定后应关闭确认卡: %+v", c.pendingWT)
	}
	if len(wt.exitCalls) != 2 || wt.exitExpected[1] != "other-branch" || wt.exitExpectedHead[1] != "3333333ccccccc" {
		t.Fatalf("最终执行应以最新快照调用 ExitVerified: calls=%v expected=%v heads=%v", wt.exitCalls, wt.exitExpected, wt.exitExpectedHead)
	}
}

func TestWorktreeDetachedHeadDisablesBranchKept(t *testing.T) {
	t.Run("remove on clean detached HEAD disables b and guides branch creation or d+y", func(t *testing.T) {
		c, _ := newTrustTestApp(t, true, false)
		wt := &fakeWorktreeController{
			mainRepo: "/repo",
			inspectByName: map[string]WorktreeTarget{
				"detached-wt": {
					Branch: "",
					Head:   "deadbeef12345678",
					Path:   "/repo/.eicode/worktrees/detached-wt",
					Status: WorktreeStatus{Dirty: false, Ahead: 1},
				},
			},
		}
		c.SetWorktree(wt)

		c.worktreeRemoveCommand("detached-wt")
		if c.pendingWT == nil || c.pendingWT.branch != "" {
			t.Fatalf("detached HEAD 应打开确认卡且 branch 为空: %+v", c.pendingWT)
		}
		card := c.chat.entries[len(c.chat.entries)-1].Notice
		if !strings.Contains(card, "[b] 已禁用") || !strings.Contains(card, "git switch -c") || strings.Contains(card, "提交保留在分支中") {
			t.Fatalf("detached HEAD 确认卡必须明确禁用 [b] 且不得声称提交保留在分支中:\n%s", card)
		}

		// 按 b / B 绝不能删除目录或进入二次确认
		for _, r := range []rune{'b', 'B'} {
			if !c.handleWorktreeKey(r, false) {
				t.Fatalf("按 %q 应被确认卡消费", r)
			}
			if c.pendingWT == nil || c.pendingWT.confirmKey != 0 || len(wt.removeCalls) != 0 {
				t.Fatalf("detached HEAD 下按 %q 不得删除或进入二次确认: pending=%+v removeCalls=%v", r, c.pendingWT, wt.removeCalls)
			}
			if !strings.Contains(c.status.Get(), "detached HEAD") || !strings.Contains(c.status.Get(), "已禁用") {
				t.Fatalf("按 %q 后状态栏应提示 detached HEAD 下 b 已禁用: %q", r, c.status.Get())
			}
		}

		// 显式 d + y 才执行强制删除
		c.handleWorktreeKey('d', false)
		if c.pendingWT == nil || c.pendingWT.confirmKey != 'd' || len(wt.removeCalls) != 0 {
			t.Fatalf("按 d 应进入二次确认: pending=%+v removeCalls=%v", c.pendingWT, wt.removeCalls)
		}
		c.handleWorktreeKey('y', false)
		if c.pendingWT != nil || len(wt.removeCalls) != 1 || wt.removeCalls[0] != "detached-wt:force_remove" {
			t.Fatalf("d+y 后应执行 force_remove: pending=%+v removeCalls=%v", c.pendingWT, wt.removeCalls)
		}
	})

	t.Run("exit on clean detached HEAD disables b and keeps worktree intact", func(t *testing.T) {
		c, _ := newTrustTestApp(t, true, false)
		wt := &fakeWorktreeController{
			mainRepo: "/repo",
			active: &WorktreeActive{
				Name:           "detached-act",
				Branch:         "",
				Path:           "/repo/.eicode/worktrees/detached-act",
				MainRepo:       "/repo",
				OriginalBranch: "main",
			},
			activeStatus: WorktreeStatus{Dirty: false, Ahead: 1},
		}
		c.SetWorktree(wt)

		c.worktreeExitCommand()
		if c.pendingWT == nil || c.pendingWT.branch != "" {
			t.Fatalf("活跃 detached HEAD 退出应弹确认卡: %+v", c.pendingWT)
		}
		c.handleWorktreeKey('b', false)
		if c.pendingWT == nil || len(wt.exitCalls) != 0 {
			t.Fatalf("活跃 detached HEAD 按 b 不得触发 Exit: pending=%+v exitCalls=%v", c.pendingWT, wt.exitCalls)
		}
		// 按 k 可安全保留
		c.handleWorktreeKey('k', false)
		if c.pendingWT != nil || len(wt.exitCalls) != 1 || wt.exitCalls[0] != WorktreeActionKeep {
			t.Fatalf("按 k 应执行 keep: pending=%+v exitCalls=%v", c.pendingWT, wt.exitCalls)
		}
	})

	t.Run("tool_exit on detached HEAD disables b", func(t *testing.T) {
		c, _ := newTrustTestApp(t, true, false)
		c.beginWorktreePrompts()
		defer c.endWorktreePrompts()
		turnCtx := c.beginWorktreeTurn(context.Background())
		defer c.endWorktreeTurn()
		c.turn = make(chan agent.Event)

		resCh := make(chan WorktreeExitAction, 1)
		go func() {
			resCh <- c.PromptWorktreeExit(turnCtx, "detached-tool", "", "", "/repo/.eicode/worktrees/detached-tool", WorktreeStatus{Ahead: 1})
		}()

		req := <-c.wtPrompts
		c.openToolWorktreePrompt(req)
		c.handleWorktreeKey('b', false)
		if c.pendingWT == nil {
			t.Fatal("tool_exit detached HEAD 按 b 不应关闭确认卡或返回 branch_kept")
		}
		c.handleWorktreeKey('n', false)
		if got := <-resCh; got != WorktreeActionCancel {
			t.Fatalf("按 n 后工具应收到 cancel，got %q", got)
		}
	})
}

func TestToolWorktreePromptLifecycleAndCancellation(t *testing.T) {
	t.Run("before Run returns cancel immediately without blocking", func(t *testing.T) {
		c, _ := newTrustTestApp(t, true, false)
		// 异步 + 短超时：若运行期校验回归让请求入队，同步调用会卡到整包超时。
		done := make(chan WorktreeExitAction, 1)
		go func() {
			done <- c.PromptWorktreeExit(context.Background(), "feat-tool", "eicode/feat-tool", "", "/repo/.eicode/worktrees/feat-tool", WorktreeStatus{Dirty: true})
		}()
		select {
		case act := <-done:
			if act != WorktreeActionCancel {
				t.Fatalf("Run 启动前调用应立即返回 cancel，got %q", act)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Run 启动前的调用必须立即返回，实际阻塞（疑似运行期校验回归）")
		}
	})

	t.Run("active turn roundtrip", func(t *testing.T) {
		c, _ := newTrustTestApp(t, true, false)
		wt := &fakeWorktreeController{mainRepo: "/repo"}
		c.SetWorktree(wt)
		c.beginWorktreePrompts()
		defer c.endWorktreePrompts()
		turnCtx := c.beginWorktreeTurn(context.Background())
		c.turn = make(chan agent.Event) // 模拟活跃回合

		done := make(chan WorktreeExitAction, 1)
		go func() {
			done <- c.PromptWorktreeExit(turnCtx, "feat-tool", "eicode/feat-tool", "", "/repo/.eicode/worktrees/feat-tool", WorktreeStatus{Dirty: true, ModifiedFiles: 1})
		}()

		select {
		case req := <-c.wtPrompts:
			c.openToolWorktreePrompt(req)
		case <-time.After(time.Second):
			t.Fatal("未收到 wtPrompts 请求")
		}
		if c.pendingWT == nil {
			t.Fatal("活跃回合应弹出确认卡")
		}
		// 工具确认期间杂键被吞但不关闭
		if !c.handleWorktreeKey('x', false) || c.pendingWT == nil {
			t.Fatal("工具退出确认期间杂键应被吞并保持确认卡")
		}
		// 按 k 回复保留
		if !c.handleWorktreeKey('k', false) {
			t.Fatal("k 应消费并回复")
		}
		select {
		case act := <-done:
			if act != WorktreeActionKeep {
				t.Fatalf("PromptWorktreeExit = %q, want keep", act)
			}
		case <-time.After(time.Second):
			t.Fatal("等待回复超时")
		}
	})

	t.Run("stage 1 n cancels both slash and tool confirm cards", func(t *testing.T) {
		c, _ := newTrustTestApp(t, true, false)
		wt := &fakeWorktreeController{
			mainRepo:     "/repo",
			active:       &WorktreeActive{Name: "feat-n", Branch: "eicode/feat-n", Path: "/repo/.eicode/worktrees/feat-n"},
			activeStatus: WorktreeStatus{Dirty: true, ModifiedFiles: 1},
		}
		c.SetWorktree(wt)

		// 1) /wt exit 刚打开确认卡就按 n 应立即取消
		c.worktreeExitCommand()
		if c.pendingWT == nil {
			t.Fatal("应已打开 /wt exit 确认卡")
		}
		if !c.handleWorktreeKey('n', false) {
			t.Fatal("第一阶段按 n 应被消费")
		}
		if c.pendingWT != nil {
			t.Fatal("第一阶段按 n 应关闭确认卡")
		}
		if len(wt.exitCalls) != 0 {
			t.Fatalf("第一阶段按 n 不得执行退出，got %v", wt.exitCalls)
		}

		// 2) 工具确认卡刚打开就按 n 应立即取消并回复 cancel
		c.beginWorktreePrompts()
		defer c.endWorktreePrompts()
		_ = c.beginWorktreeTurn(context.Background())
		c.turn = make(chan agent.Event)
		_, turnID, _ := c.worktreeTurnSnapshot()
		reply := make(chan WorktreeExitAction, 1)
		c.openToolWorktreePrompt(WorktreePromptRequest{
			Ctx:    context.Background(),
			TurnID: turnID,
			Name:   "feat-n",
			Branch: "eicode/feat-n",
			Path:   "/repo/.eicode/worktrees/feat-n",
			Status: WorktreeStatus{Dirty: true},
			Reply:  reply,
		})
		if c.pendingWT == nil {
			t.Fatal("应已打开工具确认卡")
		}
		if !c.handleWorktreeKey('n', false) {
			t.Fatal("工具确认卡第一阶段按 n 应被消费")
		}
		if c.pendingWT != nil {
			t.Fatal("工具确认卡第一阶段按 n 应关闭确认卡")
		}
		if act := <-reply; act != WorktreeActionCancel {
			t.Fatalf("工具确认卡按 n 应回复 cancel，got %q", act)
		}
	})

	t.Run("cross-turn token binding and deterministic turnDone unblocking", func(t *testing.T) {
		c, _ := newTrustTestApp(t, true, false)
		c.beginWorktreePrompts()
		defer c.endWorktreePrompts()

		// 拒绝路径一律异步发起 + 短超时：若回合校验回归让请求入队，同步调用会因无人消费/应答而卡到整包超时。
		// mustCancelImmediately 要求调用在短时间内自行返回 cancel，且不发生入队、不弹卡。
		mustCancelImmediately := func(label string, callCtx context.Context, name string) {
			t.Helper()
			queuedBefore := len(c.wtPrompts)
			done := make(chan WorktreeExitAction, 1)
			go func() {
				done <- c.PromptWorktreeExit(callCtx, name, "eicode/"+name, "", "/repo/.eicode/worktrees/"+name, WorktreeStatus{Dirty: true})
			}()
			select {
			case act := <-done:
				if act != WorktreeActionCancel {
					t.Fatalf("%s：应在入队前立即返回 cancel，got %q", label, act)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("%s：被拒绝的调用必须在入队前立即返回，实际阻塞（疑似回合校验回归导致请求入队）", label)
			}
			if len(c.wtPrompts) != queuedBefore || c.pendingWT != nil {
				t.Fatalf("%s：被拒绝的调用绝不能入队或弹卡: queued=%d pending=%+v", label, len(c.wtPrompts), c.pendingWT)
			}
		}

		// 1) 无活跃回合时 PromptWorktreeExit 应立即返回 cancel
		mustCancelImmediately("无活跃回合", context.Background(), "no-turn")

		// 2) 回合 1 活跃期间，缺少发起回合标识的裸 context.Background() 或其他 ChatApp 的 token 均必须在入队前被拒绝
		turn1Ctx := c.beginWorktreeTurn(context.Background())
		c.turn = make(chan agent.Event)
		_, turn1ID, _ := c.worktreeTurnSnapshot()
		mustCancelImmediately("缺少回合标识", context.Background(), "unbound")
		otherApp, _ := newTrustTestApp(t, true, false)
		otherTurnCtx := otherApp.beginWorktreeTurn(context.Background())
		mustCancelImmediately("其他 ChatApp 的回合标识", otherTurnCtx, "wrong-app")
		if len(c.wtPrompts) != 0 {
			t.Fatalf("被拒绝的无标识调用绝不能入队，len=%d", len(c.wtPrompts))
		}

		// 3) 回合 1 派发时绑定了标识的独立（未取消）context，若被调度延迟到回合 2 才进入 PromptWorktreeExit，
		//    必须在入队前被拒绝，绝不能被误标成回合 2 并弹出确认卡
		delayedTurn1Ctx := context.WithoutCancel(turn1Ctx)
		c.finishStream()
		_ = c.beginWorktreeTurn(context.Background())
		c.turn = make(chan agent.Event)
		mustCancelImmediately("延迟到回合 2 的回合 1 独立 context", delayedTurn1Ctx, "delayed-turn1")
		c.finishStream()

		// 4) 同步点验证入队阶段阻塞：仅关闭 turnDone（不调用 finishStream / 不清空队列）即可解除阻塞返回 cancel
		enqueueTurnCtx := context.WithoutCancel(c.beginWorktreeTurn(context.Background()))
		c.turn = make(chan agent.Event)
		_, enqueueTurnID, _ := c.worktreeTurnSnapshot()
		blockerReply := make(chan WorktreeExitAction, 1)
		c.wtPrompts <- WorktreePromptRequest{Ctx: context.Background(), TurnID: enqueueTurnID, Name: "blocker", Reply: blockerReply}

		enteredEnqueue := make(chan struct{})
		c.wtRunMu.Lock()
		c.wtOnBeforeEnqueue = func() { close(enteredEnqueue) }
		c.wtOnBeforeWaitReply = nil
		c.wtRunMu.Unlock()

		enqueueDone := make(chan WorktreeExitAction, 1)
		go func() {
			enqueueDone <- c.PromptWorktreeExit(enqueueTurnCtx, "block-enqueue", "eicode/block-enqueue", "", "/repo/.eicode/worktrees/block-enqueue", WorktreeStatus{Dirty: true})
		}()
		select {
		case <-enteredEnqueue:
		case <-time.After(time.Second):
			t.Fatal("等待 PromptWorktreeExit 到达入队同步点超时")
		}
		// 仅关闭当前回合的 turnDone，blocker 仍留在缓冲槽里，证明确实由入队 select 的 <-turnDone 唤醒
		c.endWorktreeTurn()
		select {
		case act := <-enqueueDone:
			if act != WorktreeActionCancel {
				t.Fatalf("入队阻塞遇 turnDone 关闭应返回 cancel，got %q", act)
			}
		case <-time.After(time.Second):
			t.Fatal("turnDone 关闭后入队阻塞的 PromptWorktreeExit 仍未解除")
		}
		if len(c.wtPrompts) != 1 || len(blockerReply) != 0 {
			t.Fatalf("入队阶段测试不应清空 blocker 队列: queued=%d blockerReplied=%d", len(c.wtPrompts), len(blockerReply))
		}
		<-c.wtPrompts // 清理测试占位请求
		c.turn = nil

		// 5) 同步点验证等待应答阶段阻塞：入队成功并被取出但不回复 req.Reply，仅关闭 turnDone 即可解除阻塞返回 cancel
		waitTurnCtx := context.WithoutCancel(c.beginWorktreeTurn(context.Background()))
		c.turn = make(chan agent.Event)
		enteredWaitReply := make(chan struct{})
		c.wtRunMu.Lock()
		c.wtOnBeforeEnqueue = nil
		c.wtOnBeforeWaitReply = func() { close(enteredWaitReply) }
		c.wtRunMu.Unlock()

		waitDone := make(chan WorktreeExitAction, 1)
		go func() {
			waitDone <- c.PromptWorktreeExit(waitTurnCtx, "block-reply", "eicode/block-reply", "", "/repo/.eicode/worktrees/block-reply", WorktreeStatus{Dirty: true})
		}()
		select {
		case <-enteredWaitReply:
		case <-time.After(time.Second):
			t.Fatal("等待 PromptWorktreeExit 到达等待应答同步点超时")
		}
		req := <-c.wtPrompts // 取出请求但刻意不向 req.Reply 发送应答
		c.endWorktreeTurn()
		select {
		case act := <-waitDone:
			if act != WorktreeActionCancel {
				t.Fatalf("等待应答阻塞遇 turnDone 关闭应返回 cancel，got %q", act)
			}
		case <-time.After(time.Second):
			t.Fatal("turnDone 关闭后等待应答的 PromptWorktreeExit 仍未解除")
		}
		if len(req.Reply) != 0 {
			t.Fatalf("不应通过 req.Reply 代替 turnDone 返回取消，len(req.Reply)=%d", len(req.Reply))
		}
		c.wtRunMu.Lock()
		c.wtOnBeforeEnqueue = nil
		c.wtOnBeforeWaitReply = nil
		c.wtRunMu.Unlock()
		c.turn = nil

		// 6) 新回合已开始时，若旧回合请求晚到 openToolWorktreePrompt，必须被 TurnID 校验拒绝
		_ = c.beginWorktreeTurn(context.Background())
		c.turn = make(chan agent.Event)
		staleReply := make(chan WorktreeExitAction, 1)
		c.openToolWorktreePrompt(WorktreePromptRequest{
			Ctx:    context.Background(),
			TurnID: turn1ID,
			Name:   "stale-turn1",
			Branch: "eicode/stale-turn1",
			Path:   "/repo/.eicode/worktrees/stale-turn1",
			Status: WorktreeStatus{Dirty: true},
			Reply:  staleReply,
		})
		if c.pendingWT != nil {
			t.Fatal("旧回合晚到请求绝不能在新回合弹出确认卡")
		}
		if act := <-staleReply; act != WorktreeActionCancel {
			t.Fatalf("旧回合晚到请求应回复 cancel，got %q", act)
		}
		c.finishStream()
	})

	t.Run("stale request after TurnDone or ctx cancel is rejected and never steals input", func(t *testing.T) {
		c, _ := newTrustTestApp(t, true, false)
		c.beginWorktreePrompts()
		defer c.endWorktreePrompts()

		// 1) 回合已结束（c.turn == nil）时晚到的请求必须被拒绝，不能弹卡
		reply := make(chan WorktreeExitAction, 1)
		c.openToolWorktreePrompt(WorktreePromptRequest{
			Ctx:    context.Background(),
			TurnID: 1,
			Name:   "stale-turn",
			Branch: "eicode/stale-turn",
			Path:   "/repo/.eicode/worktrees/stale-turn",
			Status: WorktreeStatus{Dirty: true},
			Reply:  reply,
		})
		if c.pendingWT != nil {
			t.Fatal("回合已结束时不应弹出工具确认卡")
		}
		if act := <-reply; act != WorktreeActionCancel {
			t.Fatalf("过期回合请求应回复 cancel，got %q", act)
		}

		// 2) 回合活跃但请求 ctx 已取消：拒绝弹卡
		_ = c.beginWorktreeTurn(context.Background())
		c.turn = make(chan agent.Event)
		_, activeTurnID, _ := c.worktreeTurnSnapshot()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		reply2 := make(chan WorktreeExitAction, 1)
		c.openToolWorktreePrompt(WorktreePromptRequest{
			Ctx:    ctx,
			TurnID: activeTurnID,
			Name:   "canceled-req",
			Branch: "eicode/canceled-req",
			Path:   "/repo/.eicode/worktrees/canceled-req",
			Status: WorktreeStatus{Dirty: true},
			Reply:  reply2,
		})
		if c.pendingWT != nil {
			t.Fatal("已取消的请求不应弹出确认卡")
		}
		if act := <-reply2; act != WorktreeActionCancel {
			t.Fatalf("已取消请求应回复 cancel，got %q", act)
		}

		// 3) 打开确认卡后 ctx 被取消：pendingWorktreeCancelCh 可读且按键不会再被旧卡吞掉
		ctx3, cancel3 := context.WithCancel(context.Background())
		reply3 := make(chan WorktreeExitAction, 1)
		c.openToolWorktreePrompt(WorktreePromptRequest{
			Ctx:    ctx3,
			TurnID: activeTurnID,
			Name:   "live-then-cancel",
			Branch: "eicode/live-then-cancel",
			Path:   "/repo/.eicode/worktrees/live-then-cancel",
			Status: WorktreeStatus{Dirty: true},
			Reply:  reply3,
		})
		if c.pendingWT == nil {
			t.Fatal("应已打开确认卡")
		}
		cancel3()
		select {
		case <-c.pendingWorktreeCancelCh():
		case <-time.After(time.Second):
			t.Fatal("ctx 取消后 pendingWorktreeCancelCh 应立即可读")
		}
		if c.handleWorktreeKey('x', false) {
			t.Fatal("ctx 取消后旧确认卡不应再吞按键")
		}
		if c.pendingWT != nil {
			t.Fatal("ctx 取消后旧确认卡应已清理")
		}

		// 4) finishStream 应同时清空通道里尚未消费的排队请求
		queuedReply := make(chan WorktreeExitAction, 1)
		c.wtPrompts <- WorktreePromptRequest{Ctx: context.Background(), TurnID: activeTurnID, Name: "queued", Reply: queuedReply}
		c.finishStream()
		if act := <-queuedReply; act != WorktreeActionCancel {
			t.Fatalf("finishStream 应清空排队请求并回复 cancel，got %q", act)
		}
	})
}

func TestWorktreeTurnDoneHeartbeatAndSessionSwitch(t *testing.T) {
	c, _ := newTrustTestApp(t, true, false)
	wt := &fakeWorktreeController{
		mainRepo:     "/repo",
		switchNotice: "已恢复会话关联的 Worktree",
	}
	c.SetWorktree(wt)

	c.onEvent(agent.Event{Kind: agent.EventTurnDone, End: agent.EndDone})
	if wt.turnDone != 1 {
		t.Fatalf("EventTurnDone 应触发 OnTurnDone, got %d", wt.turnDone)
	}

	nextSess, err := store.Open(t.TempDir(), "fixture", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nextSess.Close() })

	c.switchSession(nextSess, "已切换会话")
	if len(wt.switchCalls) != 1 || wt.switchCalls[0] != nextSess {
		t.Fatalf("switchSession 应调用 OnSessionSwitch: %v", wt.switchCalls)
	}
}

type noopTUIProvider struct{}

func (noopTUIProvider) Name() string { return "noop" }
func (noopTUIProvider) Stream(context.Context, llm.Request) (<-chan llm.Event, error) {
	ch := make(chan llm.Event, 2)
	ch <- llm.Event{Kind: llm.EventTextDelta, Text: "ok"}
	ch <- llm.Event{Kind: llm.EventDone}
	close(ch)
	return ch, nil
}

func TestDraftFirstTurnEnvUsesActiveWorktreeAndSwitchKeepsNotice(t *testing.T) {
	c, _ := newTrustTestApp(t, true, false)
	c.agent = agent.New(noopTUIProvider{}, tool.NewRegistry(c.session.Cwd), c.engine)
	c.firstPrompt = true
	wtDir := t.TempDir()
	wt := &fakeWorktreeController{
		mainRepo: c.session.Cwd,
		active: &WorktreeActive{
			Name:     "env-wt",
			Branch:   "eicode/env-wt",
			Path:     wtDir,
			MainRepo: c.session.Cwd,
		},
	}
	c.SetWorktree(wt)

	// 1. 草稿首轮：startTurn 必须从活跃 Worktree 路径采集 <env> 而非 session.Cwd
	c.startTurn(context.Background(), llm.Message{
		Role:   llm.RoleUser,
		Blocks: []llm.Block{{Kind: llm.BlockText, Text: "hi"}},
	}, agent.RunOpts{})
	if c.preparing == nil {
		t.Fatal("startTurn 应启动 preparing goroutine")
	}
	prep := <-c.preparing
	c.preparing = nil
	if prep.archiveErr != nil {
		t.Fatalf("prepare turn: %v", prep.archiveErr)
	}
	if len(c.session.History) == 0 || c.session.History[0].Origin != llm.OriginEnv {
		t.Fatalf("首轮草稿应已写入 env 记录: %+v", c.session.History)
	}
	envText := c.session.History[0].Blocks[0].Text
	if !strings.Contains(envText, wtDir) {
		t.Fatalf("首轮 <env> 应包含活跃 Worktree 路径 %q，实际:\n%s", wtDir, envText)
	}

	// 2. switchSession 顺序：先 resetSessionState（清空旧提醒）再 OnSessionSwitch（追加新会话提醒）
	nextSess, err := store.Open(t.TempDir(), "fixture", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nextSess.Close() })
	c.agent.EnqueueNotice("stale notice from old session")
	wt2 := &noticeSwitchingController{
		fakeWorktreeController: fakeWorktreeController{mainRepo: "/repo"},
		ag:                     c.agent,
		enqueue:                "restored worktree notice for next session",
	}
	c.SetWorktree(wt2)
	c.switchSession(nextSess, "")

	// 通过触发一次轻量回合验证旧提醒已清空、新提醒保留
	hist := []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "check"}}}}
	var doneEv agent.Event
	for ev := range c.agent.Run(context.Background(), hist, agent.RunOpts{}) {
		if ev.Kind == agent.EventTurnDone {
			doneEv = ev
		}
	}
	var reminders []string
	for _, m := range doneEv.Turn {
		if m.Origin == llm.OriginReminder {
			for _, b := range m.Blocks {
				reminders = append(reminders, b.Text)
			}
		}
	}
	joined := strings.Join(reminders, "\n")
	if strings.Contains(joined, "stale notice from old session") {
		t.Fatalf("旧会话提醒不应泄漏到新会话: %s", joined)
	}
	if !strings.Contains(joined, "restored worktree notice for next session") {
		t.Fatalf("OnSessionSwitch 追加的 Worktree 提醒应被保留: %s", joined)
	}
}

type noticeSwitchingController struct {
	fakeWorktreeController
	ag      *agent.Agent
	enqueue string
}

func (n *noticeSwitchingController) OnSessionSwitch(s *store.Session) string {
	if n.ag != nil && n.enqueue != "" {
		n.ag.EnqueueNotice(n.enqueue)
	}
	return n.fakeWorktreeController.OnSessionSwitch(s)
}

func TestWorktreeNewSessionCallsOnNewSession(t *testing.T) {
	c, _ := newTrustTestApp(t, true, false)
	wt := &fakeWorktreeController{mainRepo: "/repo"}
	c.SetWorktree(wt)
	c.pendingWT = &worktreeConfirm{kind: "exit", name: "wt-x"}

	c.newSession()

	if wt.newSessionCalls != 1 {
		t.Fatalf("newSession 应通过 wt.OnNewSession 串行重置会话，实际调用次数=%d", wt.newSessionCalls)
	}
	if c.pendingWT != nil {
		t.Fatal("newSession 应关闭残留的 Worktree 退出确认卡")
	}
}
