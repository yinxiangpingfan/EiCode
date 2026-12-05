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
	"eicode/internal/logx"
	"eicode/internal/perm"
)

// cmdEnv adapts the command dispatcher to the TUI.
type cmdEnv struct{ c *ChatApp }

func (e cmdEnv) Notice(text string)          { e.c.notice(text) }
func (e cmdEnv) Status(s string)             { e.c.setStatus(s) }
func (e cmdEnv) Submit(text string)          { e.c.sendUser(text) }
func (e cmdEnv) Commands() *command.Registry { return e.c.cmds }

func (c *ChatApp) commandActions() command.Actions {
	return command.Actions{
		NewSession: c.newSession, Resume: c.resumeCommand, Rename: c.renameCommand, Compact: c.compactNow,
		EnterPlan: c.enterPlan, ExitPlan: c.exitPlan, SetMode: c.modeCommand,
		ValidMode:         func(s string) bool { _, ok := perm.ParseMode(s); return ok },
		PermissionsReport: c.permissionsReport, StatusReport: c.statusReport, HooksReport: c.hooksReport,
		Trust: c.trustProject, Skip: c.skipTrustPrompt, Memory: c.memoryPrompt,
		MCPReport: c.mcpReport, MCPLogin: c.mcpLogin, MCPLogout: c.mcpLogout,
		WorktreeList: c.worktreeListReport, WorktreeEnter: c.worktreeEnterCommand,
		WorktreeExit: c.worktreeExitCommand, WorktreeRemove: c.worktreeRemoveCommand,
		WorktreePrune: c.worktreePruneCommand, Exit: c.exit,
	}
}

func (c *ChatApp) builtinCommands() *command.Registry {
	reg := command.Builtins(c.commandActions())
	reg.MustRegister(command.Spec{Name: "tasks", Mode: command.UI,
		Desc: "列出、查看或停止子任务", Usage: tasksUsage,
		Run: func(_ command.Env, args any) { c.tasksCommand(args.(string)) },
	})
	return reg
}

func (c *ChatApp) enterPlan() {
	c.setMode(perm.ModePlan, "已进入 Plan(只读探索;/build 退出)")
}

func (c *ChatApp) exitPlan() {
	wasPlan := c.mode == perm.ModePlan
	c.planTurns = 0
	if wasPlan {
		c.setMode(perm.ModeDefault, "已退出 Plan;实施需另行发送指令")
	} else {
		c.setMode(perm.ModeDefault, "已在普通模式")
	}
}

func (c *ChatApp) modeCommand(name string) {
	c.setMode(perm.Mode(name), fmt.Sprintf("权限档位: %s → %s", c.mode, name))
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

// newSession starts a draft without creating an archive or sending to the model.
func (c *ChatApp) newSession() {
	c.dismissWorktreePrompt()
	c.leaveTaskSession()
	reset := func() {
		if err := c.session.NewDraft(c.provider, c.model); err != nil {
			logx.Dev().Info("关闭旧会话文件失败", "err", err.Error())
		}
		c.chat = transcript{follow: true}
		c.resetSessionState()
	}
	if c.wt != nil {
		c.wt.OnNewSession(reset)
	} else {
		reset()
	}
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
	if c.reloadSkills != nil {
		if err := c.reloadSkills(); err != nil {
			c.notice("Skill 重扫失败: " + err.Error())
		}
		c.refreshSkillCommands(false)
	}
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
	c.dismissWorktreePrompt()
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
	trust := "未信任(/trust 信任)"
	if c.engine.Trusted() {
		trust = "已信任"
	}
	fmt.Fprintf(&b, "项目信任: %s\n规则来源(local > project > user;deny 全扫,ask/allow 取首个命中层):\n", trust)
	for _, l := range c.engine.Summaries() {
		state := "已加载"
		switch {
		case l.Loaded:
			if !l.Exists {
				state = "已加载(文件已移除,重载前仍生效)"
			}
		case l.Ignored:
			state = "未载入(文件存在,项目未信任而被忽略)"
		case !l.Exists:
			state = "未载入(文件不存在)"
		default:
			state = "未载入(文件未被上次加载接受或之后新增)"
		}
		fmt.Fprintf(&b, "  - %-7s %2d 条规则 · %s · %s\n", l.Name, l.Rules, state, l.Path)
	}
	b.WriteString("变更:/mode 切档 · /trust 信任 · 审批卡片上的「始终允许」写入 local 层")
	return b.String()
}

// statusReport /status 的报告文本:会话与运行概览,用量口径与状态行一致(输入已含缓存读写)。
func (c *ChatApp) statusReport() string {
	var b strings.Builder
	fmt.Fprintf(&b, "会话: %s · %s · %s\n", c.provider, c.model, shortID(c.session.ID))
	fmt.Fprintf(&b, "目录: %s\n", c.session.Cwd)
	if c.wt != nil {
		if mainRepo := c.wt.MainRepo(); mainRepo != "" {
			fmt.Fprintf(&b, "主仓库: %s\n", mainRepo)
		}
		if act := c.wt.Active(); act != nil {
			fmt.Fprintf(&b, "Worktree: %s (分支 %s) · %s\n", act.Name, act.Branch, act.Path)
		} else {
			b.WriteString("Worktree: 未激活（主仓库）\n")
		}
	}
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
			withCommas(uint64(est)), withCommas(uint64(lim.ContextWindow)), pct, withCommas(uint64(lim.Threshold())))
	} else {
		b.WriteString("上下文: 压缩未启用,暂无估算\n")
	}
	t := c.totals
	fmt.Fprintf(&b, "用量(本次打开累计): ↑%s(缓存读 %s/写 %s) ↓%s token\n",
		withCommas(t.InputTokens), withCommas(t.CachedTokens), withCommas(t.CacheWriteTokens), withCommas(t.OutputTokens))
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

func withCommas(n uint64) string {
	s := strconv.FormatUint(n, 10)
	var parts []string
	for len(s) > 3 {
		parts = append([]string{s[len(s)-3:]}, parts...)
		s = s[:len(s)-3]
	}
	return strings.Join(append([]string{s}, parts...), ",")
}
