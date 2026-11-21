package config

import (
	"os"
	"path/filepath"
	"testing"
)

func writeCfg(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadOK(t *testing.T) {
	p := writeCfg(t, `
provider: anthropic
model: claude-sonnet-4-20250514
base_url: https://api.anthropic.com/
api_key: sk-test
thinking:
  enabled: true
  budget_tokens: 4096
log:
  dev: debug
`)
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Provider != ProviderAnthropic || cfg.Model != "claude-sonnet-4-20250514" {
		t.Fatalf("字段不符: %+v", cfg)
	}
	if cfg.BaseURL != "https://api.anthropic.com" {
		t.Fatalf("base_url 尾斜杠未去除: %q", cfg.BaseURL)
	}
	if !cfg.Thinking.Enabled || cfg.Thinking.BudgetTokens != 4096 {
		t.Fatalf("thinking 不符: %+v", cfg.Thinking)
	}
	if cfg.Log.Dev != DevDebug {
		t.Fatalf("log.dev 不符: %q", cfg.Log.Dev)
	}
}

func TestLoadDefaults(t *testing.T) {
	p := writeCfg(t, `
provider: openai
model: gpt-4o
base_url: https://api.openai.com/v1
api_key: sk-x
`)
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Log.Dev != DevInfo {
		t.Fatalf("log.dev 缺省应为 info: %q", cfg.Log.Dev)
	}
}

func TestEnvKeyOverride(t *testing.T) {
	p := writeCfg(t, `
provider: openai
model: gpt-4o
base_url: https://api.openai.com/v1
api_key: from-file
`)
	t.Setenv("EICODE_API_KEY", "from-env")
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.APIKey != "from-env" {
		t.Fatalf("环境变量未覆盖 api_key: %q", cfg.APIKey)
	}
}

func TestValidateErrors(t *testing.T) {
	cases := []struct {
		name, yaml string
		want       string
	}{
		{"bad provider", "provider: foo\nmodel: m\nbase_url: http://x\napi_key: k\n", "provider"},
		{"no model", "provider: openai\nbase_url: http://x\napi_key: k\n", "model"},
		{"no base_url", "provider: openai\nmodel: m\napi_key: k\n", "base_url"},
		{"no api_key", "provider: openai\nmodel: m\nbase_url: http://x\n", "api_key"},
		{"bad log level", "provider: openai\nmodel: m\nbase_url: http://x\napi_key: k\nlog:\n  dev: verbose\n", "log.dev"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Load(writeCfg(t, c.yaml))
			if err == nil {
				t.Fatalf("应报错")
			}
			if !contains(err.Error(), c.want) {
				t.Fatalf("错误信息应含 %q: %v", c.want, err)
			}
		})
	}
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})())
}

func TestMaxModelCalls(t *testing.T) {
	base := `
provider: anthropic
model: m
base_url: https://api.anthropic.com
api_key: sk-test
`
	cfg, err := Load(writeCfg(t, base))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxModelCalls != DefaultMaxModelCalls {
		t.Fatalf("缺省应为 %d: %d", DefaultMaxModelCalls, cfg.MaxModelCalls)
	}
	cfg, err = Load(writeCfg(t, base+"max_model_calls: 7\n"))
	if err != nil || cfg.MaxModelCalls != 7 {
		t.Fatalf("显式配置: %+v err=%v", cfg, err)
	}
	if _, err = Load(writeCfg(t, base+"max_model_calls: -1\n")); err == nil {
		t.Fatal("负数应报错")
	}
}
