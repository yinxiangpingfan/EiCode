// Package tui renders the EiCode terminal client.
package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tui "github.com/grindlemire/go-tui"

	"eicode/internal/agent"
	"eicode/internal/envsnap"
	"eicode/internal/llm"
	"eicode/internal/logx"
	"eicode/internal/store"
	"eicode/internal/tool"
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
}

type composer struct {
	*tui.TextArea
	busy func() bool
}

// The real terminal cursor does not need the textarea's virtual blink timer.
func (*composer) Watchers() []tui.Watcher { return nil }

func (c *composer) Render(app *tui.App) *tui.Element {
	el := c.TextArea.Render(app)
	if c.busy() {
		el.SetCursorSource(nil)
	}
	return el
}

// ChatApp owns the view and consumes one agent event stream at a time.
type ChatApp struct {
	app     *tui.App
	agent   *agent.Agent
	session *store.Session
	editor  *composer
	status  *tui.State[string]
	chat    transcript
	pending map[string]int

	turn      <-chan agent.Event
	cancel    context.CancelFunc
	canceling bool // 已请求取消,等待终止事件
	user      string
	leading   strings.Builder
	thinking  time.Time
	totals    llm.Usage
	plan      bool // Plan 模式:只读探索;不持久化,重启后从普通模式开始
	planTurns int  // 进入 Plan 后的用户轮计数(注入节奏:1/5/精简)
	maxCalls  int  // 每次用户请求的模型调用上限
}

func New(a *agent.Agent, session *store.Session, maxModelCalls int) *ChatApp {
	if maxModelCalls <= 0 {
		maxModelCalls = agent.DefaultMaxModelCalls
	}
	c := &ChatApp{
		agent: a, session: session, status: tui.NewState("就绪"),
		chat: transcript{follow: true}, pending: make(map[string]int),
		maxCalls: maxModelCalls,
	}
	c.editor = &composer{
		TextArea: tui.NewTextArea(
			tui.WithTextAreaMaxHeight(8),
			tui.WithTextAreaBorder(tui.BorderRounded),
			tui.WithTextAreaFocusColor(tui.Cyan),
			tui.WithTextAreaAutoFocus(true),
			tui.WithTextAreaOnSubmit(c.handleSubmit),
			tui.WithTextAreaElementOptions(tui.WithWidthPercent(100), tui.WithKey("composer")),
		),
		busy: func() bool { return c.turn != nil },
	}
	return c
}

func (c *ChatApp) BindApp(app *tui.App) {
	c.app = app
	c.status.BindApp(app)
}

type chatFrame struct {
	*ChatApp
	panel *tui.Element
}

func (c *ChatApp) Render(app *tui.App) *tui.Element {
	panel := newChatPanel()
	frame := (&chatFrame{ChatApp: c, panel: panel}).Render(app)
	w, h := app.Size()
	frame.Calculate(w, h)
	viewport := panel.ContentRect()
	c.chat.drawVisible(panel, viewport.Width, viewport.Height)
	return frame
}

func (c *ChatApp) title() string {
	return fmt.Sprintf("%s · %s · 会话 %s", c.session.Provider, c.session.Model, c.session.ID[:min(6, len(c.session.ID))])
}

// LoadHistory restores display entries without starting a model request.
func (c *ChatApp) LoadHistory() {
	c.chat = transcript{follow: true}
	pending := make(map[string]*toolView)
	for _, m := range c.session.History {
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
					t.Result, t.Diff = r.Content, r.Diff
					t.IsError, t.Done = r.IsError, true
					delete(pending, r.ToolID)
				}
			}
		}
		appendText()
	}
	for _, t := range pending {
		t.Interrupted = true
	}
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
			if c.turn == nil {
				ev.App().Stop()
				return
			}
			if !c.canceling && c.cancel != nil {
				// 请求取消:继续消费本轮直到终止事件(结果与正文仍会落盘)
				c.canceling = true
				c.cancel()
				c.setStatus("取消中…")
				return
			}
			// 再按一次 Ctrl+C:强制脱离(兑底,不等待收尾)
			c.finishStream()
			c.setStatus("已强制中断")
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
	}
	if expanded {
		c.chat.reveal(i, action)
	}
	c.chat.tailEnd = 0
	c.chat.invalidate(i)
	c.redraw()
}

func (c *ChatApp) handleSubmit(text string) {
	if c.turn != nil {
		return
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return
	}
	c.editor.Clear()
	if strings.HasPrefix(trimmed, "/") {
		c.command(trimmed)
		return
	}

	c.chat.follow = true
	user := llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: text}}}
	c.chat.append(msgView{Role: llm.RoleUser, Text: text})
	c.chat.append(msgView{Role: llm.RoleAssistant, Streaming: true})
	c.setStatus("请求中…")
	history := append(append([]llm.Message(nil), c.session.History...), user)
	ctx, cancel := context.WithCancel(context.Background())
	c.user, c.cancel, c.canceling = text, cancel, false
	mode := tool.ModeBuild
	if c.plan {
		mode = tool.ModePlan
		c.planTurns++
	}
	c.turn = c.agent.Run(ctx, history, agent.RunOpts{
		Mode: mode, MaxModelCalls: c.maxCalls,
		PlanTurns: c.planTurns, CacheKey: c.session.ID, GitWatch: true,
	})
}

func (c *ChatApp) command(cmd string) {
	switch cmd {
	case "/new":
		if err := c.session.NewFile(); err != nil {
			logx.Dev().Info("新建会话失败", "err", err.Error())
		}
		// 新会话重建环境快照(首条消息,缓存前缀随之重建)
		if err := c.session.AppendEnv(envsnap.Gather(c.session.Cwd).Message()); err != nil {
			logx.Dev().Info("环境快照写入失败", "err", err.Error())
		}
		c.chat = transcript{follow: true}
		c.totals = llm.Usage{}
		c.plan = false
		c.planTurns = 0
		c.setStatus("已开启新会话")
	case "/plan":
		c.plan = true
		c.planTurns = 0
		c.setStatus("已进入 Plan(只读探索;/build 退出)")
	case "/build":
		was := c.plan
		c.plan = false
		c.planTurns = 0
		if was {
			c.setStatus("已退出 Plan;实施需另行发送指令")
		} else {
			c.setStatus("已在普通模式")
		}
	case "/exit":
		c.app.Stop()
	default:
		c.setStatus(fmt.Sprintf("未知命令 %s(可用:/new /plan /build /exit)", cmd))
	}
}

// setStatus 统一带 Plan 前缀的状态行更新。
func (c *ChatApp) setStatus(s string) {
	if c.plan {
		s = "Plan · " + s
	}
	c.status.Set(s)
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
	c.turn = nil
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
		c.pending[ev.ToolID] = c.chat.append(msgView{
			Tool: newToolView(ev.ToolName, ev.ArgsSummary, ev.ToolArgs),
		})
		c.setStatus(fmt.Sprintf("执行 %s…", ev.ToolName))
	case agent.EventToolEnd:
		if i, ok := c.pending[ev.ToolID]; ok {
			t := c.chat.entries[i].Tool
			t.Result, t.Diff = ev.ToolOutput, ev.ToolDiff
			t.Done, t.IsError, t.ElapsedMS = true, ev.IsError, ev.ElapsedMS
			c.chat.invalidate(i)
			delete(c.pending, ev.ToolID)
		}
		if len(c.pending) == 0 {
			c.setStatus("请求中…")
		}
		c.redraw()
	case agent.EventTurnDone:
		c.finishStream()
		c.saveTurn(ev)
		c.totals.InputTokens += ev.Usage.InputTokens
		c.totals.OutputTokens += ev.Usage.OutputTokens
		c.totals.CachedTokens += ev.Usage.CachedTokens
		c.totals.CacheWriteTokens += ev.Usage.CacheWriteTokens
		// 口径:InputTokens 已含缓存命中与写入;缓存数不再叠加,单独展示
		base := fmt.Sprintf("就绪 · 累计 ↑%d(缓存读 %d/写 %d) ↓%d token · 上轮 %dms",
			c.totals.InputTokens, c.totals.CachedTokens, c.totals.CacheWriteTokens, c.totals.OutputTokens, ev.Usage.ElapsedMS)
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

func (c *ChatApp) saveTurn(ev agent.Event) {
	errMsg := ""
	if ev.Err != nil {
		errMsg = ev.Err.Error()
	}
	if err := c.session.AppendTurn(store.Turn{
		TS: time.Now(), User: c.user, Messages: ev.Turn, Usage: ev.Usage, Err: errMsg, End: ev.End.String(),
	}); err != nil {
		logx.Dev().Info("会话写入失败", "err", err.Error())
	}
}

func (c *ChatApp) Run() error {
	app, err := newTerminalApp(tui.WithRootComponent(c), tui.WithMouse())
	if err != nil {
		return err
	}
	defer app.Close()
	defer c.finishStream()
	if err := app.Open(); err != nil {
		return err
	}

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
	for {
		select {
		case <-app.StopCh():
			return nil
		case ev := <-app.Events():
			if key, ok := ev.(tui.KeyEvent); ok && c.editor.IsFocused() {
				if r, insert := inputRune(key); insert {
					if c.turn == nil {
						typed.WriteRune(r)
					}
					continue
				}
				if c.turn != nil && (key.Key == tui.KeyBackspace || key.Key == tui.KeyDelete) {
					continue
				}
			}
			flushInput()
			if mouse, ok := ev.(tui.MouseEvent); !ok || (mouse.Button != tui.MouseWheelUp && mouse.Button != tui.MouseWheelDown) {
				flushDelta()
			}
			app.Dispatch(ev)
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
