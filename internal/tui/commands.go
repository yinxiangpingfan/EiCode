// commands.go TUI 侧的斜杠命令装配:把 ChatApp 的会话、权限、记忆、MCP、压缩等既有入口
// 登记到 internal/command 注册表。命令实现只经 ChatApp 已持有的控制器与状态动作,
// 不新增与终端框架的耦合;键位、补全与渲染见 completion.go,解析与分发规则见 internal/command。
package tui

import (
	"fmt"
	"strconv"
	"strings"

	"eicode/internal/command"
	"eicode/internal/compact"
	"eicode/internal/envsnap"
	"eicode/internal/logx"
	"eicode/internal/perm"
)

// cmdEnv 把 ChatApp 适配为命令控制接口。
type cmdEnv struct{ c *ChatApp }

func (e cmdEnv) Notice(text string) { e.c.notice(text) }
func (e cmdEnv) Status(s string)    { e.c.setStatus(s) }
func (e cmdEnv) Submit(text string) { e.c.sendUser(text) }
func (e cmdEnv) Commands() *command.Registry {
	return builtin(e.c)
}

// builtin 返回当前 ChatApp 的命令注册表。注册表按 ChatApp 惰性构建一次;
// 命令处理函数经闭包捕获 ChatApp,所以每个 ChatApp 各有一份。
func builtin(c *ChatApp) *command.Registry {
	if c.cmds != nil {
		return c.cmds
	}
	r := command.NewRegistry()
	r.MustRegister(command.HelpCommand())
	r.MustRegister(command.Spec{Name: "new", Aliases: []string{"clear"}, Mode: command.UI,
		Desc: "开启空会话(旧会话保留,可用 /resume 恢复)", Usage: "/new",
		Status: "/new 新会话",
		Run:    func(command.Env, any) { c.newSession() }})
	r.MustRegister(command.Spec{Name: "resume", Mode: command.UI,
		Desc: "列出历史会话,或按序号/ID 前缀切换", Usage: "/resume [序号|ID]", Args: "序号或会话 ID 前缀",
		Run: func(_ command.Env, v any) { c.resumeCommand(v.(string)) }})
	r.MustRegister(command.Spec{Name: "rename", Mode: command.UI,
		Desc: "修改当前会话标题", Usage: "/rename <标题>", Args: "新标题",
		Validate: func(args string) (any, error) {
			if strings.TrimSpace(args) == "" {
				return nil, command.ErrInvalidArgs
			}
			return args, nil
		},
		Run: func(_ command.Env, v any) { c.renameCommand(v.(string)) }})
	r.MustRegister(command.Spec{Name: "compact", Mode: command.UI,
		Desc: "手动压缩上下文;可附一句说明引导摘要重点", Usage: "/compact [压缩说明]", Args: "可选:本次摘要优先保留的内容",
		Run: func(_ command.Env, v any) { c.compactNow(v.(string)) }})
	r.MustRegister(command.Spec{Name: "plan", Mode: command.UI,
		Desc: "进入 Plan 档(只读探索;/build 退出)", Usage: "/plan",
		Run: func(command.Env, any) { c.setMode(perm.ModePlan, "已进入 Plan(只读探索;/build 退出)") }})
	r.MustRegister(command.Spec{Name: "build", Mode: command.UI,
		Desc: "退出 Plan 回到 default 档(实施需另行发送指令)", Usage: "/build",
		Run: func(command.Env, any) {
			was := c.mode == perm.ModePlan
			c.setMode(perm.ModeDefault, "")
			if was {
				c.setStatus("已退出 Plan;实施需另行发送指令")
			} else {
				c.setStatus("已在普通模式")
			}
		}})
	r.MustRegister(command.Spec{Name: "mode", Mode: command.UI,
		Desc: "切换权限档位", Usage: "/mode <plan|default|strict|yolo>", Args: "plan | default | strict | yolo",
		Validate: func(args string) (any, error) {
			f := strings.Fields(args)
			if len(f) != 1 {
				return nil, command.ErrInvalidArgs
			}
			m, ok := perm.ParseMode(f[0])
			if !ok {
				return nil, command.ErrInvalidArgs
			}
			return m, nil
		},
		Run: func(_ command.Env, v any) {
			m := v.(perm.Mode)
			prev := c.mode
			c.setMode(m, fmt.Sprintf("权限档位: %s → %s", prev, m))
		}})
	r.MustRegister(command.Spec{Name: "permissions", Aliases: []string{"perm"}, Mode: command.Local,
		Desc: "查看当前权限档位、项目信任与三层规则来源", Usage: "/permissions",
		Run: func(env command.Env, _ any) {
			env.Notice(c.permissionsReport())
			env.Status("权限概览见上方;/mode 切档,/trust 信任")
		}})
	r.MustRegister(command.Spec{Name: "status", Mode: command.Local,
		Desc: "查看会话、档位、上下文估算、用量与 MCP/记忆概览", Usage: "/status",
		Run: func(env command.Env, _ any) { env.Notice(c.statusReport()); env.Status("状态概览见上方") }})
	r.MustRegister(command.Spec{Name: "trust", Mode: command.UI,
		Desc: "信任当前项目(启用项目级权限配置、AGENTS.md、MCP 声明与记忆)", Usage: "/trust",
		Run: func(command.Env, any) { c.trustProject() }})
	r.MustRegister(command.Spec{Name: "skip", Mode: command.UI, Hidden: true,
		Desc: "本次跳过项目信任提示(下次启动再问)", Usage: "/skip",
		Run: func(command.Env, any) { c.skipTrustPrompt() }})
	r.MustRegister(command.Spec{Name: "memory", Mode: command.UI,
		Desc: "查看/开关/清空自动记忆", Usage: "/memory", Args: "随后按 o 开启 / f 关闭 / c u a 清空 / Esc 取消",
		Run: func(command.Env, any) { c.memoryPrompt() }})
	r.MustRegister(command.Spec{Name: "mcp", Mode: command.UI,
		Desc: "查看 MCP server 状态,或登录/退出 OAuth", Usage: "/mcp [login|logout <server>]", Args: "可省略;login/logout 需跟 server 名",
		Validate: func(args string) (any, error) {
			f := strings.Fields(args)
			switch {
			case len(f) == 0:
				return "", nil
			case len(f) == 2 && (f[0] == "login" || f[0] == "logout"):
				return strings.Join(f, " "), nil
			}
			return nil, command.ErrInvalidArgs
		},
		Run: func(_ command.Env, v any) {
			switch op := v.(string); {
			case op == "":
				c.notice(c.mcpReport())
				c.setStatus("MCP 状态见上方;/mcp login|logout <server>")
			case strings.HasPrefix(op, "login "):
				c.mcpLogin(strings.TrimPrefix(op, "login "))
			default:
				c.mcpLogout(strings.TrimPrefix(op, "logout "))
			}
		}})
	r.MustRegister(command.Spec{Name: "exit", Aliases: []string{"quit"}, Mode: command.UI,
		Desc: "退出 EiCode", Usage: "/exit",
		Run: func(command.Env, any) { c.exit() }})
	c.cmds = r
	return r
}

// ────────────────────────────── 状态动作(命令处理函数的落地) ──────────────────────────────

// setMode 切换权限档位;进入 plan 时 Plan 轮次归零。msg 为空时按档位生成提示。
func (c *ChatApp) setMode(m perm.Mode, msg string) {
	c.mode = m
	if m == perm.ModePlan {
		c.planTurns = 0
	}
	if msg == "" {
		msg = "权限档位: " + string(m)
	}
	c.setStatus(msg)
}

// newSession /new、/clear:开启空会话(旧归档保留),重建环境快照与会话级状态。
func (c *ChatApp) newSession() {
	if err := c.session.NewFile(); err != nil {
		logx.Dev().Info("新建会话失败", "err", err.Error())
	}
	if err := c.session.AppendEnv(envsnap.Gather(c.session.Cwd).Message()); err != nil {
		logx.Dev().Info("环境快照写入失败", "err", err.Error())
	}
	c.chat = transcript{follow: true}
	c.resetSessionState()
	c.setStatus("已开启新会话")
}

// trustProject /trust:写信任标记、重载规则,加载项目级 MCP 声明并通知记忆提取器。
func (c *ChatApp) trustProject() {
	if c.engine == nil {
		c.setStatus("权限引擎未启用")
		return
	}
	if err := c.engine.Trust(); err != nil {
		c.setStatus("信任失败: " + err.Error())
		return
	}
	c.pendingTrust = false
	c.trustProjectMCP()
	if c.trustHook != nil {
		c.trustHook(true)
	}
}

// memoryPrompt /memory:显示报告后等待单键操作。
func (c *ChatApp) memoryPrompt() {
	if c.ctx == nil {
		c.setStatus("上下文来源未装配")
		return
	}
	c.notice(c.ctx.MemoryReport())
	c.pendingMemory = true
	c.confirmClear = ""
	c.setStatus("记忆: o 开启 / f 关闭 / c 清空项目 / u 清空用户 / a 清空全部 / Esc 取消")
}

func (c *ChatApp) exit() {
	if c.app != nil {
		c.app.Stop()
	}
}

// ────────────────────────────── 只读报告 ──────────────────────────────

// permissionsReport /permissions 的报告文本。
func (c *ChatApp) permissionsReport() string {
	var b strings.Builder
	fmt.Fprintf(&b, "权限档位: %s(本次运行,/mode 切换;重启从用户级配置或 default 开始)\n", c.mode)
	if c.engine == nil {
		b.WriteString("项目信任: 权限引擎未启用\n规则来源: 未启用\n")
		return b.String()
	}
	trust := "未信任(项目内两层未加载;/trust 信任)"
	if c.engine.Trusted() {
		trust = "已信任"
	}
	fmt.Fprintf(&b, "项目信任: %s\n规则来源(local > project > user;deny 全扫,ask/allow 取首个命中层):\n", trust)
	for _, l := range c.engine.Summaries() {
		state := "已加载"
		switch {
		case !l.Exists:
			state = "未载入(文件不存在)"
		case l.Present:
			state = "未载入(文件存在,项目未信任而被忽略)"
		}
		fmt.Fprintf(&b, "  - %-7s %2d 条规则 · %s · %s\n", l.Name, l.Rules, state, l.Path)
	}
	b.WriteString("变更:/mode 切档 · /trust 信任 · 审批卡片上的「始终允许」写入 local 层")
	return b.String()
}

// statusReport /status 的报告文本:会话与运行概览,用量口径与状态行一致(输入已含缓存读写)。
func (c *ChatApp) statusReport() string {
	var b strings.Builder
	fmt.Fprintf(&b, "会话: %s · %s · %s\n", c.session.Provider, c.session.Model, shortID(c.session.ID))
	fmt.Fprintf(&b, "目录: %s\n", c.session.Cwd)
	fmt.Fprintf(&b, "权限档位: %s", c.mode)
	if c.engine == nil {
		b.WriteString(" · 信任: 引擎未启用\n")
	} else if c.engine.Trusted() {
		b.WriteString(" · 信任: 已信任\n")
	} else {
		b.WriteString(" · 信任: 未信任\n")
	}
	// 上下文估算:模型视图 + 本地 token 估算;窗口取压缩器配置。
	if c.agent != nil && c.agent.Compactor() != nil {
		hist, _, _ := c.session.ModelHistory()
		est := compact.EstimateHistory(hist)
		lim := c.agent.Compactor().Limits().Normalized()
		pct := 0.0
		if lim.ContextWindow > 0 {
			pct = float64(est) / float64(lim.ContextWindow) * 100
		}
		fmt.Fprintf(&b, "上下文: 约 %s token(本地估算,窗口 %s,%.0f%%) · 自动压缩阈值 %s\n",
			withCommas(est), withCommas(lim.ContextWindow), pct, withCommas(lim.Threshold()))
	} else {
		b.WriteString("上下文: 压缩未启用,暂无估算\n")
	}
	t := c.totals
	fmt.Fprintf(&b, "用量(本次打开累计): ↑%s(缓存读 %s/写 %s) ↓%s token\n",
		withCommas(int(t.InputTokens)), withCommas(int(t.CachedTokens)), withCommas(int(t.CacheWriteTokens)), withCommas(int(t.OutputTokens)))
	// MCP 概览。
	if c.mcp == nil {
		b.WriteString("MCP: 未启用\n")
	} else {
		counts := map[MCPState]int{}
		total := 0
		for _, st := range c.mcp.Statuses() {
			counts[st.State]++
			total++
		}
		fmt.Fprintf(&b, "MCP: %d 个 server", total)
		for _, s := range []MCPState{MCPReady, MCPConnecting, MCPNeedLogin, MCPFailed, MCPDisabled} {
			if counts[s] > 0 {
				fmt.Fprintf(&b, " · %s %d", s, counts[s])
			}
		}
		b.WriteString("(/mcp 查看详情)\n")
	}
	// 记忆概览。
	if c.ctx == nil {
		b.WriteString("记忆: 未装配\n")
	} else {
		on := "关闭"
		if c.ctx.MemoryEnabled() {
			on = "开启"
		}
		fmt.Fprintf(&b, "记忆: 自动记忆%s(/memory 管理)\n", on)
	}
	return b.String()
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func withCommas(n int) string {
	s := strconv.Itoa(n)
	if n < 0 {
		return "-" + withCommas(-n)
	}
	var parts []string
	for len(s) > 3 {
		parts = append([]string{s[len(s)-3:]}, parts...)
		s = s[:len(s)-3]
	}
	return strings.Join(append([]string{s}, parts...), ",")
}
