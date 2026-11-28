package config

import "testing"

// context_window / max_output_tokens:缺省 0(自动),可覆写,负数报错。
func TestContextWindowOverrides(t *testing.T) {
	cfg, err := Load(writeCfg(t, mcpBase))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ContextWindow != 0 || cfg.MaxOutputTokens != 0 {
		t.Fatalf("缺省应为 0(自动): %+v", cfg)
	}
	cfg, err = Load(writeCfg(t, mcpBase+"context_window: 1000000\nmax_output_tokens: 64000\n"))
	if err != nil || cfg.ContextWindow != 1000000 || cfg.MaxOutputTokens != 64000 {
		t.Fatalf("显式配置: %+v err=%v", cfg, err)
	}
	if _, err = Load(writeCfg(t, mcpBase+"context_window: -5\n")); err == nil || !contains(err.Error(), "context_window") {
		t.Fatalf("负数应报错并指明字段: %v", err)
	}
	if _, err = Load(writeCfg(t, mcpBase+"max_output_tokens: -1\n")); err == nil || !contains(err.Error(), "max_output_tokens") {
		t.Fatalf("负数应报错并指明字段: %v", err)
	}
}
