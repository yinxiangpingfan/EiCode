package tui

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// MCPState MCP server 的连接状态(由 cmd 从 mcp.Manager 的状态映射过来;TUI 不依赖 mcp 包)。
type MCPState int

const (
	MCPConnecting MCPState = iota
	MCPReady
	MCPNeedLogin
	MCPFailed
	MCPDisabled
)

func (s MCPState) String() string {
	switch s {
	case MCPConnecting:
		return "连接中"
	case MCPReady:
		return "正常"
	case MCPNeedLogin:
		return "需要登录"
	case MCPFailed:
		return "失败"
	case MCPDisabled:
		return "已禁用"
	}
	return "未知"
}

// MCPStatus /mcp 列表里的一行。
type MCPStatus struct {
	Name     string
	State    MCPState
	Exposure string // codemode | direct
	Tools    int
	Err      string // 失败/需登录的原因摘要
}

// MCPController TUI 需要的 MCP 能力;cmd 用 mcp.Manager 装配。
type MCPController interface {
	// Statuses 全部 server 的当前状态(按名称排序,含未启用的)。
	Statuses() []MCPStatus
	// Updates 每次状态变化后收到一次信号(合并);可为 nil。
	Updates() <-chan struct{}
	// Ready 首个请求前的等待句柄:最多等几秒直到 server 都不再是连接中,ctx 取消即返回。
	Ready() func(ctx context.Context) error
	// Login 对一个 http server 做 OAuth 登录;showURL 在拿到授权链接时被调用(可能在别的 goroutine)。
	Login(ctx context.Context, name string, showURL func(string)) error
	Logout(name string) error
	// ProjectPending 是否存在尚未生效的项目级 MCP 声明(文件在,但项目未信任)。
	ProjectPending() bool
	// TrustProject 项目刚被 /trust 信任后加载项目级声明,返回处理的 server 数。
	TrustProject(ctx context.Context) (int, error)
}

// mcpLoginTimeout 等待用户完成浏览器授权的上限(与 mcp 包一致,另加网络余量)。
const mcpLoginTimeout = 6 * time.Minute

// SetMCP 注入 MCP 控制器;nil = 未启用。
func (c *ChatApp) SetMCP(m MCPController) { c.mcp = m }

// notice 追加一条界面通知(仅显示,不进会话历史)。
func (c *ChatApp) notice(text string) {
	c.chat.follow = true
	i := c.chat.append(msgView{Notice: text})
	c.chat.invalidate(i)
}

// postNotice 其他 goroutine 投递界面通知;由主循环 drainNotices 取走显示。
func (c *ChatApp) postNotice(text string) {
	select {
	case c.notices <- text:
	default: // 通知不是关键信息,满了就丢
	}
}

func (c *ChatApp) drainNotices() {
	for {
		select {
		case text := <-c.notices:
			c.notice(text)
		default:
			return
		}
	}
}

// mcpReport /mcp 的输出:每个 server 一行,失败/需登录的附原因与下一步。
func (c *ChatApp) mcpReport() string {
	if c.mcp == nil {
		return "MCP 未启用"
	}
	statuses := c.mcp.Statuses()
	if len(statuses) == 0 {
		return "未配置 MCP server:在 ~/.eicode/config.yaml 的 mcp.servers 下声明。"
	}
	var b strings.Builder
	b.WriteString("MCP servers:")
	for _, st := range statuses {
		line := fmt.Sprintf("- %s · %s · %s", st.Name, st.State, st.Exposure)
		if st.Tools > 0 {
			line += fmt.Sprintf(" · %d 个工具", st.Tools)
		}
		b.WriteString("\n" + line)
		if st.Err != "" {
			b.WriteString("\n  " + st.Err)
		}
		if st.State == MCPNeedLogin {
			b.WriteString(fmt.Sprintf("\n  输入 /mcp login %s 登录", st.Name))
		}
	}
	return b.String()
}

// mcpLogin 后台发起 OAuth 登录:授权链接显示在转录区,完成后在状态行报告结果。
func (c *ChatApp) mcpLogin(name string) {
	if c.mcp == nil {
		c.setStatus("MCP 未启用")
		return
	}
	if c.loggingIn != "" {
		c.setStatus(fmt.Sprintf("MCP 登录进行中:%s", c.loggingIn))
		return
	}
	c.loggingIn = name
	c.setStatus(fmt.Sprintf("MCP 登录中:%s(授权链接见下方,浏览器应已打开)", name))
	ctx, cancel := context.WithTimeout(context.Background(), mcpLoginTimeout)
	go func() {
		defer cancel()
		err := c.mcp.Login(ctx, name, func(url string) {
			c.postNotice(fmt.Sprintf("MCP 登录 %s:请在浏览器打开下面的链接完成授权(若浏览器没有自动打开):\n%s", name, url))
		})
		c.loginDone <- loginResult{name: name, err: err}
	}()
}

func (c *ChatApp) onLoginDone(name string, err error) {
	c.loggingIn = ""
	switch {
	case err != nil:
		c.notice(fmt.Sprintf("MCP 登录 %s 失败:%v", name, err))
		c.setStatus(fmt.Sprintf("MCP 登录失败:%s(/mcp 重试)", clipLine(err.Error(), 60)))
	default:
		c.notice(fmt.Sprintf("MCP 登录 %s 完成", name))
		c.setStatus(fmt.Sprintf("MCP 已登录:%s", name))
	}
}

func (c *ChatApp) mcpLogout(name string) {
	if c.mcp == nil {
		c.setStatus("MCP 未启用")
		return
	}
	if err := c.mcp.Logout(name); err != nil {
		c.setStatus("退出登录失败: " + err.Error())
		return
	}
	c.setStatus(fmt.Sprintf("MCP 已退出登录:%s", name))
}

// onMcpUpdate 状态变化时检查:启动失败或需要登录的 server 在状态行提示一次,
// 恢复正常后清除记录,下次再出问题还会提示。生成期间收到的提示留到本轮结束再显示。
func (c *ChatApp) onMcpUpdate() {
	if c.mcp == nil {
		return
	}
	var hints []string
	for _, st := range c.mcp.Statuses() {
		switch st.State {
		case MCPFailed, MCPNeedLogin:
			if c.mcpNotified[st.Name] {
				continue
			}
			c.mcpNotified[st.Name] = true
			if st.State == MCPNeedLogin {
				hints = append(hints, fmt.Sprintf("MCP: %s 需要登录(/mcp login %s)", st.Name, st.Name))
			} else {
				hints = append(hints, fmt.Sprintf("MCP: %s 连接失败(/mcp 查看)", st.Name))
			}
		default:
			delete(c.mcpNotified, st.Name)
		}
	}
	if len(hints) == 0 {
		return
	}
	hint := strings.Join(hints, ";")
	if c.turn != nil {
		c.mcpHint = strings.Join(nonEmpty(c.mcpHint, hint), ";")
		return
	}
	c.setStatus(hint)
}

func nonEmpty(parts ...string) []string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// trustProjectMCP /trust 成功后加载项目级 MCP 声明(存在才处理),状态行报告结果。
func (c *ChatApp) trustProjectMCP() {
	msg := "已信任本项目的权限配置,项目内规则已生效"
	if c.mcp != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		n, err := c.mcp.TrustProject(ctx) // 没有项目级声明时返回 0
		switch {
		case err != nil:
			msg += ";项目级 MCP 声明加载失败: " + err.Error()
		case n > 0:
			msg += fmt.Sprintf(";项目级 MCP server %d 个连接中(/mcp 查看)", n)
		}
	}
	c.setStatus(msg)
}

// startupHint 启动时的状态行提示:项目内有未信任的权限配置或 MCP server 声明。
func (c *ChatApp) startupHint() string {
	permPending := c.engine != nil && c.engine.NeedTrust()
	switch {
	case permPending && c.mcp != nil && c.mcp.ProjectPending():
		return "检测到项目内权限配置或 MCP server 声明(未信任,已忽略);输入 /trust 信任后生效"
	case permPending:
		return "检测到项目内权限配置(未信任,已忽略);输入 /trust 信任后生效"
	case c.mcp != nil && c.mcp.ProjectPending():
		return "检测到项目内 MCP server 声明(未信任,已忽略);输入 /trust 信任后生效"
	}
	return ""
}
