// hooks.go TUI 侧的 hook 接入:每次运行一行可折叠的 hook 行(agent 事件流里的 EventHook,以及 cmd 经
// HookController 推来的 app_start/app_exit/session_start 与异步完成记录);/hooks 的报告;
// 会话开始经 SetSessionHook 回调交给 cmd。
package tui

import (
	"fmt"
	"strings"
)

// HookStatus /hooks 列表里的一层。
type HookStatus struct {
	Name    string // user | project
	Path    string
	Rules   int
	State   string // 已加载 / 未载入(原因)
	Err     string // 最近一次加载错误
	Ignored bool
}

// HookRun cmd 侧推来的一条运行记录(与 agent.EventHook 的字段一致)。
type HookRun struct {
	RuleID    string
	Event     string
	Actions   string
	ElapsedMS int64
	Status    string // ok | failed | denied
	Output    string
}

// HookController TUI 需要的 hook 能力;cmd 用 hook.Engine 装配。
type HookController interface {
	// Summaries 两层文件的状态(user 在前)。
	Summaries() []HookStatus
	// LoadErrors 启动时要在转录区提示的加载错误。
	LoadErrors() []string
	// Updates cmd 触发的运行记录与异步完成记录;可为 nil。
	Updates() <-chan HookRun
}

// hookView 转录区的一行:默认折叠,展开看 stdout/stderr 摘要。
type hookView struct {
	ID, Event, Actions, Status, Output string
	ElapsedMS                          int64
	Expanded                           bool
}

// SetHooks 注入 hook 控制器;nil = 未启用。
func (c *ChatApp) SetHooks(h HookController) { c.hooks = h }

// SetSessionHook 会话开始回调:草稿首次发送前(source=new)与 /resume 切换后(source=resume)。
func (c *ChatApp) SetSessionHook(fn func(sessionID, source string)) { c.sessionHook = fn }

// addHookRun 追加一行 hook 记录(主线程调用)。
func (c *ChatApp) addHookRun(r HookRun) {
	c.sealReply()
	c.chat.follow = true
	c.chat.append(msgView{Hook: &hookView{ID: r.RuleID, Event: r.Event, Actions: r.Actions, Status: r.Status, Output: r.Output, ElapsedMS: r.ElapsedMS}})
	c.redraw()
}

// hooksReport /hooks 的报告文本。
func (c *ChatApp) hooksReport() string {
	var b strings.Builder
	if c.hooks == nil {
		return "hook 规则: 未启用\n"
	}
	fmt.Fprintf(&b, "hook 规则(user > project,两层全部生效;项目级须 /trust):\n")
	for _, l := range c.hooks.Summaries() {
		fmt.Fprintf(&b, "  - %-7s %2d 条规则 · %s · %s\n", l.Name, l.Rules, l.State, l.Path)
		if l.Err != "" {
			fmt.Fprintf(&b, "    错误: %s\n", l.Err)
		}
	}
	b.WriteString("变更: 修改 hooks.yaml 后重启或 /trust 重载 · 事件: ")
	b.WriteString(strings.Join([]string{"app_start", "session_start", "user_prompt_submit", "pre/post_model_request", "pre/post_tool_use", "stop", "post_compact", "app_exit"}, " "))
	return b.String()
}
