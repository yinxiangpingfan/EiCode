// Package mcp 是 EiCode 的 MCP 客户端:按配置连接外部 MCP server(stdio / Streamable HTTP),
// 为每个 server 维护一个长生命周期客户端对象——配置、工具目录、凭据与会话句柄,
// 并把工具调用转发给 server。连接在后台建立,断开后在下一次调用时惰性重建。
//
// 本包不 import agent/tui/perm/store;由 cmd 层装配。
package mcp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"eicode/internal/config"
	"eicode/internal/tool"
)

// State server 的连接状态。
type State int

const (
	StateConnecting State = iota // 连接中:握手/发现 + 列工具
	StateReady                   // 可用
	StateNeedLogin               // http server 返回 401,等待 /mcp login
	StateFailed                  // 启动失败或连接断开(Err 带原因)
	StateDisabled                // 配置 enabled: false
)

func (s State) String() string {
	switch s {
	case StateConnecting:
		return "连接中"
	case StateReady:
		return "正常"
	case StateNeedLogin:
		return "需要登录"
	case StateFailed:
		return "失败"
	case StateDisabled:
		return "已禁用"
	}
	return "未知"
}

// Status 一个 server 的当前状态(/mcp 展示用)。
type Status struct {
	Name     string
	State    State
	Exposure string
	Tools    int
	Err      string
}

// Result 一次工具调用的结果:文本(图片以带路径的占位行表示)与图片本体。
type Result struct {
	Text    string
	Images  []tool.Image
	IsError bool
}

// 错误分类。
var (
	// ErrLoginRequired http server 返回 401 且尚未登录:需要 /mcp login <server>。
	ErrLoginRequired = errors.New("MCP server 需要 OAuth 登录")
	// ErrUnknownServer 配置里没有这个 server。
	ErrUnknownServer = errors.New("未配置的 MCP server")
	// ErrDisabled server 已被 enabled: false 关闭。
	ErrDisabled = errors.New("MCP server 已禁用")
)

// Spec 一个 server 的已解析声明(配置经校验与 ${VAR} 展开后的结果)。
type Spec struct {
	Name           string
	Enabled        bool
	Type           string
	Command        string
	Args           []string
	Env            map[string]string
	URL            string
	Headers        map[string]string
	Description    string
	Exposure       string
	AutoApprove    bool
	StartupTimeout time.Duration
	Timeout        time.Duration
}

// SpecsFromConfig 取出全部 server(含未启用的,供 /mcp 展示),按名称排序(顺序确定)。
func SpecsFromConfig(cfg *config.Config) []Spec { return SpecsOf(&cfg.MCP) }

// SpecsOf 把一组声明转成 Spec,按名称排序(顺序确定)。
func SpecsOf(m *config.MCP) []Spec {
	out := make([]Spec, 0, len(m.Servers))
	for _, name := range m.ServerNames() {
		s := m.Servers[name]
		out = append(out, Spec{
			Name: name, Enabled: s.IsEnabled(), Type: s.Type, Command: s.Command, Args: s.Args, Env: s.Env,
			URL: s.URL, Headers: s.Headers, Description: s.Description,
			Exposure: s.Exposure, AutoApprove: s.AutoApprove,
			StartupTimeout: s.StartupTimeoutOr(), Timeout: s.TimeoutOr(),
		})
	}
	return out
}

// UsesOAuth 是否走 OAuth:仅 http 且未显式配置 Authorization 头。
func (s Spec) UsesOAuth() bool {
	if s.Type != config.MCPHTTP || !s.Enabled {
		return false
	}
	for k := range s.Headers {
		if strings.EqualFold(k, "Authorization") {
			return false
		}
	}
	return true
}

// ToolInfo 工具目录里的一项:来自 server 的 tools/list。
type ToolInfo struct {
	Name        string // server 侧原名
	Title       string
	Description string
	InputSchema json.RawMessage
	ReadOnly    bool // annotations.readOnlyHint(服务端自报的提示,不可信)
	Destructive bool // annotations.destructiveHint(缺省 true)
}

// ServerInfo 一个已连接 server 的信息。
type ServerInfo struct {
	Name         string // 配置里的名字
	ServerName   string // server 自报的名称
	Version      string
	Description  string // 配置 description
	Instructions string // server 自我介绍(initialize / server/discover 应答)
	Exposure     string
	AutoApprove  bool
	Tools        []ToolInfo
}

// Summary 一行简介:配置 description 的首行,否则 instructions 的首行。
func (s *ServerInfo) Summary() string {
	return firstLine(s.Description, s.Instructions)
}

// Tool 工具目录里按 server 侧原名查找。
func (s *ServerInfo) Tool(name string) (ToolInfo, bool) {
	for _, t := range s.Tools {
		if t.Name == name {
			return t, true
		}
	}
	return ToolInfo{}, false
}

const maxToolName = 64 // OpenAI chat completions 的工具名长度上限

// ToolName 远端工具在 eicode 里的名字:mcp__<server>__<tool>。
// 超过 64 字符时截断工具部分并追加稳定哈希后缀,保证不同工具不重名。
func ToolName(server, tool string) string {
	prefix := "mcp__" + Identifier(server) + "__"
	if name := prefix + tool; len(name) <= maxToolName {
		return name
	}
	sum := sha256.Sum256([]byte(tool))
	suffix := "_" + hex.EncodeToString(sum[:3])
	keep := maxToolName - len(prefix) - len(suffix)
	if keep < 1 {
		keep = 1
	}
	if keep > len(tool) {
		keep = len(tool)
	}
	return prefix + tool[:keep] + suffix
}

// Identifier 把名字转成合法的 JS 标识符:非 [A-Za-z0-9_] 的字符换成 _。
func Identifier(name string) string {
	out := []byte(name)
	for i, c := range out {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_':
		default:
			out[i] = '_'
		}
	}
	return string(out)
}

func firstLine(a, b string) string {
	for _, s := range []string{a, b} {
		if s != "" {
			if i := strings.IndexByte(s, '\n'); i >= 0 {
				s = s[:i]
			}
			return strings.TrimSpace(s)
		}
	}
	return ""
}
