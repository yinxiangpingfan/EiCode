// Package tui 实现 EiCode 的聊天终端界面(go-tui / GSX)。
// 布局与交互契约见本目录 SPEC.md。
package tui

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	tui "github.com/grindlemire/go-tui"

	"eicode/internal/llm"
	"eicode/internal/logx"
	"eicode/internal/store"
)

//go:generate go run github.com/grindlemire/go-tui/cmd/tui generate ./...

// msgView 一条消息的展示状态(State 元素,变更即触发重渲染)。
type msgView struct {
	Role      llm.Role
	Text      string // 用户文本 / 助手正文(markdown)
	Thinking  string // 思考内容
	ThinkMS   int64  // 思考耗时(折叠行展示)
	Collapsed bool   // 思考是否折叠
	Err       string // 本轮错误摘要
	Streaming bool   // 流式中
}

// ChatApp 聊天界面根组件。
type ChatApp struct {
	app      *tui.App
	provider llm.Provider
	session  *store.Session
	title    string

	msgs      *tui.State[[]msgView]
	status    *tui.State[string]
	inputText *tui.State[string]
	scrollY   *tui.State[int]
	following *tui.State[bool]
	feed      *tui.Ref
	events    chan llm.Event

	mu         sync.Mutex
	streaming  bool
	cancel     context.CancelFunc
	curUser    string
	thinkStart time.Time
	totals     llm.Usage
}

// New 构造聊天界面;provider 与 session 由 cmd 层装配(架构铁律:TUI 不依赖具体适配器)。
func New(provider llm.Provider, session *store.Session) *ChatApp {
	return &ChatApp{
		provider: provider,
		session:  session,
		title:    fmt.Sprintf("%s · %s · 会话 %s", provider.Name(), session.Model, session.ID[:min(6, len(session.ID))]),
		msgs:     tui.NewState([]msgView{}),
		status:   tui.NewState("就绪"),
		inputText: tui.NewState(""),
		scrollY:  tui.NewState(0),
		following: tui.NewState(true),
		feed:     tui.NewRef(),
		events:   make(chan llm.Event, 64),
	}
}

// BindApp 捕获 app 引用(挂载时由框架调用)。
func (c *ChatApp) BindApp(app *tui.App) { c.app = app }

// LoadHistory 把恢复的会话历史渲染进聊天区(仅展示,不再请求)。
func (c *ChatApp) LoadHistory() {
	var views []msgView
	for _, m := range c.session.History {
		v := msgView{Role: m.Role}
		for _, b := range m.Blocks {
			if b.Kind == llm.BlockThinking {
				v.Thinking += b.Text
			} else {
				v.Text += b.Text
			}
		}
		// 恢复的历史:思考默认折叠
		if v.Thinking != "" {
			v.Collapsed = true
			v.ThinkMS = 0
		}
		views = append(views, v)
	}
	c.msgs.Set(views)
	if len(views) > 0 {
		c.status.Set(fmt.Sprintf("已恢复会话,共 %d 轮", len(views)/2))
	}
}

// Watchers 事件 channel → 界面;消息变化 → 自动跟随底部。
func (c *ChatApp) Watchers() []tui.Watcher {
	return []tui.Watcher{
		tui.Watch(c.events, c.onEvent),
		tui.OnChange(c.msgs, func([]msgView) { c.autoScroll() }),
	}
}

// KeyMap 全局键位。
func (c *ChatApp) KeyMap() tui.KeyMap {
	return tui.KeyMap{
		tui.On(tui.KeyCtrlC, func(ke tui.KeyEvent) {
			c.mu.Lock()
			streaming := c.streaming
			cancel := c.cancel
			c.mu.Unlock()
			if streaming && cancel != nil {
				cancel()
				c.status.Set("已中断")
				return
			}
			ke.App().Stop()
		}),
		tui.On(tui.KeyCtrlT, func(ke tui.KeyEvent) { c.toggleLastThinking() }),
	}
}

// HandleMouse 滚轮滚动,并在触底时恢复自动跟随。
func (c *ChatApp) HandleMouse(me tui.MouseEvent) bool {
	switch me.Button {
	case tui.MouseWheelUp:
		c.scrollBy(-3)
		return true
	case tui.MouseWheelDown:
		c.scrollBy(3)
		return true
	}
	return false
}

func (c *ChatApp) scrollBy(delta int) {
	el := c.feed.El()
	if el == nil {
		return
	}
	_, maxY := el.MaxScroll()
	newY := c.scrollY.Get() + delta
	if newY < 0 {
		newY = 0
	}
	if newY > maxY {
		newY = maxY
	}
	c.scrollY.Set(newY)
	c.following.Set(newY >= maxY)
}

func (c *ChatApp) autoScroll() {
	if !c.following.Get() {
		return
	}
	c.scrollY.Set(math.MaxInt)
}

// mdWidth markdown 渲染宽度:终端宽 - 边距,窗口变化时自动重排。
func (c *ChatApp) mdWidth() int {
	if c.app == nil {
		return 80
	}
	w, _ := c.app.Size()
	if w < 24 {
		w = 24
	}
	return w - 4
}

// handleSubmit 输入框提交入口(textarea onSubmit)。
func (c *ChatApp) handleSubmit(text string) {
	c.mu.Lock()
	if c.streaming {
		c.mu.Unlock()
		c.status.Set("生成中,按 Ctrl+C 中断")
		return
	}
	c.mu.Unlock()

	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	c.inputText.Set("")

	if strings.HasPrefix(text, "/") {
		c.command(text)
		return
	}
	c.ask(text)
}

func (c *ChatApp) command(cmd string) {
	switch {
	case cmd == "/new":
		if err := c.session.NewFile(); err != nil {
			logx.Dev().Info("新建会话失败", "err", err.Error())
		}
		c.msgs.Set(nil)
		c.scrollY.Set(0)
		c.status.Set("已开启新会话")
	case cmd == "/exit":
		if c.app != nil {
			c.app.Stop()
		}
	default:
		c.status.Set(fmt.Sprintf("未知命令 %s(可用:/new /exit)", cmd))
	}
}

// ask 发起一轮对话:追加展示视图,后台流式请求,事件经 c.events 汇入。
func (c *ChatApp) ask(question string) {
	views := append(c.msgs.Get(),
		msgView{Role: llm.RoleUser, Text: question},
		msgView{Role: llm.RoleAssistant, Streaming: true},
	)
	c.msgs.Set(views)
	c.following.Set(true)
	c.status.Set("请求中…")

	history := make([]llm.Message, 0, len(c.session.History)+1)
	history = append(history, c.session.History...)
	history = append(history, llm.Message{
		Role:   llm.RoleUser,
		Blocks: []llm.Block{{Kind: llm.BlockText, Text: question}},
	})

	ctx, cancel := context.WithCancel(context.Background())
	c.mu.Lock()
	c.streaming = true
	c.cancel = cancel
	c.curUser = question
	c.thinkStart = time.Time{}
	c.mu.Unlock()

	go func() {
		ch, err := c.provider.Stream(ctx, llm.Request{History: history})
		if err != nil {
			c.events <- llm.Event{Kind: llm.EventError, Err: err}
			return
		}
		for ev := range ch {
			c.events <- ev
		}
	}()
}

// onEvent 归一化事件 → 界面状态与落盘。
func (c *ChatApp) onEvent(ev llm.Event) {
	switch ev.Kind {
	case llm.EventThinkingDelta:
		c.mu.Lock()
		if c.thinkStart.IsZero() {
			c.thinkStart = time.Now()
		}
		c.mu.Unlock()
		c.updateLast(func(m *msgView) {
			m.Thinking += ev.Text
			m.Collapsed = false // 流式期间展开
		})
		c.status.Set("思考中…")

	case llm.EventTextDelta:
		c.updateLast(func(m *msgView) {
			// 首个正文到达:折叠思考并定格耗时
			if !m.Collapsed && m.Thinking != "" {
				m.Collapsed = true
				c.mu.Lock()
				if !c.thinkStart.IsZero() {
					m.ThinkMS = time.Since(c.thinkStart).Milliseconds()
				}
				c.mu.Unlock()
			}
			m.Text += ev.Text
			m.Streaming = false
		})
		c.status.Set("回复中…(Ctrl+C 中断)")

	case llm.EventDone:
		c.mu.Lock()
		c.streaming = false
		c.cancel = nil
		c.totals.InputTokens += ev.Usage.InputTokens
		c.totals.OutputTokens += ev.Usage.OutputTokens
		c.totals.CachedTokens += ev.Usage.CachedTokens
		user := c.curUser
		c.mu.Unlock()

		var blocks []llm.Block
		if ev.Message != nil {
			blocks = ev.Message.Blocks
		}
		c.finishTurn(user, blocks, ev.Usage, "")

	case llm.EventError:
		c.mu.Lock()
		c.streaming = false
		c.cancel = nil
		user := c.curUser
		c.mu.Unlock()
		msg := "请求失败"
		if ev.Err != nil {
			msg = ev.Err.Error()
		}
		c.updateLast(func(m *msgView) {
			m.Streaming = false
			m.Err = msg
			// 纯思考无正文:不折叠
			if m.Text == "" && m.Thinking != "" {
				m.Collapsed = false
			}
		})
		c.finishTurn(user, nil, llm.Usage{}, msg)
		c.status.Set("错误:" + truncateRunes(msg, 60))
	}
}

// finishTurn 收尾:更新视图完成态 + 会话落盘 + 状态栏。
func (c *ChatApp) finishTurn(user string, blocks []llm.Block, usage llm.Usage, errMsg string) {
	if len(blocks) > 0 {
		c.updateLast(func(m *msgView) { m.Streaming = false })
	}
	err := c.session.AppendTurn(store.Turn{
		TS:     time.Now(),
		User:   user,
		Blocks: blocks,
		Usage:  usage,
		Err:    errMsg,
	})
	if err != nil {
		logx.Dev().Info("会话写入失败", "err", err.Error())
	}
	if errMsg == "" {
		c.mu.Lock()
		t := c.totals
		c.mu.Unlock()
		c.status.Set(fmt.Sprintf("就绪 · 累计 ↑%d ↓%d token · 上轮 %dms",
			t.InputTokens+t.CachedTokens, t.OutputTokens, usage.ElapsedMS))
	}
}

// updateLast 修改最后一条消息视图。
func (c *ChatApp) updateLast(fn func(m *msgView)) {
	views := c.msgs.Get()
	if len(views) == 0 {
		return
	}
	fn(&views[len(views)-1])
	c.msgs.Set(views)
}

// toggleLastThinking Ctrl+T:展开/折叠最后一条助手消息的思考。
func (c *ChatApp) toggleLastThinking() {
	views := c.msgs.Get()
	for i := len(views) - 1; i >= 0; i-- {
		if views[i].Role == llm.RoleAssistant && views[i].Thinking != "" {
			views[i].Collapsed = !views[i].Collapsed
			if views[i].ThinkMS == 0 && !views[i].Collapsed {
				views[i].ThinkMS = -1 // 未知耗时:展示为"思考"
			}
			c.msgs.Set(views)
			return
		}
	}
}

// toggleThinking 点击折叠行展开/收起指定消息。
func (c *ChatApp) toggleThinking(i int) {
	views := c.msgs.Get()
	if i < 0 || i >= len(views) {
		return
	}
	if views[i].Thinking == "" {
		return
	}
	views[i].Collapsed = !views[i].Collapsed
	c.msgs.Set(views)
}

// Run 启动应用(阻塞)。
func (c *ChatApp) Run() error {
	app, err := tui.NewApp(tui.WithRootComponent(c))
	if err != nil {
		return err
	}
	c.app = app
	defer app.Close()
	return app.Run()
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
