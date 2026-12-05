// eicode 启动入口:装配 config → logx → provider → tools → mcp → agent → session → TUI。
// 依赖方向铁律见 architecture.md:TUI 不依赖具体适配器,由这里按 config 装配。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"eicode/internal/agent"
	"eicode/internal/codemode"
	"eicode/internal/config"
	"eicode/internal/envsnap"
	"eicode/internal/hook"
	"eicode/internal/llm"
	"eicode/internal/llm/anthropic"
	"eicode/internal/llm/openaichat"
	"eicode/internal/llm/openairesponses"
	"eicode/internal/logx"
	"eicode/internal/mcp"
	"eicode/internal/memory"
	"eicode/internal/perm"
	"eicode/internal/skill"
	"eicode/internal/store"
	"eicode/internal/subagent"
	"eicode/internal/tool"
	"eicode/internal/tui"
	"eicode/internal/worktree"
)

func main() {
	opts, err := parseCLIArgs(os.Args[1:])
	if errors.Is(err, flag.ErrHelp) {
		printCLIUsage(os.Stdout)
		os.Exit(0)
	}
	if err != nil {
		die(err)
	}

	path := opts.configPath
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
	logx.Usage().Info("启动", "version", store.Version, "provider", cfg.Provider, "model", cfg.Model,
		"mcp_servers", len(cfg.MCP.Servers))

	provider := buildProvider(cfg)
	cwd, err := os.Getwd()
	if err != nil {
		die(err)
	}
	// 项目标识取 Git 工作树根:从仓库内任意子目录启动,会话目录、信任、指令与项目记忆都一致。
	projectKey := store.ProjectKey(cwd)
	tools, err := tool.Builtin(cwd)
	if err != nil {
		die(err)
	}
	// 超限的工具结果落盘到项目数据目录,并让只读工具能读它(模型按需分页续读)。
	if projDir, err := store.ProjectDir(projectKey); err == nil {
		tools.SetSpillDir(filepath.Join(projDir, "tool-results"))
	}
	engine := buildPermEngine(cwd, projectKey)
	if engine != nil && tools.SpillDir() != "" {
		engine.AddReadOnlyRoot(tools.SpillDir())
	}

	// 初始化 Git Worktree 管理器（非 Git 目录仅在显式传 --worktree 时报错退出，其余正常降级）。
	wtMgr, wtErr := worktree.NewManager(
		context.Background(),
		cwd,
		filepath.Join(root, "worktree.yaml"),
		func() bool { return projectTrusted(engine) },
	)
	if wtErr != nil {
		if opts.worktreeSet {
			die(wtErr)
		}
		wtMgr = nil
	}
	mainRoot := projectKey
	if wtMgr != nil {
		mainRoot = wtMgr.MainRoot()
	}

	// MCP server 在后台异步连接;凭据存 ~/.eicode/mcp-auth.json。退出时先关子进程与会话。
	// 项目级 <项目>/.eicode/mcp.yaml 只在项目已信任时参与(同名整项覆盖用户级);
	// 未信任时留待 /trust 后再加载。
	mcpSpecs := mcp.SpecsFromConfig(cfg)
	if projectTrusted(engine) {
		if pm, err := config.LoadMCPServers(projectMCPPath(projectKey)); err != nil {
			fmt.Fprintf(os.Stderr, "警告: %v(已忽略项目级 MCP 声明)\n", err)
		} else if pm != nil {
			mcpSpecs = mcp.SpecsOf(config.MergeMCP(&cfg.MCP, pm))
		}
	}
	mcpMgr := mcp.New(mcpSpecs, mcp.Options{
		Cwd: cwd, ClientVersion: store.Version, TokenFile: filepath.Join(root, "mcp-auth.json"),
	})
	mcpMgr.OnChange(syncDirectTools(tools, mcpMgr)) // exposure: direct 的工具随目录就绪/变化注册
	mcpMgr.Start()
	defer mcpMgr.Close()
	// codemode:配置了走脚本的 server 才注册,模型写 JS 调它们的工具;目录每次调用现取。
	if hasCodemode(mcpSpecs) {
		if err := tools.Register(codemode.NewTool(codemodeCatalog{mcpMgr})); err != nil {
			die(err)
		}
	}
	if engine != nil {
		engine.SetToolMeta(permToolMeta(mcpMgr))
	}
	ag := agent.New(provider, tools, engine)
	ag.EnableToolExecutor(mcpExecutor(mcpMgr)) // 脚本里的嵌套调用与直接调用走同一条权限路径
	ag.SetMCPSource(codemodeSource{mcpMgr})    // 系统提示词 server 段与变化提醒
	// hook 规则引擎:两层 hooks.yaml,项目级受 /trust 门槛;运行记录经适配器送 TUI。
	hooks := buildHookEngine(cwd, projectKey, engine)
	var hookAdp *hooksAdapter
	if hooks != nil {
		hookAdp = newHooksAdapter(hooks)
	}
	ag.SetHooks(hooks)
	ag.SetRuntime(cwd, cfg.Model)
	// 会话级上下文:AGENTS.md 指令(项目级受 /trust 门槛,用户级始终加载)与记忆索引,
	// 每个请求前现取,紧跟 <env> 之后送入,不进历史、不参与压缩。
	ctxSrc := newContextSource(projectKey, engine)
	ag.SetContextSource(ctxSrc)
	// 自动记忆:按需读取工具(只读、Plan 可用)+ 后台提取器(每 5 轮一次,退出最多等 3 秒)。
	// 项目级记忆只在项目已信任时读写;未信任时不提取也不注入仓库里的记忆。
	if ctxSrc.mem != nil {
		if err := tools.Register(memory.NewTool(ctxSrc.mem, ctxSrc.canReadMemory)); err != nil {
			die(err)
		}
		ctxSrc.extractor = memory.NewExtractor(ctxSrc.mem, provider, cfg.Model, nil)
		ctxSrc.extractor.SetTrusted(projectTrusted(engine))
		ctxSrc.extractor.Start()
		defer ctxSrc.extractor.Drain()
	}
	// 上下文压缩与工具层共用落盘目录。
	ag.EnableCompaction(agent.CompactConfig{
		Model: cfg.Model, ContextWindow: cfg.ContextWindow, MaxOutput: cfg.MaxOutputTokens,
		SpillDir: tools.SpillDir(),
	})

	session, err := openInitialSession(cwd, provider.Name(), cfg.Model, opts)
	if err != nil {
		if opts.resumeSet && opts.resumeID != "" {
			die(err)
		}
		fmt.Fprintf(os.Stderr, "警告: %v\n", err)
	}
	if session == nil {
		die(err)
	}
	defer session.Close()

	// --resume 与 --worktree 组合冲突检查；非 --resume 但显式 --worktree 与旧会话活跃 Worktree 不同时开启新草稿，保护原会话。
	if opts.worktreeSet {
		if aw := session.ActiveWorktree(); aw != nil && (opts.worktreeName == "" || opts.worktreeName != aw.Name) {
			if opts.resumeSet {
				die(fmt.Errorf("恢复的会话 %s 已处于活跃 Worktree %s，请先退出原 Worktree 或省略 --worktree", session.ID[:min(6, len(session.ID))], aw.Name))
			}
			if err := session.NewDraft(provider.Name(), cfg.Model); err != nil {
				die(err)
			}
			_ = session.AppendWorktree(store.WorktreeRecord{Action: "exit", Name: aw.Name, Cleanup: "kept"})
		}
	}

	wtCoord := newWorktreeCoord(wtMgr, mainRoot, cfg.Model, tools, engine, hooks, hookAdp, ctxSrc, ag, session)
	if err := wtCoord.registerWorktreeTools(tools); err != nil {
		die(err)
	}

	// 启动进入 / 恢复 Worktree（先于 env 补齐和 TUI 启动，确保运行时已就位）。
	startupWTNotice, err := resolveStartupWorktree(context.Background(), opts, session, wtCoord)
	if err != nil {
		die(err)
	}

	if err := tools.Register(tool.SkillCommitTool(tools)); err != nil {
		die(err)
	}
	if err := tools.Register(tool.ReviewDiffTool(tools)); err != nil {
		die(err)
	}
	projDir, err := store.ProjectDir(projectKey)
	if err != nil {
		die(err)
	}
	tasks := subagent.New(filepath.Join(projDir, "tasks"), cfg.Subagents.ForegroundTimeoutOr())
	defer tasks.Close()
	ag.SetSubagents(tasks, func(cwd string) map[string]subagent.Role {
		var projectRoles string
		if projectTrusted(engine) {
			projectRoles = filepath.Join(store.ProjectKey(cwd), ".eicode", "agents")
		}
		roles, problems := subagent.LoadRoles(projectRoles, filepath.Join(root, "agents"), cfg.Subagents.PluginRolesDir, cfg.Subagents.EnableVerification)
		for _, problem := range problems {
			logx.Dev().Info("子 Agent 角色未加载", "err", problem.Error())
		}
		return roles
	})
	skills := skill.New(filepath.Join(root, "skills"), func(name string) bool {
		if name == "subagent" {
			return true
		}
		_, ok := tools.Get(name)
		return ok
	}, func(err error) {
		logx.Dev().Info("Skill 未加载", "err", err.Error())
	})
	reloadSkills := func() error {
		var projectDir string
		if projectTrusted(engine) {
			projectDir = filepath.Join(store.ProjectKey(tools.Cwd()), ".eicode", "skills")
		}
		return skills.Scan(projectDir)
	}
	if err := reloadSkills(); err != nil {
		die(err)
	}
	ag.SetSkills(skills)

	// 启动非阻塞后台惰性清理（仅清理满足超时/无锁/干净/无新提交四条件的过期 Worktree）。
	if wtMgr != nil {
		go func() {
			pctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			wtMgr.Prune(pctx)
		}()
	}

	// 已有旧归档缺环境快照时仍按原来的方式补齐。草稿等首次发送再采集和落盘。
	if session.Archive() != "" && (len(session.History) == 0 || session.History[0].Origin != llm.OriginEnv) {
		snap := envsnap.Gather(tools.Cwd())
		if err := session.AppendEnv(snap.Message()); err != nil {
			fmt.Fprintf(os.Stderr, "警告: 环境快照写入失败: %v\n", err)
		}
	}

	app := tui.New(ag, session, engine, cfg.MaxModelCalls)
	app.SetRuntimeModel(provider.Name(), cfg.Model)
	app.SetMCP(mcpAdapter{m: mcpMgr, project: projectMCPPath(projectKey), engine: engine})
	// 未信任但工作树根有 AGENTS.md:启动时提示一次;项目级 MCP 声明的路径也按工作树根。
	app.SetContext(ctxSrc)
	app.SetSkills(skills, reloadSkills)
	wtCoord.beforeWorkspace = func() {
		if active := wtCoord.currentSession(); active != nil {
			tasks.CancelSession(active.ID)
		}
	}
	wtCoord.onWorkspace = func() {
		if err := reloadSkills(); err != nil {
			logx.Dev().Info("切换 Worktree 后重扫 Skill 失败", "err", err.Error())
			app.AddNotice("Skill 重扫失败: " + err.Error())
		}
	}
	if wtMgr != nil {
		app.SetWorktree(wtCoord)
		wtCoord.SetPromptExit(app.PromptWorktreeExit)
	}
	app.SetTrustHook(func(trusted bool) {
		if ctxSrc.extractor != nil {
			ctxSrc.extractor.SetTrusted(trusted)
		}
		if trusted && hookAdp != nil { // 项目级 hook 规则随信任生效;加载失败在转录区提示
			hooks.Reload()
			hookAdp.postHookError(hookAdp.LoadErrors())
		}
	})
	app.SetHooks(hookAdp)
	app.SetSessionHook(func(sessionID, source string) { // hook:session_start(后台,首个请求前等它)
		fireHook(hooks, context.Background(), hook.SessionStart, hook.Context{
			"session_id": sessionID, "source": source, "cwd": tools.Cwd(),
			"mode": string(perm.ModeDefault), "model": cfg.Model, "provider": provider.Name(),
			"project_trusted": projectTrusted(engine),
		})
	})
	// 会话列表/恢复与后台语义摘要(可经 session_summary.enabled 关闭;与自动记忆无关)。
	app.SetSessions(sessionController{cwd: cwd, provider: provider.Name(), model: cfg.Model})
	sum := newSummarizer(provider, cfg.Model, func() bool { return cfg.SessionSummary.IsEnabled() })
	app.SetSummaryHook(sum.Kick)
	if ctxSrc.extractor != nil {
		app.SetTurnObserver(func(sessionID string, seq int, user, assistant string) {
			ctxSrc.extractor.ObserveTurn(memory.Turn{ID: sessionID + "-" + strconv.Itoa(seq), UserText: user, AssistantText: assistant})
		})
	}

	var exitHint string
	app.SetExitHook(func() {
		tasks.Close()
		// hook:app_exit 同步跑,总预算 3 秒(动作缺省 1 秒);TUI 已退出,记录只进日志。
		exctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		fireHook(hooks, exctx, hook.AppExit, hook.Context{
			"cwd": tools.Cwd(), "model": cfg.Model, "provider": provider.Name(), "project_trusted": projectTrusted(engine),
		})
		cancel()
		exitHint = wtCoord.Shutdown(context.Background())
	})
	defer func() {
		// 兜底：若 app.Run 在进入 exitHook 前失败，确保释放或清理活跃 Worktree 锁。
		if hint := wtCoord.Shutdown(context.Background()); hint != "" && exitHint == "" {
			fmt.Fprintln(os.Stderr, hint)
		}
	}()

	app.LoadHistory()
	if startupWTNotice != "" {
		app.AddNotice(startupWTNotice)
	}
	fireHook(hooks, context.Background(), hook.AppStart, hook.Context{ // hook:app_start(后台,首个请求前等它)
		"cwd": tools.Cwd(), "model": cfg.Model, "provider": provider.Name(), "project_trusted": projectTrusted(engine),
	})
	if err := app.Run(); err != nil {
		die(err)
	}
	if exitHint != "" {
		fmt.Fprintln(os.Stderr, exitHint)
	}
	logx.Usage().Info("退出")
}

// buildPermEngine 装配权限引擎(三层规则 + 信任门槛 + 沙箱);
// 构造失败降级为无引擎(agent 直接执行),不阻断启动。
// 信任标记按项目标识(工作树根)落盘,从子目录启动时与仓库根共用。
func buildPermEngine(cwd, projectKey string) *perm.Engine {
	root, err := store.Root()
	if err != nil {
		return nil
	}
	projDir, err := store.ProjectDir(projectKey)
	if err != nil {
		return nil
	}
	// 项目内权限文件也按工作树根找:从子目录启动时与仓库根共用同一套项目级规则。
	projectDir := projectKey
	paths := perm.Paths{
		User:    filepath.Join(root, "permissions.yaml"),
		Project: filepath.Join(projectDir, ".eicode", "permissions.yaml"),
		Local:   filepath.Join(projectDir, ".eicode", "permissions.local.yaml"),
		Trust:   filepath.Join(projDir, "trusted"),
	}
	e, err := perm.New(cwd, paths)
	if err != nil {
		fmt.Fprintf(os.Stderr, "警告: 权限引擎初始化失败(已降级为直接执行): %v\n", err)
		return nil
	}
	return e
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

// mcpAdapter 把 mcp.Manager 适配成 TUI 的 MCPController(TUI 不依赖 mcp 包);
// 同时负责项目级 MCP 声明的信任判定。
type mcpAdapter struct {
	m       *mcp.Manager
	project string       // <项目>/.eicode/mcp.yaml
	engine  *perm.Engine // 项目信任状态来源(可为 nil)
}

func (a mcpAdapter) Statuses() []tui.MCPStatus {
	src := a.m.Statuses()
	out := make([]tui.MCPStatus, 0, len(src))
	for _, st := range src {
		exposure := st.Exposure
		if exposure == "" {
			exposure = config.ExposureCodemode
		}
		out = append(out, tui.MCPStatus{Name: st.Name, State: mcpState(st.State), Exposure: exposure, Tools: st.Tools, Err: st.Err})
	}
	return out
}

func (a mcpAdapter) Updates() <-chan struct{}           { return a.m.Updates() }
func (a mcpAdapter) Ready() func(context.Context) error { return a.m.Ready() }
func (a mcpAdapter) Login(ctx context.Context, name string, showURL func(string)) error {
	return a.m.Login(ctx, name, showURL)
}
func (a mcpAdapter) Logout(name string) error { return a.m.Logout(name) }

func mcpState(s mcp.State) tui.MCPState {
	switch s {
	case mcp.StateReady:
		return tui.MCPReady
	case mcp.StateNeedLogin:
		return tui.MCPNeedLogin
	case mcp.StateFailed:
		return tui.MCPFailed
	case mcp.StateDisabled:
		return tui.MCPDisabled
	}
	return tui.MCPConnecting
}

func die(err error) {
	fmt.Fprintf(os.Stderr, "eicode: %v\n", err)
	os.Exit(1)
}
