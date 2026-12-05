// Package tui renders the EiCode terminal client.
package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	tui "github.com/grindlemire/go-tui"

	"eicode/internal/agent"
	"eicode/internal/command"
	"eicode/internal/envsnap"
	"eicode/internal/llm"
	"eicode/internal/logx"
	"eicode/internal/perm"
	"eicode/internal/skill"
	"eicode/internal/store"
)

//go:generate go run github.com/grindlemire/go-tui/cmd/tui generate ./...

type msgView struct {
	Role      llm.Role
	Text      string
	Thinking  string
	ThinkMS   int64
	Collapsed bool
	Err       string
	Streaming bool
	Tool      *toolView
	Approval  *approvalView
	Hook      *hookView // hook 运行记录:仅显示,不进会话
	Notice    string    // 界面通知(/mcp 输出、登录链接):仅显示,不进会话
	Compact   string    // 压缩分割线:非空时渲染为一条居中的分隔(触发方式 + 释放量)
}

// approvalView 权限询问卡片:工具 + 主体摘要 + 判定证据 + 选项;
// 应答后 Resolved 并显示选择结果。
type approvalView struct {
	ID, Tool, Summary, RuleID, Reason string
	OnceOnly                          bool
	Resolved                          bool
	Choice                            string // once/always/reject/cancel/save_failed
}

type composer struct {
	*tui.TextArea
	busy func() bool
}

// The real terminal cursor does not need the textarea's virtual blink timer.
func (*composer) Watchers() []tui.Watcher { return nil }

func (c *composer) Render(app *tui.App) *tui.Element {
	el := c.TextArea.Render(app)
	// Keep tabs and control characters in the draft. Render them as ordinary
	// glyphs so go-tui never writes pasted terminal controls back to the TTY.
	for _, row := range el.Children() {
		if text := row.Text(); text != "" {
			if visible := displayText(strings.ReplaceAll(text, "\t", " ")); visible != text {
				row.SetText(visible)
			}
		}
	}
	if c.busy() {
		el.SetCursorSource(nil)
	}
	return el
}

// ChatApp owns the view and consumes one agent event stream at a time.
type ChatApp struct {
	app             *tui.App
	agent           *agent.Agent
	session         *store.Session
	provider, model string
	editor          *composer
	status          *tui.State[string]
	chat            transcript
	pending         map[string]int

	turn        <-chan agent.Event
	cancel      context.CancelFunc
	preparing   <-chan preparedTurn
	firstPrompt bool // this turn already has its prompt in the session history
	canceling   bool
	user        string
	leading     strings.Builder
	thinking    time.Time
	totals      llm.Usage
	engine      *perm.Engine // 权限引擎(可为 nil:测试装配)
	mode        perm.Mode    // 当前权限档位;不持久化,重启从 default 开始
	planTurns   int          // 进入 plan 档后的用户轮计数(注入节奏:1/5/精简)
	maxCalls    int          // 每次用户请求的模型调用上限

	approval  map[string]int // 审批 ID → transcript 条目下标
	approvalQ []string       // 待应答审批队列(队首即当前卡片)

	mcp             MCPController   // 可为 nil:未装配
	mcpNotified     map[string]bool // 已在状态行提示过的失败/需登录 server
	mcpHint         string          // 生成期间收到的提示,本轮结束后补显示
	loggingIn       string          // 正在登录的 server名(空 = 无)
	firstTurn       bool            // 本次启动后的第一个用户请求尚未发出
	notices         chan string     // 其他 goroutine 投递的界面通知
	loginDone       chan loginResult
	compacting      bool // c.turn 当前承载的是手动压缩流(非模型轮)
	compactOffset   int
	turnCompactions []store.Compact // live checkpoints, saved after the raw turn
	tasks           taskDelivery

	skills        *skill.Catalog
	reloadSkills  func() error
	skillCommands []skill.Info
	skillAliases  map[string]string

	ctx                 ContextController // 可为 nil:未装配(AGENTS.md 指令与记忆索引的来源)
	cmds                *command.Registry
	completing          *completion                                                 // 打开中的 Tab 候选(nil = 无)
	pendingTrust        bool                                                        // 启动时发现项目级 AGENTS.md 但未信任:等待本次运行的 信任/跳过
	trustSkipped        bool                                                        // 本次运行已跳过(不再重弹)
	pendingMemory       bool                                                        // /memory 报告后等待单键操作(on/off/clear/取消)
	confirmClear        string                                                      // 清空的二次确认作用域(空 = 未在确认)
	turnObserver        func(sessionID string, turnSeq int, user, assistant string) // 自动记忆观察者
	turnSeq             int                                                         // 轮次序号在进程内递增，切换会话不会重用
	trustHook           func(trusted bool)                                          // /trust 后的通知
	hooks               HookController                                              // 可为 nil:未装配
	sessionHook         func(sessionID, source string)                              // 会话开始(new/resume)通知 cmd 触发 hook
	sessions            SessionController                                           // 可为 nil:未装配
	summaryHook         func(archive string, turns int, firstUser, recent string)   // 后台摘要触发器(可为 nil)
	timeGapNoted        bool                                                        // 本次打开已提示过时间跨度
	summaryTurns        int                                                         // 本会话已完成轮次数(摘要节奏用)
	firstUser           string                                                      // 首条用户文本(摘要用)
	wt                  WorktreeController                                          // 可为 nil:非 Git 或未装配
	pendingWT           *worktreeConfirm                                            // Worktree 退出/删除单键保护确认卡
	wtPrompts           chan WorktreePromptRequest                                  // 后台工具(exit_worktree)向 TUI 主循环请求的退出确认通道
	wtRunMu             sync.Mutex
	wtRunDone           chan struct{}
	wtTurnID            uint64        // 当前模型回合递增代次，用于拒绝跨轮晚到确认请求
	wtTurnDone          chan struct{} // 当前模型回合结束时关闭，立即唤醒仍阻塞中的 PromptWorktreeExit
	wtOnBeforeEnqueue   func()        // 仅测试使用：PromptWorktreeExit 进入入队 select 前的同步点
	wtOnBeforeWaitReply func()        // 仅测试使用：PromptWorktreeExit 进入等待应答 select 前的同步点
	exitHook            func()        // Run 退出时在关闭终端后、关闭 session 前执行
}

type preparedTurn struct {
	ctx        context.Context
	user       llm.Message
	history    []llm.Message
	opts       agent.RunOpts
	archiveErr error
	draft      bool // 草稿的首次发送(会话开始)
}

func (c *ChatApp) busy() bool { return c.preparing != nil || c.turn != nil }

// loginResult 一次 /mcp login 的结局(经 loginDone 交回界面线程)。
type loginResult struct {
	name string
	err  error
}

// ContextController 会话级上下文来源(AGENTS.md 指令、记忆索引)的 TUI 侧视图;
// 由 cmd 用 contextSource 适配,TUI 不依赖 instructions/memory 包。
type ContextController interface {
	NewSession()
	// HasProjectInstructions 工作树根存在 AGENTS.md(不论是否信任)。
	HasProjectInstructions() bool
	// MemoryEnabled 自动记忆是否开启。
	MemoryEnabled() bool
	// MemoryReport /memory 的报告文本:按作用域列出条目、路径与开关状态。
	MemoryReport() string
	// MemorySetEnabled 开关自动记忆(关闭立即停止提取与注入)。
	MemorySetEnabled(on bool) error
	// MemoryClearTarget 校验作用域并返回确认时显示的目录。
	MemoryClearTarget(scope string) (string, error)
	// MemoryClear 清空已确认的作用域。
	MemoryClear(scope string) (string, error)
}

// SetContext 注入会话级上下文来源并加载启动时的快照。
func (c *ChatApp) SetContext(src ContextController) {
	c.ctx = src
	if src != nil {
		src.NewSession()
	}
}

func New(a *agent.Agent, session *store.Session, engine *perm.Engine, maxModelCalls int) *ChatApp {
	if maxModelCalls <= 0 {
		maxModelCalls = agent.DefaultMaxModelCalls
	}
	mode := perm.ModeDefault
	if engine != nil {
		mode = engine.Mode()
	}
	c := &ChatApp{
		agent: a, session: session, status: tui.NewState("就绪"),
		chat: transcript{follow: true}, pending: make(map[string]int),
		engine: engine, mode: mode, maxCalls: maxModelCalls,
		approval: make(map[string]int), mcpNotified: map[string]bool{}, firstTurn: true,
		notices: make(chan string, 16), loginDone: make(chan loginResult, 1),
		wtPrompts: make(chan WorktreePromptRequest, 1),
	}
	if session != nil {
		c.SetRuntimeModel(session.Provider, session.Model)
		if a != nil && a.Compactor() != nil {
			a.Compactor().RestoreL1Decisions(session.L1Decisions())
		}
	}
	c.cmds = c.builtinCommands()
	c.editor = &composer{
		TextArea: tui.NewTextArea(
			tui.WithTextAreaMaxHeight(8),
			tui.WithTextAreaBorder(tui.BorderRounded),
			tui.WithTextAreaFocusColor(tui.Cyan),
			tui.WithTextAreaAutoFocus(true),
			tui.WithTextAreaOnSubmit(c.handleSubmit),
			tui.WithTextAreaOnChange(func(string) { c.closeCompletion() }),
			tui.WithTextAreaElementOptions(tui.WithWidthPercent(100), tui.WithKey("composer")),
		),
		busy: c.busy,
	}
	return c
}

func (c *ChatApp) BindApp(app *tui.App) {
	c.app = app
	c.status.BindApp(app)
}

// SetRuntimeModel sets the configured model independently of the archive metadata.
func (c *ChatApp) SetRuntimeModel(provider, model string) {
	c.provider, c.model = provider, model
}

type chatFrame struct {
	*ChatApp
	panel, completions *tui.Element
	statusText         string
}

func (c *ChatApp) Render(app *tui.App) *tui.Element {
	panel := newChatPanel()
	w, h := app.Size()
	frame := (&chatFrame{
		ChatApp: c, panel: panel, completions: c.completionPanel(w-2, h), statusText: c.statusLine(w - 2),
	}).Render(app)
	frame.Calculate(w, h)
	viewport := panel.ContentRect()
	c.chat.drawVisible(panel, viewport.Width, viewport.Height)
	return frame
}

func (c *ChatApp) title() string {
	base := fmt.Sprintf("%s · %s · 会话 %s", c.provider, c.model, c.session.ID[:min(6, len(c.session.ID))])
	if c.wt != nil {
		if act := c.wt.Active(); act != nil {
			return fmt.Sprintf("%s · [wt:%s · %s]", base, act.Name, act.Branch)
		}
	}
	return base
}

// LoadHistory restores display entries without starting a model request.
func (c *ChatApp) LoadHistory() {
	c.chat = transcript{follow: true}
	pending := make(map[string]*toolView)
	// 压缩分割线按会话历史位置插入:KeptFrom 之前的消息后画一条。
	splits := map[int][]string{}
	for _, cp := range c.session.Compactions() {
		splits[cp.KeptFrom] = append(splits[cp.KeptFrom], compactDivider(cp.Trigger, cp.Before, cp.After))
	}
	for i, m := range c.session.History {
		for _, d := range splits[i] {
			c.chat.append(msgView{Compact: d})
		}
		if m.Origin == taskNoticeOrigin {
			c.chat.append(msgView{Notice: taskTurnLabel})
		}
		if m.Origin != "" {
			continue // 环境快照与运行时补充消息:不渲染为对话气泡
		}
		view := msgView{Role: m.Role}
		appendText := func() {
			if view.Text != "" || view.Thinking != "" {
				view.Collapsed = view.Thinking != "" && view.Text != ""
				c.chat.append(view)
			}
			view = msgView{Role: m.Role}
		}
		for _, b := range m.Blocks {
			switch b.Kind {
			case llm.BlockText:
				view.Text += b.Text
			case llm.BlockThinking:
				view.Thinking += b.Text
			case llm.BlockToolUse:
				if u := b.ToolUse; u != nil {
					appendText()
					args := string(u.Input)
					t := newToolView(u.Name, args, args)
					t.Script = codemodeScript(u.Name, args)
					pending[u.ID] = t
					c.chat.append(msgView{Tool: t})
				}
			case llm.BlockToolResult:
				if r := b.ToolResult; r != nil {
					t := pending[r.ToolID]
					if t == nil {
						t = &toolView{Name: r.Name}
						c.chat.append(msgView{Tool: t})
					}
					t.Result, t.Diff, t.Calls, t.Spill = r.Content, r.Diff, r.Calls, r.Spill
					t.PermRuleID, t.PermReason = r.PermRuleID, r.PermReason
					if len(t.Calls) > 0 {
						t.Summary = fmt.Sprintf("调用 %d 个工具", len(t.Calls))
					}
					t.IsError, t.Done = r.IsError, true
					delete(pending, r.ToolID)
				}
			}
		}
		appendText()
	}
	for _, d := range splits[len(c.session.History)] {
		c.chat.append(msgView{Compact: d})
	}
	for _, t := range pending {
		t.Interrupted = true
	}
	if c.session.HasUnfinishedFirstPrompt() {
		c.notice("上次首轮未完成，已恢复用户消息。")
	}
	if ok, why := c.session.Recovered(); ok {
		c.notice("会话容错恢复:" + why)
	}
	c.maybeTimeGapNotice()
	if n := len(c.chat.entries); n > 0 {
		c.setStatus(fmt.Sprintf("已恢复会话,共 %d 条", n))
	}
}

func (c *ChatApp) redraw() {
	if c.app != nil {
		c.app.MarkDirty()
	}
}

func (c *ChatApp) KeyMap() tui.KeyMap {
	return tui.KeyMap{
		tui.OnStop(tui.KeyCtrlC, func(ev tui.KeyEvent) {
			if !c.busy() {
				ev.App().Stop()
				return
			}
			c.interruptTurn()
		}),
		tui.OnStop(tui.KeyPageUp, func(tui.KeyEvent) { c.scrollBy(-c.chat.page()) }),
		tui.OnStop(tui.KeyPageDown, func(tui.KeyEvent) { c.scrollBy(c.chat.page()) }),
		tui.OnStop(tui.KeyCtrlT, func(tui.KeyEvent) {
			for i := len(c.chat.entries) - 1; i >= 0; i-- {
				if c.chat.entries[i].Thinking != "" {
					c.toggle(i, toggleThinking)
					return
				}
			}
		}),
	}
}

func (c *ChatApp) interruptTurn() {
	if !c.canceling && c.cancel != nil {
		c.canceling = true
		c.cancel()
		c.setStatus("取消中…")
		return
	}
	if c.preparing != nil {
		return // The accepted prompt still has to finish saving.
	}
	stream := c.turn
	c.finishStream()
	c.setStatus("已强制中断")
	if stream != nil {
		go func() {
			for range stream {
			}
		}()
	}
}

func (c *ChatApp) HandleMouse(ev tui.MouseEvent) bool {
	if c.chat.panel == nil || !c.chat.panel.Rect().Contains(ev.X, ev.Y) {
		return false
	}
	switch ev.Button {
	case tui.MouseWheelUp:
		c.scrollBy(-3)
		return true
	case tui.MouseWheelDown:
		c.scrollBy(3)
		return true
	case tui.MouseLeft:
		if ev.Action == tui.MousePress && c.chat.panel.ContentRect().Contains(ev.X, ev.Y) {
			if i, action := c.chat.hit(ev.Y); action != noAction {
				c.toggle(i, action)
				return true
			}
		}
	}
	return false
}

func (c *ChatApp) scrollBy(delta int) {
	if c.chat.scrollBy(delta) {
		c.redraw()
	}
}

func (c *ChatApp) toggle(i int, action rowAction) {
	v := &c.chat.entries[i]
	expanded := false
	switch action {
	case toggleTool:
		v.Tool.Expanded = !v.Tool.Expanded
		expanded = v.Tool.Expanded
	case toggleThinking:
		v.Collapsed = !v.Collapsed
		expanded = !v.Collapsed
	case toggleHook:
		if v.Hook != nil {
			v.Hook.Expanded = !v.Hook.Expanded
			expanded = v.Hook.Expanded
		}
	}
	if expanded {
		c.chat.reveal(i, action)
	}
	c.chat.tailEnd = 0
	c.chat.invalidate(i)
	c.redraw()
}

// handleSubmit 回车入口:空白忽略;否则交给命令注册表分流——普通对话、转义与命令回退
// 经 sendUser 作为一次普通用户消息发送,已注册命令在本地执行。
func (c *ChatApp) handleSubmit(text string) {
	if c.busy() {
		return
	}
	if strings.TrimSpace(text) == "" {
		return
	}
	c.editor.Clear()
	c.closeCompletion()
	c.command(text)
}

// sendUser 把一段文本作为本轮用户消息发送(手输、// 转义、未知命令与提示词展开共用)。
func (c *ChatApp) sendUser(text string) { c.sendUserWithSkill(text, "") }

func (c *ChatApp) sendUserWithSkill(text, name string) {
	if c.busy() || strings.TrimSpace(text) == "" {
		return
	}
	if c.agent == nil {
		c.setStatus("模型未装配,无法发送")
		return
	}
	c.chat.follow = true
	user := llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: text}}}
	c.chat.append(msgView{Role: llm.RoleUser, Text: text})
	ctx, cancel := context.WithCancel(context.Background())
	c.user, c.cancel, c.canceling = text, cancel, false
	c.firstPrompt = c.session.IsDraft()
	if c.firstUser == "" {
		c.firstUser = text
	}
	c.startTurn(ctx, user, agent.RunOpts{
		Mode: c.mode, MaxModelCalls: c.maxCalls, CacheKey: c.session.ID, GitWatch: true, Skill: name,
	})
}

func (c *ChatApp) startTurn(ctx context.Context, user llm.Message, opts agent.RunOpts) {
	session, draft := c.session, c.firstPrompt
	var ready func(context.Context) error
	if c.mcp != nil && c.firstTurn && !opts.Automatic {
		ready = c.mcp.Ready()
	}
	prep := preparedTurn{ctx: ctx, user: user, opts: opts, draft: draft}
	if !draft {
		prep.history, prep.opts.RawOffset, prep.opts.SyntheticPrefix = session.ModelHistory()
		prep.history = append(prep.history, user)
		if ready == nil {
			c.onTurnPrepared(prep)
			return
		}
	}
	if draft {
		c.setStatus("准备首轮会话…")
	} else {
		c.setStatus("等待 MCP 连接…")
	}
	envCwd := session.Cwd
	if c.wt != nil {
		if act := c.wt.Active(); act != nil && act.Path != "" {
			envCwd = act.Path
		}
	}
	out := make(chan preparedTurn, 1)
	c.preparing = out
	go func() {
		if draft {
			if history, _, _ := session.ModelHistory(); len(history) == 0 {
				snap := envsnap.GatherContext(ctx, envCwd)
				if err := session.AppendEnv(snap.Message()); err != nil {
					logx.Dev().Info("环境快照写入失败", "err", err.Error())
				}
			}
			prep.archiveErr = session.StartFirstPrompt(user.Text())
			prep.history, prep.opts.RawOffset, prep.opts.SyntheticPrefix = session.ModelHistory()
		}
		if ready != nil && ctx.Err() == nil {
			_ = ready(ctx)
		}
		out <- prep
	}()
}

func (c *ChatApp) onTurnPrepared(prep preparedTurn) {
	c.preparing = nil
	if prep.archiveErr != nil {
		logx.Dev().Info("会话归档创建失败", "err", prep.archiveErr.Error())
		c.notice("本次对话只保存在内存，退出后无法恢复。")
	}
	if prep.ctx.Err() != nil {
		c.onEvent(agent.Event{Kind: agent.EventTurnDone, End: agent.EndCanceled, Turn: []llm.Message{prep.user}})
		return
	}
	if !prep.opts.Automatic {
		c.firstTurn = false
		if prep.opts.Mode == perm.ModePlan {
			c.planTurns++
		}
	}
	prep.opts.PlanTurns = c.planTurns
	c.reply()
	c.setStatus("请求中…")
	if prep.draft && c.sessionHook != nil { // hook:session_start(new),与首轮准备并行,首个请求前等它
		c.sessionHook(c.session.ID, "new")
	}
	turnCtx := c.beginWorktreeTurn(prep.ctx)
	c.turn = c.agent.Run(turnCtx, prep.history, prep.opts)
}

// command is shared by submitted drafts and the trust shortcuts.
func (c *ChatApp) command(text string) {
	if !c.busy() {
		c.refreshSkillCommands(false)
		command.Dispatch(c.cmds, cmdEnv{c}, text)
	}
}

// startupTrustPrompt 启动时发现项目级 AGENTS.md 但未信任:在转录区提示一次,
// 状态行提示按键;本次跳过后不再重弹(仍可 /trust)。
func (c *ChatApp) startupTrustPrompt() {
	if c.trustSkipped {
		return // 本次运行已跳过:不重弹(下次启动再问)
	}
	if c.ctx == nil || c.engine == nil || c.engine.Trusted() || !c.ctx.HasProjectInstructions() {
		return
	}
	c.pendingTrust = true
	c.notice("检测到项目级 AGENTS.md(未信任,已忽略)。信任后项目指令、权限配置与 MCP 声明都会生效;" +
		"输入 t 信任,s 本次跳过(也可随时 /trust)。")
	c.setStatus("项目级 AGENTS.md 未信任 — t 信任 / s 本次跳过")
}

// skipTrustPrompt 本次跳过信任提示;下次启动再问。
func (c *ChatApp) skipTrustPrompt() {
	c.pendingTrust = false
	c.trustSkipped = true
	c.setStatus("已跳过信任;项目级 AGENTS.md、权限配置与 MCP 声明继续忽略(/trust 可随时信任)")
}

// SessionController 会话列表与切换的 TUI 侧视图;由 cmd 用 store 适配。
type SessionController interface {
	// Sessions 列出当前项目的会话(按最后活跃倒序)。
	Sessions() []store.ListItem
	// Resume 按 ID 切换到指定会话;成功返回新会话与恢复提示。
	Resume(id string) (*store.Session, string, error)
	// Delete 删除指定会话的归档与 meta(需已确认)。
	Delete(id string) error
}

// SetSessions 注入会话列表来源。
func (c *ChatApp) SetSessions(sc SessionController) { c.sessions = sc }

// SetSummaryHook 注入后台摘要触发器(轮次结束后调用;可为 nil)。
func (c *ChatApp) SetSummaryHook(fn func(archive string, turns int, firstUser, recent string)) {
	c.summaryHook = fn
}

// sessionsReport /resume 的报告文本。
func (c *ChatApp) sessionsReport() string {
	if c.sessions == nil {
		return "会话列表未装配"
	}
	items := c.sessions.Sessions()
	if len(items) == 0 {
		return "没有历史会话"
	}
	var sb strings.Builder
	sb.WriteString("历史会话(最近活跃在前;/resume <序号或ID> 恢复,/rename <标题> 改名):\n")
	for i, it := range items {
		mark := "  "
		if c.session != nil && it.ID == c.session.ID {
			mark = "* "
		}
		title := it.Title
		if title == "" {
			title = "(无标题)"
		}
		fmt.Fprintf(&sb, "%s%2d. %s  · %s · %d 条 · %s\n", mark, i+1, it.ID[:min(6, len(it.ID))], title, it.MessageCount, it.LastActiveAt.Format("01-02 15:04"))
		if it.Summary != "" {
			s := it.Summary
			if r := []rune(s); len(r) > 80 {
				s = string(r[:80]) + "…"
			}
			fmt.Fprintf(&sb, "      %s\n", s)
		}
	}
	return sb.String()
}

// resumeCommand /resume [序号|ID]:无参列出;有参切换。
func (c *ChatApp) resumeCommand(arg string) {
	if c.sessions == nil {
		c.setStatus("会话列表未装配")
		return
	}
	if arg == "" {
		c.notice(c.sessionsReport())
		c.setStatus("/resume <序号或ID> 恢复;当前会话标 *")
		return
	}
	items := c.sessions.Sessions()
	var id string
	if n, err := strconv.Atoi(arg); err == nil && n >= 1 && n <= len(items) {
		id = items[n-1].ID
	} else {
		for _, it := range items {
			if it.ID == arg || strings.HasPrefix(it.ID, arg) {
				id = it.ID
				break
			}
		}
	}
	if id == "" {
		c.setStatus("没有匹配的会话: " + arg)
		return
	}
	if c.session != nil && id == c.session.ID {
		c.setStatus("已是当前会话")
		return
	}
	s, msg, err := c.sessions.Resume(id)
	if err != nil {
		c.setStatus("恢复失败: " + err.Error())
		return
	}
	c.switchSession(s, msg)
}

// switchSession 切到另一个会话对象:重载历史、重建压缩状态与估算基线。
func (c *ChatApp) switchSession(s *store.Session, msg string) {
	c.dismissWorktreePrompt()
	c.leaveTaskSession()
	old := c.session
	c.session = s
	c.resetSessionState()
	var wtMsg string
	if c.wt != nil {
		wtMsg = c.wt.OnSessionSwitch(s)
	}
	if old != nil {
		old.Close()
	}
	c.LoadHistory()
	if c.sessionHook != nil { // hook:session_start(resume)
		c.sessionHook(s.ID, "resume")
	}
	if wtMsg != "" {
		c.notice(wtMsg)
	}
	if msg != "" {
		c.notice(msg)
	}
	c.setStatus(fmt.Sprintf("已切换到会话 %s,共 %d 条", s.ID[:min(6, len(s.ID))], len(c.chat.entries)))
}

func (c *ChatApp) resetSessionState() {
	c.tasks = taskDelivery{sessionOpened: time.Now()}
	c.totals = llm.Usage{}
	c.planTurns, c.summaryTurns, c.firstUser = 0, 0, ""
	c.mode = c.defaultMode()
	c.timeGapNoted = false
	if c.ctx != nil {
		c.ctx.NewSession()
	}
	if c.agent != nil {
		c.agent.NewSession()
		if c.agent.Compactor() != nil {
			c.agent.Compactor().RestoreL1Decisions(c.session.L1Decisions())
		}
	}
}

// maybeTimeGapNotice 距上次活跃超过阈值时,提示一次时间跨度(仅在恢复/切换后)。
func (c *ChatApp) maybeTimeGapNotice() {
	const gap = 24 * time.Hour
	if c.session == nil || c.session.Archive() == "" || c.sessions == nil || c.timeGapNoted {
		return
	}
	for _, it := range c.sessions.Sessions() {
		if it.ID == c.session.ID {
			if d := time.Since(it.LastActiveAt); d > gap {
				c.notice(fmt.Sprintf("这个会话上次活动于 %s(%s 前)。", it.LastActiveAt.Format("2006-01-02 15:04"), humanDur(d)))
				c.timeGapNoted = true
			}
			return
		}
	}
}

// renameCommand /rename <标题>。
func (c *ChatApp) renameCommand(title string) {
	title = strings.TrimSpace(title)
	if title == "" {
		c.setStatus("用法: /rename <标题>")
		return
	}
	if err := c.session.Rename(title); err != nil {
		c.setStatus("改名失败: " + err.Error())
		return
	}
	c.setStatus("已改名: " + title)
}

func humanDur(d time.Duration) string {
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d 小时", int(d.Hours()))
	default:
		return fmt.Sprintf("%d 天", int(d.Hours()/24))
	}
}

// SetTurnObserver 注入轮次观察者(自动记忆提取器):每个已完成且正常结束的轮次,
// 交付用户原文与最终助手正文(不含工具、图片、思考)。nil = 不观察。
func (c *ChatApp) SetTurnObserver(obs func(sessionID string, turnSeq int, user, assistant string)) {
	c.turnObserver = obs
}

// SetTrustHook 注入信任变化回调(/trust 后通知记忆提取器项目级可写)。
func (c *ChatApp) SetTrustHook(fn func(trusted bool)) { c.trustHook = fn }

// maybeSummarize 触发后台会话摘要:两轮可用正文后首次,此后每新增十个完成轮次最多一次。
// 列表、打开与恢复不触发;只在轮次结束后调用。
func (c *ChatApp) maybeSummarize(ev agent.Event) {
	if c.summaryHook == nil || ev.End != agent.EndDone && ev.End != agent.EndCapped {
		return
	}
	c.summaryTurns++
	if c.summaryTurns < 2 || (c.summaryTurns-2)%10 != 0 {
		return
	}
	recent := c.user
	if ev.Message != nil {
		recent += "\n" + ev.Message.Text()
	}
	c.summaryHook(c.session.Archive(), c.session.ArchivedTurns(), c.firstUser, recent)
}

// observeMemory 轮次结束后通知观察者;请求/协议错误或取消的轮次不计入。
func (c *ChatApp) observeMemory(ev agent.Event) {
	if c.turnObserver == nil || ev.End != agent.EndDone && ev.End != agent.EndCapped {
		return
	}
	if ev.Message == nil {
		return
	}
	c.turnSeq++
	c.turnObserver(c.session.ID, c.turnSeq, c.user, ev.Message.Text())
}

// dismissMemoryPrompt abandons any outstanding clear confirmation.
func (c *ChatApp) dismissMemoryPrompt() {
	if c.pendingMemory {
		c.pendingMemory = false
		c.confirmClear = ""
		c.setStatus("就绪")
	}
}

// handleMemoryKey /memory 报告后的单键操作;返回是否消费。
func (c *ChatApp) handleMemoryKey(r rune) bool {
	if !c.pendingMemory || c.busy() || strings.TrimSpace(c.editor.Text()) != "" {
		return false
	}
	if r == '/' {
		c.dismissMemoryPrompt()
		return false
	}
	c.pendingMemory = false
	switch r {
	case 'o':
		if c.ctx.MemoryEnabled() {
			c.setStatus("自动记忆已开启")
			return true
		}
		if err := c.ctx.MemorySetEnabled(true); err != nil {
			c.setStatus("开启失败: " + err.Error())
			return true
		}
		c.setStatus("已开启自动记忆(后台会把近期对话正文发送给模型提取笔记)")
	case 'f':
		if !c.ctx.MemoryEnabled() {
			c.setStatus("自动记忆已关闭")
			return true
		}
		if err := c.ctx.MemorySetEnabled(false); err != nil {
			c.setStatus("关闭失败: " + err.Error())
			return true
		}
		c.setStatus("已关闭自动记忆:不再提取也不引用已有笔记(文件保留,可用 /memory 查看或清空)")
	case 'c', 'u', 'a':
		scope := map[rune]string{'c': "project", 'u': "user", 'a': "all"}[r]
		if c.confirmClear != scope {
			target, err := c.ctx.MemoryClearTarget(scope)
			if err != nil {
				c.confirmClear = ""
				c.setStatus(err.Error())
				return true
			}
			c.confirmClear = scope
			c.pendingMemory = true
			c.setStatus("将清空 " + target + " 中的记忆。再按一次同一键确认")
			return true
		}
		c.confirmClear = ""
		desc, err := c.ctx.MemoryClear(scope)
		if err != nil {
			c.setStatus("清空失败: " + err.Error())
			return true
		}
		c.setStatus("已清空: " + desc)
	default:
		c.confirmClear = ""
		c.setStatus("就绪")
	}
	return true
}

// handleTrustKey 输入为空且有待处理信任提示时,把 t/s 作为信任/跳过的快捷键。
func (c *ChatApp) handleTrustKey(r rune) bool {
	if !c.pendingTrust || c.busy() || strings.TrimSpace(c.editor.Text()) != "" {
		return false
	}
	switch r {
	case 't':
		c.command("/trust")
	case 's':
		c.command("/skip")
	default:
		return false
	}
	return true
}

// defaultMode 返回启动档位(用户级 permissions.yaml 的 mode;引擎缺失用 default)。
func (c *ChatApp) defaultMode() perm.Mode {
	if c.engine != nil {
		return c.engine.Mode()
	}
	return perm.ModeDefault
}

func (c *ChatApp) setStatus(s string) { c.status.Set(s) }

func (c *ChatApp) statusLine(width int) string {
	mode := string(c.mode)
	if c.mode == perm.ModePlan {
		mode = "Plan"
	}
	line := mode + " · " + c.status.Get()
	if !c.busy() && len(c.approvalQ) == 0 && !c.pendingTrust && !c.pendingMemory && c.completing == nil && c.loggingIn == "" {
		remaining := width - tui.StringWidth(line)
		for _, hint := range command.StatusHints(c.cmds) {
			suffix := " · " + hint
			remaining -= tui.StringWidth(suffix)
			if remaining < 0 {
				break
			}
			line += suffix
		}
	}
	return clipLine(line, width)
}

func (c *ChatApp) reply() *msgView {
	i := len(c.chat.entries) - 1
	if i < 0 || !c.chat.entries[i].Streaming {
		i = c.chat.append(msgView{Role: llm.RoleAssistant, Streaming: true})
	}
	c.chat.invalidate(i)
	return &c.chat.entries[i]
}

func (c *ChatApp) sealReply() {
	i := len(c.chat.entries) - 1
	if i >= 0 && c.chat.entries[i].Streaming {
		v := &c.chat.entries[i]
		if v.Text == "" && v.Thinking == "" {
			c.chat.removeLast()
		} else {
			v.Streaming = false
		}
	}
	c.leading.Reset()
	c.thinking = time.Time{}
}

func (c *ChatApp) finishStream() {
	c.endWorktreeTurn()
	if c.pendingWT != nil && c.pendingWT.kind == "tool_exit" {
		c.dismissWorktreePrompt()
	}
	c.drainWorktreePrompts()
	c.compacting = false
	c.turnCompactions = nil
	c.turn, c.preparing = nil, nil
	c.firstPrompt = false
	c.tasks.prompt = llm.Message{}
	c.canceling = false
	if c.cancel != nil {
		c.cancel()
		c.cancel = nil
	}
	c.sealReply()
	for id, i := range c.pending {
		c.chat.entries[i].Tool.Interrupted = true
		c.chat.invalidate(i)
		delete(c.pending, id)
	}
	for id, i := range c.approval {
		if a := c.chat.entries[i].Approval; a != nil {
			a.Resolved = true
			c.chat.invalidate(i)
		}
		delete(c.approval, id)
	}
	c.approvalQ = nil
	c.redraw()
}

func (c *ChatApp) onEvent(ev agent.Event) {
	switch ev.Kind {
	case agent.EventUser: // 用户消息已在提交时渲染,不重复
	case agent.EventThinkingDelta:
		if c.thinking.IsZero() {
			c.thinking = time.Now()
		}
		c.reply().Thinking += ev.Text
		c.setStatus("思考中…")
	case agent.EventTextDelta:
		c.appendReplyText(ev.Text)
	case agent.EventToolStart:
		c.sealReply()
		t := newToolView(ev.ToolName, ev.ArgsSummary, ev.ToolArgs)
		t.Script = codemodeScript(ev.ToolName, ev.ToolArgs) // 执行中即可展开看脚本
		c.pending[ev.ToolID] = c.chat.append(msgView{Tool: t})
		if len(c.approvalQ) == 0 {
			c.setStatus(fmt.Sprintf("执行 %s…", ev.ToolName))
		}
	case agent.EventToolEnd:
		if i, ok := c.pending[ev.ToolID]; ok {
			t := c.chat.entries[i].Tool
			t.Result, t.Diff, t.Calls, t.Spill = ev.ToolOutput, ev.ToolDiff, ev.ToolCalls, ev.Spill
			if ev.ToolScript != "" {
				t.Script = ev.ToolScript
			}
			t.PermRuleID, t.PermReason = ev.PermRuleID, ev.PermReason
			if len(t.Calls) > 0 {
				t.Summary = fmt.Sprintf("调用 %d 个工具", len(t.Calls))
			}
			t.Done, t.IsError, t.ElapsedMS = true, ev.IsError, ev.ElapsedMS
			c.chat.invalidate(i)
			delete(c.pending, ev.ToolID)
		}
		if len(c.pending) == 0 && len(c.approvalQ) == 0 {
			c.setStatus("请求中…")
		}
		c.redraw()
	case agent.EventApprovalAsk:
		i := c.chat.append(msgView{Approval: &approvalView{
			ID: ev.ApprovalID, Tool: ev.ToolName, Summary: ev.ApprovalSummary,
			RuleID: ev.PermRuleID, Reason: ev.PermReason,
			OnceOnly: ev.ApprovalOptions == perm.OptionsOnceOnly,
		}})
		c.chat.follow = true
		c.chat.invalidate(i)
		c.approval[ev.ApprovalID] = i
		c.approvalQ = append(c.approvalQ, ev.ApprovalID)
		c.setStatus("等待权限确认")
		c.redraw()
	case agent.EventApprovalDone:
		if i, ok := c.approval[ev.ApprovalID]; ok {
			if a := c.chat.entries[i].Approval; a != nil {
				a.Resolved, a.Choice = true, ev.ApprovalChoice
				c.chat.invalidate(i)
			}
			delete(c.approval, ev.ApprovalID)
			q := c.approvalQ[:0]
			for _, id := range c.approvalQ {
				if id != ev.ApprovalID {
					q = append(q, id)
				}
			}
			c.approvalQ = q
		}
		if len(c.approvalQ) == 0 && c.turn != nil {
			c.setStatus("请求中…")
		}
		c.redraw()
	case agent.EventCompactPending:
		c.setStatus("上下文超限,正在紧急压缩…")
	case agent.EventCompact:
		c.onCompact(&ev)
	case agent.EventCompactDone:
		c.onCompactDone(ev)
	case agent.EventHook:
		c.addHookRun(HookRun{RuleID: ev.HookRuleID, Event: ev.HookEvent, Actions: ev.HookActions, ElapsedMS: ev.ElapsedMS, Status: ev.HookStatus, Output: ev.HookOutput})
		c.chat.invalidate(len(c.chat.entries) - 1)
		c.redraw()
	case agent.EventTurnDone:
		automatic := c.tasks.prompt.Origin == taskNoticeOrigin
		saveErr := c.saveTurn(ev)
		c.finishStream()
		c.completeTaskDelivery(ev.Turn)
		if c.wt != nil {
			c.wt.OnTurnDone()
		}
		if !automatic {
			c.observeMemory(ev)
			if saveErr == nil {
				c.maybeSummarize(ev)
			}
		}
		c.totals.InputTokens += ev.Usage.InputTokens
		c.totals.OutputTokens += ev.Usage.OutputTokens
		c.totals.CachedTokens += ev.Usage.CachedTokens
		c.totals.CacheWriteTokens += ev.Usage.CacheWriteTokens
		// 口径:InputTokens 已含缓存命中与写入;缓存数不再叠加,单独展示
		base := fmt.Sprintf("就绪 · 累计 ↑%d(缓存读 %d/写 %d) ↓%d token · 上轮 %dms",
			c.totals.InputTokens, c.totals.CachedTokens, c.totals.CacheWriteTokens, c.totals.OutputTokens, ev.Usage.ElapsedMS)
		if saveErr != nil {
			base += " · 会话写入失败"
		}
		if c.mcpHint != "" {
			base += " · " + c.mcpHint
			c.mcpHint = ""
		}
		switch ev.End {
		case agent.EndCapped:
			c.setStatus("已触顶收尾 · " + base)
		case agent.EndCanceled:
			c.setStatus("已取消 · " + base)
		case agent.EndDeadline:
			c.setStatus("已到截止时间 · " + base)
		case agent.EndRequestError, agent.EndProtocolError:
			msg := "请求失败"
			if ev.Err != nil {
				msg = ev.Err.Error()
			}
			c.chat.append(msgView{Role: llm.RoleAssistant, Err: msg})
			c.setStatus("错误: " + clipLine(msg, 60))
		default:
			c.setStatus(base)
		}
	}
}

// codemodeScript 从 codemode 的参数里取出脚本源码(工具行展开时显示);其它工具返回空。
func codemodeScript(name, args string) string {
	if name != "codemode" {
		return ""
	}
	var a struct {
		Code string `json:"code"`
	}
	if json.Unmarshal([]byte(args), &a) != nil {
		return ""
	}
	return a.Code
}

// answerApproval accepts only the choices visible on the active card.
func (c *ChatApp) answerApproval(r rune) {
	if len(c.approvalQ) == 0 {
		return
	}
	id := c.approvalQ[0]
	if r == 'a' && c.chat.entries[c.approval[id]].Approval.OnceOnly {
		return
	}
	switch r {
	case 'y', 'a', 'n':
		c.agent.ReplyApproval(id, r != 'n', r == 'a', "")
	}
}

func (c *ChatApp) appendReplyText(text string) {
	i := len(c.chat.entries) - 1
	started := i >= 0 && c.chat.entries[i].Streaming && c.chat.entries[i].Text != ""
	if !started && strings.TrimSpace(text) == "" {
		c.leading.WriteString(text)
		return
	}
	m := c.reply()
	if !started {
		m.Text = c.leading.String()
		c.leading.Reset()
		if m.Thinking != "" {
			m.ThinkMS = time.Since(c.thinking).Milliseconds()
			if c.chat.follow && !m.Collapsed {
				m.Collapsed = true
				c.chat.tailEnd = 0
			}
		}
	}
	m.Text += text
	c.setStatus("回复中…")
}

func (c *ChatApp) saveTurn(ev agent.Event) error {
	errMsg := ""
	if ev.Err != nil {
		errMsg = ev.Err.Error()
	}
	messages := ev.Turn
	if len(messages) == 0 && c.tasks.prompt.Origin == taskNoticeOrigin {
		messages = []llm.Message{c.tasks.prompt} // preserve the trigger if the event stream closes unexpectedly
	}
	turn := store.Turn{TS: time.Now(), User: c.user, Messages: messages,
		Usage: ev.Usage, Err: errMsg, End: ev.End.String(), Compactions: c.turnCompactions,
		CompletesFirstPrompt: c.firstPrompt}
	if c.agent != nil && c.agent.Compactor() != nil {
		turn.L1Decisions = c.agent.Compactor().PendingL1Decisions()
	}
	if err := c.session.AppendTurn(turn); err != nil {
		logx.Dev().Info("会话写入失败", "err", err.Error())
		return err
	}
	if c.agent != nil && c.agent.Compactor() != nil {
		c.agent.Compactor().MarkL1DecisionsPersisted(turn.L1Decisions)
	}
	return nil
}

// SetExitHook 注册退出收尾回调：在 Run 关闭终端后、关闭 session 前执行（用于 app_exit hook 与 Worktree 退出清理）。
func (c *ChatApp) SetExitHook(fn func()) {
	c.exitHook = fn
}

func (c *ChatApp) Run() error {
	defer func() {
		if c.exitHook != nil {
			c.exitHook()
		}
		_ = c.session.Close()
	}()
	app, err := newTerminalApp(tui.WithRootComponent(c), tui.WithMouse())
	if err != nil {
		return err
	}
	defer func() {
		prepared := c.preparing
		c.leaveTaskSession()
		c.finishStream()
		_ = app.Close()
		if prepared != nil {
			<-prepared
		}
	}()
	if err := app.Open(); err != nil {
		return err
	}
	setBracketedPaste(true)
	defer setBracketedPaste(false)
	if hint := c.startupHint(); hint != "" {
		c.setStatus(hint)
	}
	c.startupTrustPrompt()

	frames := time.NewTicker(time.Second / 60)
	defer frames.Stop()
	var typed, delta strings.Builder
	var deltaKind agent.EventKind
	var nextDeltaFrame time.Time
	flushInput := func() {
		if typed.Len() != 0 {
			c.editor.InsertText(typed.String())
			typed.Reset()
		}
	}
	flushDelta := func() {
		if delta.Len() != 0 {
			c.onEvent(agent.Event{Kind: deltaKind, Text: delta.String()})
			delta.Reset()
			nextDeltaFrame = time.Now().Add(time.Second / 30)
		}
	}
	var mcpUpdates <-chan struct{}
	if c.mcp != nil {
		mcpUpdates = c.mcp.Updates()
	}
	var taskUpdates <-chan struct{}
	if manager := c.taskManager(); manager != nil {
		taskUpdates = manager.Notifications()
	}
	var hookUpdates <-chan HookRun
	if c.hooks != nil {
		hookUpdates = c.hooks.Updates()
		for _, e := range c.hooks.LoadErrors() { // hook 文件加载失败:转录区提示(整层不生效)
			c.notice("hook 规则未生效: " + e)
		}
	}
	c.beginWorktreePrompts()
	defer c.endWorktreePrompts()
	for {
		c.deliverTaskNotices()
		select {
		case <-app.StopCh():
			return nil
		case <-taskUpdates:
			flushInput()
			c.tasks.ready = true
		case <-mcpUpdates:
			c.onMcpUpdate()
			c.drainNotices()
			app.Render()
		case r := <-hookUpdates:
			c.addHookRun(r)
			c.drainNotices()
			c.redraw()
		case r := <-c.loginDone:
			c.drainNotices() // 授权链接先于结果通知显示
			c.onLoginDone(r.name, r.err)
			app.Render()
		case <-c.pendingWorktreeCancelCh():
			c.dismissWorktreePrompt()
			c.setStatus("已取消 Worktree 操作")
			app.Render()
		case req := <-c.wtPrompts:
			flushDelta()
			c.openToolWorktreePrompt(req)
			app.Render()
		case ev := <-app.Events():
			switch e := ev.(type) {
			case pasteEvent:
				if !c.busy() && c.editor.IsFocused() && e.text != "" {
					c.dismissMemoryPrompt()
					if c.pendingWT != nil && c.pendingWT.kind != "tool_exit" {
						c.dismissWorktreePrompt()
					}
					c.closeCompletion()
					typed.WriteString(e.text)
				}
				continue
			case tui.KeyEvent:
				r, insert := inputRune(e)
				isEsc := e.Is(tui.KeyEscape, tui.ModNone)
				if c.pendingWT != nil && typed.Len() == 0 {
					if (isEsc && c.handleWorktreeKey(27, true)) || (insert && c.handleWorktreeKey(r, false)) {
						flushDelta()
						app.Render()
						continue
					}
				}
				if c.turn != nil && len(c.approvalQ) > 0 &&
					(c.tasks.prompt.Origin == taskNoticeOrigin || strings.TrimSpace(c.editor.Text()) == "") &&
					insert && (r == 'y' || r == 'a' || r == 'n') {
					flushDelta()
					c.answerApproval(r)
					continue
				}
				focused := c.editor.IsFocused()
				if !c.busy() {
					if focused {
						tab := e.Is(tui.KeyTab, tui.ModNone)
						if tab {
							flushInput()
						}
						if c.handleCompletionKey(e) || (tab && c.openCompletion(c.editor.Text())) {
							app.Render()
							continue
						}
					}
					if typed.Len() == 0 {
						if insert && c.handleTrustKey(r) {
							app.Render()
							continue
						}
						if (e.Is(tui.KeyEscape, tui.ModNone) && c.handleMemoryKey(27)) || (insert && c.handleMemoryKey(r)) {
							app.Render()
							continue
						}
					}
				}
				if isEsc && c.detachTask() {
					app.Render()
					continue
				}
				if focused && insert {
					if !c.busy() {
						c.closeCompletion()
						typed.WriteRune(r)
					}
					continue
				}
				if focused && c.busy() && (e.Key == tui.KeyBackspace || e.Key == tui.KeyDelete) {
					continue
				}
			case tui.MouseEvent:
				if e.Button == tui.MouseLeft && e.Action == tui.MousePress {
					c.closeCompletion()
				}
			}
			flushInput()
			if mouse, ok := ev.(tui.MouseEvent); !ok || (mouse.Button != tui.MouseWheelUp && mouse.Button != tui.MouseWheelDown) {
				flushDelta()
			}
			// go-tui's TextArea blurs itself on Escape; EiCode has already handled it above
			// and must keep the composer focused (see SPEC: Escape with nothing to dismiss).
			if key, ok := ev.(tui.KeyEvent); !ok || !key.Is(tui.KeyEscape, tui.ModNone) {
				app.Dispatch(ev)
			}
		case prep := <-c.preparing:
			c.onTurnPrepared(prep)
		case ev, ok := <-c.turn:
			if ok && (ev.Kind == agent.EventTextDelta || ev.Kind == agent.EventThinkingDelta) {
				if ev.Kind != deltaKind {
					flushDelta()
					deltaKind = ev.Kind
				}
				delta.WriteString(ev.Text)
				continue
			}
			flushDelta()
			if !ok {
				if c.compacting {
					// 压缩流意外关闭:按失败收尾
					c.compacting = false
					c.onCompactDone(agent.Event{Err: fmt.Errorf("压缩流意外中断")})
					continue
				}
				ev = agent.Event{Kind: agent.EventTurnDone, End: agent.EndRequestError, Err: fmt.Errorf("生成流意外中断")}
			}
			c.onEvent(ev)
		case now := <-frames.C:
			flushInput()
			if !now.Before(nextDeltaFrame) {
				flushDelta()
			}
			app.Render()
		}
	}
}

func inputRune(key tui.KeyEvent) (rune, bool) {
	if key.Key == tui.KeyRune && key.Mod&^tui.ModShift == 0 {
		return key.Rune, true
	}
	if (key.Key == tui.KeyRune && key.Mod == tui.ModCtrl && key.Rune == 'j') ||
		(key.Key == tui.KeyEnter && (key.Mod == tui.ModShift || key.Mod == tui.ModAlt)) {
		return '\n', true
	}
	return 0, false
}
