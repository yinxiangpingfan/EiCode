// Package config 加载并校验 EiCode 的 YAML 配置。
// 字段与校验规则的权威定义见 architecture.md「配置」一节。
package config

import (
	"fmt"
	"os"
	"path/filepath"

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

type Config struct {
	Provider string   `yaml:"provider"`
	Model    string   `yaml:"model"`
	BaseURL  string   `yaml:"base_url"`
	APIKey   string   `yaml:"api_key"`
	Thinking Thinking `yaml:"thinking"`
	Log      Log      `yaml:"log"`

	// MaxModelCalls 每次用户请求的模型调用上限(正整数;缺省 100)。
	MaxModelCalls int `yaml:"max_model_calls"`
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
	return nil
}

// normalizeBaseURL 去掉尾部斜杠,便于适配器直接拼接路径。
func normalizeBaseURL(u string) string {
	for len(u) > 0 && u[len(u)-1] == '/' {
		u = u[:len(u)-1]
	}
	return u
}
