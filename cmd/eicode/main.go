// eicode 启动入口:装配 config → logx → provider → tools → agent → session → TUI。
// 依赖方向铁律见 architecture.md:TUI 不依赖具体适配器,由这里按 config 装配。
package main

import (
	"flag"
	"fmt"
	"os"

	"eicode/internal/agent"
	"eicode/internal/config"
	"eicode/internal/llm"
	"eicode/internal/llm/anthropic"
	"eicode/internal/llm/openaichat"
	"eicode/internal/llm/openairesponses"
	"eicode/internal/logx"
	"eicode/internal/store"
	"eicode/internal/tool"
	"eicode/internal/tui"
)

func main() {
	cfgPath := flag.String("config", "", "配置文件路径(默认 ~/.eicode/config.yaml)")
	flag.Parse()

	path := *cfgPath
	if path == "" {
		p, err := config.DefaultPath()
		if err != nil {
			die(err)
		}
		path = p
	}
	cfg, err := config.Load(path)
	if err != nil {
		die(fmt.Errorf("配置无效,请检查 %s: %w", path, err))
	}

	root, err := store.Root()
	if err != nil {
		die(err)
	}
	if err := logx.Init(root, cfg.Log.Dev); err != nil {
		// 降级:日志不可用不阻断,提示一次
		fmt.Fprintf(os.Stderr, "警告: %v(已降级为静默日志)\n", err)
	}
	logx.Usage().Info("启动", "version", store.Version, "provider", cfg.Provider, "model", cfg.Model)

	provider := buildProvider(cfg)
	cwd, err := os.Getwd()
	if err != nil {
		die(err)
	}
	tools, err := tool.Builtin(cwd)
	if err != nil {
		die(err)
	}
	ag := agent.New(provider, tools)
	session, err := store.Open(cwd, provider.Name(), cfg.Model)
	if err != nil {
		// 降级为内存会话,提示一次
		fmt.Fprintf(os.Stderr, "警告: %v\n", err)
	}
	defer session.Close()

	app := tui.New(ag, session, cfg.MaxModelCalls)
	app.LoadHistory()
	if err := app.Run(); err != nil {
		die(err)
	}
	logx.Usage().Info("退出")
}

// buildProvider 按 config.provider 装配具体适配器(唯一发生依赖的地方)。
func buildProvider(cfg *config.Config) llm.Provider {
	switch cfg.Provider {
	case config.ProviderAnthropic:
		return anthropic.New(cfg)
	case config.ProviderOpenAIResponses:
		return openairesponses.New(cfg)
	default:
		return openaichat.New(cfg)
	}
}

func die(err error) {
	fmt.Fprintf(os.Stderr, "eicode: %v\n", err)
	os.Exit(1)
}
