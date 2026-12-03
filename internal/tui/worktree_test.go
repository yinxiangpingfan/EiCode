package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"eicode/internal/agent"
	"eicode/internal/store"
)

type fakeWorktreeController struct {
	active        *WorktreeActive
	mainRepo      string
	items         []WorktreeItem
	activeStatus  WorktreeStatus
	inspectByName map[string]struct {
		branch string
		path   string
		st     WorktreeStatus
	}
	enterCalls   []string
	exitCalls    []WorktreeExitAction
	removeCalls  []string
	pruneCalls   int
	turnDone     int
	switchCalls  []*store.Session
	switchNotice string
	enterErr     error
	exitErr      error
}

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

func (f *fakeWorktreeController) Inspect(name string) (string, string, WorktreeStatus, error) {
	info, ok := f.inspectByName[name]
	if !ok {
		return "", "", WorktreeStatus{}, errors.New("未找到 Worktree " + name)
	}
	return info.branch, info.path, info.st, nil
}

func (f *fakeWorktreeController) Exit(action WorktreeExitAction) (string, string, error) {
	f.exitCalls = append(f.exitCalls, action)
	if f.exitErr != nil {
		return "", "", f.exitErr
	}
	f.active = nil
	return "已退出 Worktree (" + string(action) + ")", "已返回主仓库", nil
}

func (f *fakeWorktreeController) Remove(name string, action WorktreeExitAction) (string, string, error) {
	f.removeCalls = append(f.removeCalls, name+":"+string(action))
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

func TestWorktreeTitleBadgeAndStatusReport(t *testing.T) {
	c, _ := newTrustTestApp(t, true, false)
	wt := &fakeWorktreeController{mainRepo: "/repo"}
	c.SetWorktree(wt)

	if strings.Contains(c.title(), "[wt:") {
		t.Fatalf("未进入 Worktree 时标题不应含徽标: %q", c.title())
	}
	if !strings.Contains(c.statusReport(), "Worktree: 未激活") {
		t.Fatalf("未激活时 /status 应显示未激活:\n%s", c.statusReport())
	}

	c.worktreeEnterCommand("feat-a")
	if !strings.Contains(c.title(), "[wt:feat-a · eicode/feat-a]") {
		t.Fatalf("激活后标题应包含 Worktree 徽标: %q", c.title())
	}
	rep := c.statusReport()
	for _, want := range []string{"Worktree: feat-a (分支 eicode/feat-a) · /repo/.eicode/worktrees/feat-a"} {
		if !strings.Contains(rep, want) {
			t.Fatalf("/status 缺少 %q:\n%s", want, rep)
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

func TestWorktreeExitCleanAutoRemovesWithoutPrompt(t *testing.T) {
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
	if len(wt.exitCalls) != 1 || wt.exitCalls[0] != WorktreeActionRemove {
		t.Fatalf("exitCalls = %v, want [remove]", wt.exitCalls)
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

	t.Run("branch_kept requires double-press when dirty, single-press when clean ahead", func(t *testing.T) {
		// 1) 脏态按 b 需二次确认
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
		if !c.handleWorktreeKey('b', false) || c.pendingWT != nil || len(wt.exitCalls) != 1 || wt.exitCalls[0] != WorktreeActionBranchKept {
			t.Fatalf("脏态第二次按 b 应执行 branch_kept: pending=%v exitCalls=%v", c.pendingWT, wt.exitCalls)
		}

		// 2) 仅领先提交但工作区干净时按 b 单次确认即可
		wt.activeStatus = WorktreeStatus{Dirty: false, Ahead: 2}
		wt.exitCalls = nil
		c.worktreeEnterCommand("ahead-b")
		c.worktreeExitCommand()
		if !c.handleWorktreeKey('b', false) || c.pendingWT != nil || len(wt.exitCalls) != 1 || wt.exitCalls[0] != WorktreeActionBranchKept {
			t.Fatalf("干净领先提交按一次 b 应执行 branch_kept: pending=%v exitCalls=%v", c.pendingWT, wt.exitCalls)
		}
	})

	t.Run("force delete d always requires double-press and Esc cancels", func(t *testing.T) {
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
		if !c.handleWorktreeKey(27, true) || c.pendingWT != nil || len(wt.exitCalls) != 0 {
			t.Fatalf("按 Esc 应取消确认卡: pending=%v exitCalls=%v", c.pendingWT, wt.exitCalls)
		}

		c.worktreeExitCommand()
		c.handleWorktreeKey('d', false)
		if !c.handleWorktreeKey('d', false) || c.pendingWT != nil || len(wt.exitCalls) != 1 || wt.exitCalls[0] != WorktreeActionRemove {
			t.Fatalf("两次按 d 应执行强制删除: pending=%v exitCalls=%v", c.pendingWT, wt.exitCalls)
		}
	})
}

func TestWorktreeRemoveRejectsActiveAndConfirmsDirty(t *testing.T) {
	c, _ := newTrustTestApp(t, true, false)
	wt := &fakeWorktreeController{
		mainRepo: "/repo",
		inspectByName: map[string]struct {
			branch string
			path   string
			st     WorktreeStatus
		}{
			"other-dirty": {
				branch: "eicode/other-dirty",
				path:   "/repo/.eicode/worktrees/other-dirty",
				st:     WorktreeStatus{Dirty: true, ModifiedFiles: 1},
			},
			"other-clean": {
				branch: "eicode/other-clean",
				path:   "/repo/.eicode/worktrees/other-clean",
				st:     WorktreeStatus{},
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

	// 干净的直接删
	c.worktreeRemoveCommand("other-clean")
	if len(wt.removeCalls) != 1 || wt.removeCalls[0] != "other-clean:remove" {
		t.Fatalf("removeCalls = %v", wt.removeCalls)
	}

	// 脏的弹确认卡，两次 d 删除
	c.worktreeRemoveCommand("other-dirty")
	if c.pendingWT == nil || c.pendingWT.kind != "remove" {
		t.Fatalf("应弹出 remove 确认卡: %+v", c.pendingWT)
	}
	c.handleWorktreeKey('d', false)
	c.handleWorktreeKey('d', false)
	if len(wt.removeCalls) != 2 || wt.removeCalls[1] != "other-dirty:remove" {
		t.Fatalf("removeCalls = %v", wt.removeCalls)
	}
}

func TestToolWorktreePromptRoundTrip(t *testing.T) {
	c, _ := newTrustTestApp(t, true, false)
	wt := &fakeWorktreeController{mainRepo: "/repo"}
	c.SetWorktree(wt)

	done := make(chan WorktreeExitAction, 1)
	go func() {
		act := c.PromptWorktreeExit(context.Background(), "feat-tool", "eicode/feat-tool", "/repo/.eicode/worktrees/feat-tool", WorktreeStatus{Dirty: true, ModifiedFiles: 1})
		done <- act
	}()

	select {
	case req := <-c.wtPrompts:
		c.openToolWorktreePrompt(req)
	case <-time.After(time.Second):
		t.Fatal("未收到 wtPrompts 请求")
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
