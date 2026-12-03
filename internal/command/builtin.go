package command

import "strings"

// Actions connects the built-in definitions to the host's existing operations.
// The host owns session state and the permission engine's mode parser.
type Actions struct {
	NewSession        func()
	Resume            func(string)
	Rename            func(string)
	Compact           func(string)
	EnterPlan         func()
	ExitPlan          func()
	ValidMode         func(string) bool
	SetMode           func(string)
	PermissionsReport func() string
	StatusReport      func() string
	HooksReport       func() string
	Trust             func()
	Skip              func()
	Memory            func()
	MCPReport         func() string
	MCPLogin          func(string)
	MCPLogout         func(string)
	WorktreeList      func() string
	WorktreeEnter     func(string)
	WorktreeExit      func()
	WorktreeRemove    func(string)
	WorktreePrune     func()
	Exit              func()
}

// Builtins builds the registry for one host. Metadata, validation and discovery
// rules are shared by every host using these definitions.
func Builtins(a Actions) *Registry {
	r := NewRegistry()
	r.MustRegister(HelpCommand())
	r.MustRegister(Spec{Name: "new", Aliases: []string{"clear"}, Mode: UI,
		Desc: "开启空会话(旧会话保留,可用 /resume 恢复)", Status: "/new 新会话",
		Validate: noArgs, Run: action(a.NewSession)})
	r.MustRegister(Spec{Name: "resume", Mode: UI,
		Desc: "列出历史会话,或按序号/ID 前缀切换", Usage: "/resume [序号|ID]", Args: "序号或会话 ID 前缀",
		Validate: optionalSingleArg, Run: textAction(a.Resume)})
	r.MustRegister(Spec{Name: "rename", Mode: UI,
		Desc: "修改当前会话标题", Usage: "/rename <标题>", Args: "新标题",
		Validate: func(args string) (any, error) {
			if args == "" {
				return nil, ErrInvalidArgs
			}
			return args, nil
		}, Run: textAction(a.Rename)})
	r.MustRegister(Spec{Name: "compact", Mode: UI,
		Desc: "手动压缩上下文,可指定摘要重点", Usage: "/compact [压缩说明]", Args: "可选:本次摘要优先保留的内容",
		Run: textAction(a.Compact)})
	r.MustRegister(Spec{Name: "plan", Mode: UI,
		Desc: "进入 Plan 档(只读探索,/build 退出)", Validate: noArgs, Run: action(a.EnterPlan)})
	r.MustRegister(Spec{Name: "build", Mode: UI,
		Desc: "退出 Plan 回到 default 档,实施需另行发送指令", Validate: noArgs, Run: action(a.ExitPlan)})
	r.MustRegister(Spec{Name: "mode", Mode: UI,
		Desc: "切换权限档位", Usage: "/mode <plan|default|strict|yolo>", Args: "plan | default | strict | yolo",
		Validate: func(args string) (any, error) {
			if !a.ValidMode(args) {
				return nil, ErrInvalidArgs
			}
			return args, nil
		}, Run: textAction(a.SetMode)})
	r.MustRegister(Spec{Name: "permissions", Aliases: []string{"perm"}, Mode: Local,
		Desc: "查看当前权限档位、项目信任与三层规则来源", Validate: noArgs,
		Run: report(a.PermissionsReport, "权限概览见上方 · /mode 切档 · /trust 信任")})
	r.MustRegister(Spec{Name: "hooks", Mode: Local,
		Desc: "查看 hook 规则的两层文件、生效规则数与最近一次加载错误", Validate: noArgs,
		Run: report(a.HooksReport, "hook 规则见上方 · 修改文件后重启或 /trust 重载")})
	r.MustRegister(Spec{Name: "status", Mode: Local,
		Desc: "查看会话、档位、上下文估算、用量与 MCP/记忆概览", Validate: noArgs,
		Run: report(a.StatusReport, "状态概览见上方")})
	r.MustRegister(Spec{Name: "trust", Mode: UI,
		Desc: "信任当前项目,启用项目级权限配置、AGENTS.md、MCP 声明与记忆", Validate: noArgs, Run: action(a.Trust)})
	r.MustRegister(Spec{Name: "skip", Mode: UI, Hidden: true,
		Desc: "本次跳过项目信任提示(下次启动再问)", Validate: noArgs, Run: action(a.Skip)})
	r.MustRegister(Spec{Name: "memory", Mode: UI,
		Desc: "查看、开关或清空自动记忆", Args: "随后按 o 开启 / f 关闭 / c u a 清空 / Esc 取消",
		Validate: noArgs, Run: action(a.Memory)})
	r.MustRegister(Spec{Name: "mcp", Mode: UI,
		Desc: "查看 MCP server 状态,或登录/退出 OAuth", Usage: "/mcp [login|logout <server>]", Args: "可省略,login/logout 需跟 server 名",
		Validate: parseMCP, Run: func(env Env, v any) {
			args := v.(mcpArgs)
			switch args.verb {
			case "login":
				a.MCPLogin(args.server)
			case "logout":
				a.MCPLogout(args.server)
			default:
				env.Notice(a.MCPReport())
				env.Status("MCP 状态见上方 · /mcp login|logout <server>")
			}
		}})
	r.MustRegister(Spec{Name: "worktree", Aliases: []string{"wt"}, Mode: UI,
		Desc: "管理隔离的 Git Worktree 工作区（列出/进入/退出/删除/清理）",
		Usage: "/worktree [list|enter [名称]|exit|remove <名称>|prune]",
		Args:  "list | enter [名称] | exit | remove <名称> | prune",
		Validate: parseWorktree, Run: func(env Env, v any) {
			args := v.(worktreeArgs)
			switch args.verb {
			case "enter":
				if a.WorktreeEnter != nil {
					a.WorktreeEnter(args.name)
				}
			case "exit":
				if a.WorktreeExit != nil {
					a.WorktreeExit()
				}
			case "remove":
				if a.WorktreeRemove != nil {
					a.WorktreeRemove(args.name)
				}
			case "prune":
				if a.WorktreePrune != nil {
					a.WorktreePrune()
				}
			default:
				if a.WorktreeList != nil {
					env.Notice(a.WorktreeList())
					env.Status("Worktree 列表见上方 · /wt enter [名称] · /wt exit · /wt remove <名称>")
				}
			}
		}})
	r.MustRegister(Spec{Name: "exit", Aliases: []string{"quit"}, Mode: UI,
		Desc: "退出 EiCode", Validate: noArgs, Run: action(a.Exit)})
	return r
}

func noArgs(args string) (any, error) {
	if args != "" {
		return nil, ErrInvalidArgs
	}
	return nil, nil
}

func optionalSingleArg(args string) (any, error) {
	if _, rest := splitName(args); rest != "" {
		return nil, ErrInvalidArgs
	}
	return args, nil
}

func action(fn func()) func(Env, any) {
	return func(Env, any) { fn() }
}

func textAction(fn func(string)) func(Env, any) {
	return func(_ Env, v any) { fn(v.(string)) }
}

func report(fn func() string, status string) func(Env, any) {
	return func(env Env, _ any) {
		env.Notice(fn())
		env.Status(status)
	}
}

type mcpArgs struct{ verb, server string }

func parseMCP(args string) (any, error) {
	fields := strings.Fields(args)
	if len(fields) == 0 {
		return mcpArgs{}, nil
	}
	if len(fields) == 2 && (fields[0] == "login" || fields[0] == "logout") {
		return mcpArgs{verb: fields[0], server: fields[1]}, nil
	}
	return nil, ErrInvalidArgs
}

type worktreeArgs struct{ verb, name string }

func parseWorktree(args string) (any, error) {
	fields := strings.Fields(args)
	if len(fields) == 0 {
		return worktreeArgs{verb: "list"}, nil
	}
	switch fields[0] {
	case "list", "exit", "prune":
		if len(fields) == 1 {
			return worktreeArgs{verb: fields[0]}, nil
		}
	case "enter":
		if len(fields) == 1 {
			return worktreeArgs{verb: "enter"}, nil
		}
		if len(fields) == 2 {
			return worktreeArgs{verb: "enter", name: fields[1]}, nil
		}
	case "remove":
		if len(fields) == 2 {
			return worktreeArgs{verb: "remove", name: fields[1]}, nil
		}
	}
	return nil, ErrInvalidArgs
}
