// Package config 加载并校验 EiCode 的 YAML 配置。
// 字段与校验规则的权威定义见 architecture.md「配置」一节。
package config

import (
	"errors"
	"fmt"
	neturl "net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Provider 类型枚举:三家协议适配器。
const (
	ProviderAnthropic       = "anthropic"
	ProviderOpenAI          = "openai"           // 旧版 Chat Completions
	ProviderOpenAIResponses = "openai-responses" // 新版 Responses API
)

var providerKinds = map[string]bool{
	ProviderAnthropic:       true,
	ProviderOpenAI:          true,
	ProviderOpenAIResponses: true,
}

// DevLogLevel 开发日志级别。
const (
	DevOff   = "off"
	DevInfo  = "info"
	DevDebug = "debug"
)

type Thinking struct {
	Enabled      bool `yaml:"enabled"`
	BudgetTokens uint `yaml:"budget_tokens"`
}

type Log struct {
	Dev string `yaml:"dev"` // off | info | debug,缺省 info
}

// SessionSummary 会话列表的后台语义摘要开关(与自动记忆开关无关)。
type SessionSummary struct {
	Enabled *bool `yaml:"enabled"` // nil = 默认开启
}

// IsEnabled 缺省开启。
func (s SessionSummary) IsEnabled() bool { return s.Enabled == nil || *s.Enabled }

// MCP MCP server 列表(mcp.servers),按名称映射。
type MCP struct {
	Servers map[string]*MCPServer `yaml:"servers"`
}

// MCP server 的传输类型与工具暴露方式。
const (
	MCPStdio = "stdio" // 子进程,stdin/stdout 上换行分隔的 JSON-RPC
	MCPHTTP  = "http"  // Streamable HTTP

	ExposureCodemode = "codemode" // 只能从 codemode 脚本调用(缺省)
	ExposureDirect   = "direct"   // 像普通工具一样直接声明给模型
)

// MCP 超时缺省值。
const (
	DefaultMCPStartupTimeout = 30 * time.Second
	DefaultMCPTimeout        = 120 * time.Second
)

var mcpServerName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// MCPServer 一个 MCP server 的声明。
type MCPServer struct {
	Type        string            `yaml:"type"` // stdio | http(必填)
	Command     string            `yaml:"command"`
	Args        []string          `yaml:"args"`
	Env         map[string]string `yaml:"env"` // 覆盖继承的环境变量
	URL         string            `yaml:"url"`
	Headers     map[string]string `yaml:"headers"` // 仅 http
	Enabled     *bool             `yaml:"enabled"` // nil = true
	Description string            `yaml:"description"`
	Exposure    string            `yaml:"exposure"`     // 空 = codemode
	AutoApprove bool              `yaml:"auto_approve"` // default 档免审批(见权限引擎)

	StartupTimeout Duration `yaml:"startup_timeout"` // 连接 + 列工具
	Timeout        Duration `yaml:"timeout"`         // 单次工具调用
}

// IsEnabled 是否启用(缺省启用)。
func (s *MCPServer) IsEnabled() bool { return s.Enabled == nil || *s.Enabled }

// StartupTimeoutOr 启动超时,未配置用缺省值。
func (s *MCPServer) StartupTimeoutOr() time.Duration {
	return s.StartupTimeout.Or(DefaultMCPStartupTimeout)
}

// TimeoutOr 单次调用超时,未配置用缺省值。
func (s *MCPServer) TimeoutOr() time.Duration {
	return s.Timeout.Or(DefaultMCPTimeout)
}

// Duration YAML 时长字符串(如 30s、1m);空串表示未设置。
// 解析推迟到校验阶段,报错才能带上字段路径。
type Duration string

// Or 返回时长;未设置用缺省值(已通过校验,解析不会失败)。
func (d Duration) Or(def time.Duration) time.Duration {
	if d == "" {
		return def
	}
	v, err := time.ParseDuration(string(d))
	if err != nil {
		return def
	}
	return v
}

type Subagents struct {
	ForegroundTimeout  Duration `yaml:"foreground_timeout"`
	EnableVerification bool     `yaml:"enable_verification"`
	PluginRolesDir     string   `yaml:"plugin_roles_dir"`
}

func (s Subagents) ForegroundTimeoutOr() time.Duration {
	return s.ForegroundTimeout.Or(120 * time.Second)
}

type Config struct {
	Provider string   `yaml:"provider"`
	Model    string   `yaml:"model"`
	BaseURL  string   `yaml:"base_url"`
	APIKey   string   `yaml:"api_key"`
	Thinking Thinking `yaml:"thinking"`
	Log      Log      `yaml:"log"`

	// SessionSummary 后台会话摘要(默认开启;关闭后列表只用本地标题与摘录)。
	SessionSummary SessionSummary `yaml:"session_summary"`
	Subagents      Subagents      `yaml:"subagents"`

	// MaxModelCalls 每次用户请求的模型调用上限(正整数;缺省 100)。
	MaxModelCalls int `yaml:"max_model_calls"`

	// ContextWindow / MaxOutputTokens 覆写模型的上下文窗口与最大输出(0 = 查内置表,未知默认 200k/32k)。
	ContextWindow   int `yaml:"context_window"`
	MaxOutputTokens int `yaml:"max_output_tokens"`

	// MCP 外部 MCP server 列表(可为空)。
	MCP MCP `yaml:"mcp"`
}

// DefaultMaxModelCalls max_model_calls 缺省值。
const DefaultMaxModelCalls = 100

// DefaultPath 返回默认配置路径 ~/.eicode/config.yaml。
func DefaultPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("无法确定用户主目录: %w", err)
	}
	return filepath.Join(home, ".eicode", "config.yaml"), nil
}

// Load 读取 path 指向的 YAML 配置;EICODE_API_KEY 环境变量优先于文件中的 api_key。
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取配置失败 %s: %w", path, err)
	}
	cfg := &Config{}
	if err := yaml.Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("解析配置失败 %s: %w", path, err)
	}
	if env := os.Getenv("EICODE_API_KEY"); env != "" {
		cfg.APIKey = env
	}
	if cfg.Log.Dev == "" {
		cfg.Log.Dev = DevInfo
	}
	if cfg.MaxModelCalls == 0 {
		cfg.MaxModelCalls = DefaultMaxModelCalls
	}
	if err := expandMCPEnv(&cfg.MCP); err != nil {
		return nil, err
	}
	cfg.BaseURL = normalizeBaseURL(cfg.BaseURL)
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) validate() error {
	if !providerKinds[c.Provider] {
		return fmt.Errorf("provider 必须是 %s|%s|%s 之一,当前为 %q",
			ProviderAnthropic, ProviderOpenAI, ProviderOpenAIResponses, c.Provider)
	}
	if c.Model == "" {
		return fmt.Errorf("model 不能为空")
	}
	if c.BaseURL == "" {
		return fmt.Errorf("base_url 不能为空")
	}
	if c.APIKey == "" {
		return fmt.Errorf("api_key 不能为空(或设置 EICODE_API_KEY)")
	}
	switch c.Log.Dev {
	case DevOff, DevInfo, DevDebug:
	default:
		return fmt.Errorf("log.dev 必须是 off|info|debug,当前为 %q", c.Log.Dev)
	}
	if c.MaxModelCalls < 0 {
		return fmt.Errorf("max_model_calls 必须是正整数,当前为 %d", c.MaxModelCalls)
	}
	if c.ContextWindow < 0 {
		return fmt.Errorf("context_window 必须是正整数(0 = 自动),当前为 %d", c.ContextWindow)
	}
	if c.MaxOutputTokens < 0 {
		return fmt.Errorf("max_output_tokens 必须是正整数(0 = 自动),当前为 %d", c.MaxOutputTokens)
	}
	if d := c.Subagents.ForegroundTimeout; d != "" && d.Or(0) <= 0 {
		return fmt.Errorf("subagents.foreground_timeout 必须是正时长,当前为 %q", d)
	}
	for _, name := range c.MCP.ServerNames() {
		if err := c.MCP.Servers[name].validate(name); err != nil {
			return err
		}
	}
	return nil
}

// LoadMCPServers 读取项目级 mcp.yaml(<项目>/.eicode/mcp.yaml,同样的 mcp.servers 结构):
// ${VAR} 展开与逐项校验;文件不存在返回 (nil, nil)。是否读取由调用方按项目信任决定。
func LoadMCPServers(path string) (*MCP, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取 MCP 配置失败 %s: %w", path, err)
	}
	var cfg Config
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("解析 MCP 配置失败 %s: %w", path, err)
	}
	m := &cfg.MCP
	if err := expandMCPEnv(m); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for _, name := range m.ServerNames() {
		if err := m.Servers[name].validate(name); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	return m, nil
}

// MergeMCP 合并两层声明:同名时 project 整项覆盖 user(不做字段合并),返回新映射。
func MergeMCP(user, project *MCP) *MCP {
	out := &MCP{Servers: map[string]*MCPServer{}}
	for name, s := range user.Servers {
		out.Servers[name] = s
	}
	for name, s := range project.Servers {
		out.Servers[name] = s
	}
	return out
}

// ServerNames 按 ASCII 序返回全部 server 名(确定顺序)。
func (m *MCP) ServerNames() []string {
	names := make([]string, 0, len(m.Servers))
	for name := range m.Servers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// validate 单个 server 的声明校验;name 为配置里的键。
func (s *MCPServer) validate(name string) error {
	where := "mcp.servers." + name
	if !mcpServerName.MatchString(name) {
		return fmt.Errorf("%s: 名称只能含字母、数字、- 和 _", where)
	}
	switch s.Type {
	case MCPStdio:
		if s.Command == "" {
			return fmt.Errorf("%s: stdio 类型必须配置 command", where)
		}
		if s.URL != "" {
			return fmt.Errorf("%s: command 与 url 不能同时配置", where)
		}
		if len(s.Headers) > 0 {
			return fmt.Errorf("%s: headers 仅适用于 http 类型", where)
		}
	case MCPHTTP:
		if s.URL == "" {
			return fmt.Errorf("%s: http 类型必须配置 url", where)
		}
		if s.Command != "" || len(s.Args) > 0 {
			return fmt.Errorf("%s: command 与 url 不能同时配置", where)
		}
		u, err := neturl.Parse(s.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("%s: url 必须是 http(s) 地址,当前为 %q", where, s.URL)
		}
	case "":
		return fmt.Errorf("%s: 必须配置 type(stdio 或 http)", where)
	default:
		return fmt.Errorf("%s: type 必须是 stdio 或 http,当前为 %q", where, s.Type)
	}
	switch s.Exposure {
	case "", ExposureCodemode, ExposureDirect:
	default:
		return fmt.Errorf("%s: exposure 必须是 codemode 或 direct,当前为 %q", where, s.Exposure)
	}
	for field, d := range map[string]Duration{"startup_timeout": s.StartupTimeout, "timeout": s.Timeout} {
		if d == "" {
			continue
		}
		if v, err := time.ParseDuration(string(d)); err != nil || v <= 0 {
			return fmt.Errorf("%s.%s: 时长 %q 无效(应形如 30s、1m)", where, field, d)
		}
	}
	return nil
}

// expandMCPEnv 把 server 声明里的 ${VAR} 从 eicode 的环境展开(密钥不必明文落盘)。
// 未定义的变量报错并指明字段。
func expandMCPEnv(m *MCP) error {
	for _, name := range m.ServerNames() {
		s := m.Servers[name]
		where := "mcp.servers." + name
		var err error
		expand := func(field, in string) string {
			if err != nil {
				return ""
			}
			var out string
			out, err = expandEnvVars(in)
			if err != nil {
				err = fmt.Errorf("%s.%s: %w", where, field, err)
			}
			return out
		}
		s.Command = expand("command", s.Command)
		for i, a := range s.Args {
			s.Args[i] = expand(fmt.Sprintf("args[%d]", i), a)
		}
		s.URL = expand("url", s.URL)
		for k, v := range s.Env {
			s.Env[k] = expand("env."+k, v)
		}
		for k, v := range s.Headers {
			s.Headers[k] = expand("headers."+k, v)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// expandEnvVars 展开 ${VAR};未定义的变量报错。
func expandEnvVars(s string) (string, error) {
	var missing []string
	out := envRef.ReplaceAllStringFunc(s, func(ref string) string {
		name := ref[2 : len(ref)-1]
		if v, ok := os.LookupEnv(name); ok {
			return v
		}
		missing = append(missing, ref)
		return ""
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("环境变量 %s 未定义", strings.Join(missing, "、"))
	}
	return out, nil
}

// normalizeBaseURL 去掉尾部斜杠,便于适配器直接拼接路径。
func normalizeBaseURL(u string) string {
	for len(u) > 0 && u[len(u)-1] == '/' {
		u = u[:len(u)-1]
	}
	return u
}
