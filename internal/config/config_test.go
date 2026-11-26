package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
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

const mcpBase = `
provider: anthropic
model: m
base_url: https://api.anthropic.com
api_key: sk-test
`

func TestMCPLoadAndDefaults(t *testing.T) {
	cfg, err := Load(writeCfg(t, mcpBase+`
mcp:
  servers:
    grafana:
      type: stdio
      command: npx
      args: ["-y", "mcp-grafana"]
      env: { TOKEN: "abc" }
    context7:
      type: http
      url: https://mcp.context7.com/mcp
      headers: { Authorization: "Bearer x" }
      exposure: direct
      startup_timeout: 45s
      timeout: 2m
    off:
      type: stdio
      command: some-mcp
      enabled: false
`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.MCP.ServerNames(); len(got) != 3 || got[0] != "context7" || got[1] != "grafana" || got[2] != "off" {
		t.Fatalf("server 名应按字母序: %v", got)
	}
	g := cfg.MCP.Servers["grafana"]
	if g.Type != MCPStdio || g.Command != "npx" || len(g.Args) != 2 || g.Env["TOKEN"] != "abc" {
		t.Fatalf("grafana 解析不符: %+v", g)
	}
	if !g.IsEnabled() || g.Exposure != "" || g.StartupTimeoutOr() != DefaultMCPStartupTimeout || g.TimeoutOr() != DefaultMCPTimeout {
		t.Fatalf("缺省值不符: enabled=%v exposure=%q startup=%v timeout=%v", g.IsEnabled(), g.Exposure, g.StartupTimeoutOr(), g.TimeoutOr())
	}
	c := cfg.MCP.Servers["context7"]
	if c.Type != MCPHTTP || c.URL != "https://mcp.context7.com/mcp" || c.Headers["Authorization"] != "Bearer x" {
		t.Fatalf("context7 解析不符: %+v", c)
	}
	if c.Exposure != ExposureDirect || c.StartupTimeoutOr() != 45*time.Second || c.TimeoutOr() != 2*time.Minute {
		t.Fatalf("context7 可选项不符: %+v", c)
	}
	if cfg.MCP.Servers["off"].IsEnabled() {
		t.Fatal("enabled: false 应为未启用")
	}
}

func TestMCPEnvExpansion(t *testing.T) {
	t.Setenv("EICODE_TEST_TOKEN", "s3cret")
	cfg, err := Load(writeCfg(t, mcpBase+`
mcp:
  servers:
    svc:
      type: http
      url: https://example.com/mcp
      headers: { Authorization: "Bearer ${EICODE_TEST_TOKEN}" }
      env: { A: "${EICODE_TEST_TOKEN}-x" }
`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	s := cfg.MCP.Servers["svc"]
	if s.Headers["Authorization"] != "Bearer s3cret" || s.Env["A"] != "s3cret-x" {
		t.Fatalf("${VAR} 未展开: %+v", s)
	}

	_, err = Load(writeCfg(t, mcpBase+`
mcp:
  servers:
    svc:
      type: http
      url: https://example.com/mcp
      headers: { Authorization: "Bearer ${EICODE_TEST_MISSING_VAR}" }
`))
	if err == nil || !contains(err.Error(), "EICODE_TEST_MISSING_VAR") || !contains(err.Error(), "mcp.servers.svc.headers.Authorization") {
		t.Fatalf("未定义变量应报错并指明字段: %v", err)
	}
}

func TestMCPValidateErrors(t *testing.T) {
	cases := []struct {
		name, servers, want string
	}{
		{"no type", "a: {command: x}", "type"},
		{"bad type", "a: {type: tcp, url: http://x}", "type"},
		{"stdio no command", "a: {type: stdio}", "command"},
		{"stdio with url", "a: {type: stdio, command: x, url: http://x}", "不能同时"},
		{"http no url", "a: {type: http}", "url"},
		{"http bad url", "a: {type: http, url: ftp://x}", "url"},
		{"http with command", "a: {type: http, url: http://x, command: y}", "不能同时"},
		{"stdio with headers", "a: {type: stdio, command: x, headers: {a: b}}", "headers"},
		{"bad exposure", "a: {type: stdio, command: x, exposure: inline}", "exposure"},
		{"bad name", "my server: {type: stdio, command: x}", "名称"},
		{"bad timeout", "a: {type: stdio, command: x, timeout: 5}", "时长"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Load(writeCfg(t, mcpBase+"mcp:\n  servers:\n    "+c.servers+"\n"))
			if err == nil {
				t.Fatalf("应报错")
			}
			if !contains(err.Error(), c.want) || !contains(err.Error(), "mcp.servers.") {
				t.Fatalf("错误信息应含 %q 与字段路径: %v", c.want, err)
			}
		})
	}
}

func TestLoadMCPServersAndMerge(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.yaml")
	if m, err := LoadMCPServers(path); err != nil || m != nil {
		t.Fatalf("文件不存在应返回 (nil, nil): %v %v", m, err)
	}
	t.Setenv("EICODE_TEST_PROJ", "tok")
	if err := os.WriteFile(path, []byte("mcp:\n  servers:\n    docs:\n      type: http\n      url: https://docs.example.com/mcp\n      headers: { Authorization: \"Bearer ${EICODE_TEST_PROJ}\" }\n    bad:\n      type: stdio\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadMCPServers(path); err == nil || !contains(err.Error(), path) || !contains(err.Error(), "mcp.servers.bad: stdio 类型必须配置 command") {
		t.Fatalf("校验错误应带文件路径与字段: %v", err)
	}
	if err := os.WriteFile(path, []byte("mcp:\n  servers:\n    docs:\n      type: http\n      url: https://docs.example.com/mcp\n      headers: { Authorization: \"Bearer ${EICODE_TEST_PROJ}\" }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	proj, err := LoadMCPServers(path)
	if err != nil || len(proj.Servers) != 1 || proj.Servers["docs"].Headers["Authorization"] != "Bearer tok" {
		t.Fatalf("读取项目级声明: %+v %v", proj, err)
	}
	user := &MCP{Servers: map[string]*MCPServer{
		"docs":  {Type: MCPStdio, Command: "user-docs"},
		"other": {Type: MCPStdio, Command: "x"},
	}}
	merged := MergeMCP(user, proj)
	if len(merged.Servers) != 2 || merged.Servers["docs"].Type != MCPHTTP || merged.Servers["other"].Command != "x" {
		t.Fatalf("项目级应整项覆盖同名项: %+v", merged.Servers)
	}
	if user.Servers["docs"].Type != MCPStdio {
		t.Fatal("合并不应修改原声明")
	}
}
