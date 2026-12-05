// Package perm 实现 EiCode 的工具权限引擎:档位、三层规则、危险命令集、
// 工作区沙箱与 HITL 审批判定。判定链与设计权威见
// .thinkrail/context/TASK-permission-system.md(定稿 2026-11-22)。
//
// 判定链(Evaluate 单次顺序执行):
//  0. plan 档 bash 前置终局判定(白名单过=受限放行/不过=拒绝;先于危险分级,
//     审批不能解除 Plan 只读)
//  1. 内置危险 deny 集(bash)→ 拒绝(终局,任何档位与规则不可越过)
//     1b. 工作区沙箱(文件类工具)→ 越界拒绝(终局)
//  2. 用户 deny 规则(local → project → user,任何层命中即拒)
//  3. 内置危险单次确认集(bash)→ 询问(仅 [y]/[n])
//  4. 档位闸门 → 基线(plan: write/edit 拒绝终局/只读放行;yolo 放行;
//     strict 非只读询问;default 文件放行、bash 询问;MCP 工具按只读标注分类,
//     codemode 通道工具不拦)
//  5. ask 规则(local → project → user,首个命中层询问)
//     5b. auto_approve 的 MCP server:default 档放行其工具(显式 deny/ask 规则已在前)
//  6. allow 规则(local → project → user,首个命中层放行)
//  7. 未命中 → 采用 4 的基线
package perm

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"eicode/internal/prompts"
	"eicode/internal/tool"
)

// Mode 权限档位。
type Mode string

const (
	ModePlan    Mode = "plan"    // 只读探索(原 Plan 模式语义)
	ModeDefault Mode = "default" // 中档(默认):工作区内文件放行,bash 询问
	ModeStrict  Mode = "strict"  // 严格:一切非只读询问
	ModeYolo    Mode = "yolo"    // 放行:全过(危险 deny 集仍拦)
)

// ParseMode 解析档位名。
func ParseMode(s string) (Mode, bool) {
	switch Mode(s) {
	case ModePlan, ModeDefault, ModeStrict, ModeYolo:
		return Mode(s), true
	}
	return ModeDefault, false
}

// Kind 判定结果类型。
type Kind int

const (
	KindAllow Kind = iota // 放行
	KindDeny              // 拒绝(错误回灌)
	KindAsk               // 询问(挂起等审批)
)

// Options 询问卡片的选项集。
type Options int

const (
	OptionsFull     Options = iota // [y]本次 [a]始终 [n]拒绝
	OptionsOnceOnly                // [y]本次 [n]拒绝
)

// Decision 一次判定的结果与证据。
type Decision struct {
	Kind     Kind
	RuleID   string  // 证据:哪个判定生效(随工具记录展示并落会话 JSONL)
	Reason   string  // 给模型看的解释文案(拒绝/询问原因)
	Options  Options // Kind==Ask 时的卡片选项
	Always   *Rule   // Kind==Ask 且 Options==Full:「始终允许」将写入的提议规则
	PlanBash bool    // Kind==Allow 且 plan 档受限 bash:执行走受限管道
}

// fileTools 受工作区沙箱约束的文件类工具。
var fileTools = map[string]bool{
	"read": true, "write": true, "edit": true, "glob": true, "grep": true,
}

// readOnlyTools 只读内置工具(不改变任何状态);MCP 工具的只读性来自服务端标注,见 ToolMeta。
var readOnlyTools = map[string]bool{
	"read": true, "glob": true, "grep": true, "memory": true, "review_diff": true,
}

// channelTools 通道工具:自身不产生副作用,实际动作在其内部调用处逐次判定;
// plan 档放行,档位基线不询问。
var channelTools = map[string]bool{
	"codemode": true,
}

// ToolMeta 引擎外部登记的工具元信息(MCP 工具由 cmd 从客户端目录注入)。
type ToolMeta struct {
	ReadOnly    bool   // 服务端自报 annotations.readOnlyHint
	Server      string // 所属 MCP server 的配置名
	AutoApprove bool   // 该 server 配置了 auto_approve
}

// Paths 三层规则文件与信任标记的位置。
type Paths struct {
	User    string // ~/.eicode/permissions.yaml
	Project string // <项目根>/.eicode/permissions.yaml
	Local   string // <项目根>/.eicode/permissions.local.yaml
	Trust   string // ~/.eicode/projects/<cwd编码>/trusted(标记文件,存在即信任)
}

// Engine 权限引擎:持有三层规则与沙箱,无状态判定(档位随调用传入)。
type Engine struct {
	cwd string

	mu            sync.RWMutex
	layers        *Layers
	sb            *Sandbox
	readOnlyRoots []string                           // 重载规则后仍保留(applyLayers 重新套用)
	toolMeta      func(name string) (ToolMeta, bool) // 可注入的元信息查询;nil = 只有内置工具
}

// New 构造引擎:加载三层规则(项目内两层受信任门槛约束)并建立沙箱根。
func New(cwd string, p Paths) (*Engine, error) {
	layers, err := LoadLayers(p)
	if err != nil {
		return nil, err
	}
	e := &Engine{cwd: cwd}
	e.applyLayers(layers)
	return e, nil
}

func (e *Engine) applyLayers(l *Layers) {
	extra := l.SandboxRoots(e.cwd)
	e.layers = l
	e.sb = NewSandbox(e.cwd, extra)
	e.sb.AddReadOnlyRoots(e.readOnlyRoots...)
}

// Fork keeps the same permission rules and metadata but binds an independent sandbox to cwd.
func (e *Engine) Fork(cwd string) *Engine {
	if e == nil {
		return nil
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	fork := &Engine{cwd: cwd, toolMeta: e.toolMeta, readOnlyRoots: append([]string(nil), e.readOnlyRoots...)}
	fork.applyLayers(e.layers)
	return fork
}

// AddReadOnlyRoot 给只读工具(read/glob/grep)增加一个可访问的目录(写工具仍受沙箱约束);
// 规则重载后保留。用于工具结果的落盘目录。
func (e *Engine) AddReadOnlyRoot(path string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.readOnlyRoots = append(e.readOnlyRoots, path)
	e.sb.AddReadOnlyRoots(path)
}

// Cwd 返回权限引擎当前的沙箱工作目录。
func (e *Engine) Cwd() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.cwd
}

// Rebind 动态重绑权限引擎的沙箱根目录与项目级规则目录（供 Worktree 切换使用）。
// keepTrust=true 时保持原 Trust 标记路径不变（托管 Worktree 继承主仓库 /trust 授权）；
// 重绑后保留已注册的 readOnlyRoots 并重载三层规则。
func (e *Engine) Rebind(cwd, projectDir string, keepTrust bool) error {
	if projectDir == "" {
		projectDir = cwd
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	p := e.layers.paths
	p.Project = filepath.Join(projectDir, ".eicode", "permissions.yaml")
	p.Local = filepath.Join(projectDir, ".eicode", "permissions.local.yaml")
	if !keepTrust {
		p.Trust = ""
	}
	layers, err := LoadLayers(p)
	if err != nil {
		return err
	}
	e.cwd = cwd
	e.applyLayers(layers)
	return nil
}

// Reload 重新加载三层规则(写入「始终允许」后调用)。
func (e *Engine) Reload() error {
	e.mu.RLock()
	paths := e.layers.paths
	e.mu.RUnlock()
	layers, err := LoadLayers(paths)
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.applyLayers(layers)
	e.mu.Unlock()
	return nil
}

// Mode 权限引擎记录的默认档位(用户级 permissions.yaml 的 mode 字段)。
func (e *Engine) Mode() Mode {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.layers.defaultMode
}

// Trusted 项目是否已信任(信任标记存在):项目内权限文件与 MCP server 声明据此生效。
// 引擎缺失或未配置标记路径时视为未信任。
func (e *Engine) Trusted() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.layers != nil && pathExists(e.layers.paths.Trust)
}

// NeedTrust 报告上次加载时是否有解析成功的项目内权限文件因未信任而被忽略。
func (e *Engine) NeedTrust() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.layers.NeedTrust
}

// LayerSummary 一层规则的加载状态快照(只读,供 /permissions 等界面报告使用)。
type LayerSummary struct {
	Name    string // local | project | user
	Path    string
	Rules   int  // 上次加载后生效的规则条数
	Loaded  bool // 上次加载时解析成功并生效(规则可为空)
	Exists  bool // 文件当前是否存在
	Ignored bool // 现有项目内文件未加载,且当前无信任标记
}

// Summaries 返回三层规则的加载快照(local → project → user)及当前文件存在状态。
func (e *Engine) Summaries() []LayerSummary {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.layers == nil {
		return nil
	}
	l := e.layers
	p := l.paths
	localExists, projectExists := pathExists(p.Local), pathExists(p.Project)
	// 启动后新增的项目文件也受信任门槛约束。已加载的层以引擎快照为准。
	untrusted := !pathExists(p.Trust)
	return []LayerSummary{
		{
			Name: "local", Path: p.Local, Rules: len(l.local), Loaded: l.localLoaded, Exists: localExists,
			Ignored: localExists && untrusted && !l.localLoaded,
		},
		{
			Name: "project", Path: p.Project, Rules: len(l.project), Loaded: l.projectLoaded, Exists: projectExists,
			Ignored: projectExists && untrusted && !l.projectLoaded,
		},
		{Name: "user", Path: p.User, Rules: len(l.user), Loaded: l.userLoaded, Exists: pathExists(p.User)},
	}
}

// Trust 标记信任当前项目并重载(项目内两层自此生效)。
func (e *Engine) Trust() error {
	e.mu.RLock()
	layers := e.layers
	e.mu.RUnlock()
	if err := layers.MarkTrusted(); err != nil {
		return err
	}
	return e.Reload()
}

// WriteAlways 把「始终允许」的提议规则写入本地层并重载。
// 用户按下「始终允许」是显式信任动作:一并落信任标记(项目内两层自此生效)。
func (e *Engine) WriteAlways(r Rule) error {
	e.mu.RLock()
	layers := e.layers
	e.mu.RUnlock()
	if err := layers.AppendAlways(r); err != nil {
		return err
	}
	// 无条件落信任标记:显式审批即信任(幂等;亦覆盖首次写入前文件不存在
	// 导致 NeedTrust 尚为 false、写入后反被门槛拦截的时序)。
	if err := layers.MarkTrusted(); err != nil {
		return err
	}
	return e.Reload()
}

// SetToolMeta 注入工具元信息查询(MCP 工具的只读标注、所属 server、auto_approve);
// 传 nil 清除。变更后立即生效。
func (e *Engine) SetToolMeta(lookup func(name string) (ToolMeta, bool)) {
	e.mu.Lock()
	e.toolMeta = lookup
	e.mu.Unlock()
}

// metaOf 工具元信息;known=false 表示未登记(内置工具或未知工具)。
func (e *Engine) metaOf(name string) (meta ToolMeta, known bool) {
	e.mu.RLock()
	lookup := e.toolMeta
	e.mu.RUnlock()
	if lookup == nil {
		return ToolMeta{}, false
	}
	return lookup(name)
}

// isReadOnly 只读工具:内置只读工具,或服务端标注 readOnlyHint 的 MCP 工具。
// 只读标注是服务端自报的提示,只用于 plan 档分类,不影响 default/strict 的询问基线。
func (e *Engine) isReadOnly(name string) bool {
	if readOnlyTools[name] {
		return true
	}
	meta, known := e.metaOf(name)
	return known && meta.ReadOnly
}

// Evaluate 判定一次工具调用。args 为原始 JSON 参数。
func (e *Engine) Evaluate(mode Mode, toolName string, args json.RawMessage) Decision {
	e.mu.RLock()
	layers, sb := e.layers, e.sb
	e.mu.RUnlock()
	meta, mcpTool := e.metaOf(toolName)

	subj, hasSubj := subject(toolName, args)

	// 0. plan 档 bash:白名单终局(先于危险分级——审批不能解除 Plan 只读)。
	if mode == ModePlan && toolName == "bash" {
		if !hasSubj {
			return Decision{Kind: KindDeny, RuleID: "mode.plan.deny", Reason: prompts.BashEmptyCommand}
		}
		if err := tool.CheckPlanCommand(subj); err != nil {
			return Decision{
				Kind:   KindDeny,
				RuleID: "mode.plan.deny",
				Reason: fmt.Sprintf(prompts.BashPlanInvalidCommand, err, prompts.BashPlanSupported),
			}
		}
		return Decision{Kind: KindAllow, RuleID: "mode.plan.bashWhitelist", PlanBash: true}
	}

	// 1. 内置危险 deny 集(仅 bash):终局,任何档位/规则/记忆不可越过。
	if toolName == "bash" && hasSubj {
		if why := dangerDeny(subj); why != "" {
			return Decision{
				Kind:   KindDeny,
				RuleID: "builtin.danger.deny",
				Reason: prompts.PermDangerDenied(why),
			}
		}
	}

	// 1b. 工作区沙箱(仅文件类工具):越界终局拒绝。
	if fileTools[toolName] && hasSubj {
		if outside, why := sb.Validate(toolName, subj); outside {
			return Decision{
				Kind:   KindDeny,
				RuleID: "sandbox.outside",
				Reason: prompts.PermSandboxOutside(why, sb.Hint()),
			}
		}
	}

	// 2. 用户 deny 规则:local → project → user,任何层命中即拒(终局)。
	if layer, rule := layers.Match(EffectDeny, toolName, args); rule != nil {
		return Decision{
			Kind:   KindDeny,
			RuleID: "rule.deny." + layer,
			Reason: prompts.PermRuleDenied(layer, rule.Pattern),
		}
	}

	// 3. 内置危险单次确认集(仅 bash):user-once,不提供「始终允许」。
	if toolName == "bash" && hasSubj {
		if why := dangerConfirm(subj); why != "" {
			return Decision{
				Kind:    KindAsk,
				RuleID:  "builtin.danger.confirm",
				Reason:  prompts.PermDangerConfirm(why),
				Options: OptionsOnceOnly,
			}
		}
	}

	// 4. 档位闸门:终局拒绝或确定基线。
	if mode == ModePlan && !e.isReadOnly(toolName) && !channelTools[toolName] {
		return Decision{
			Kind:   KindDeny,
			RuleID: "mode.plan.deny",
			Reason: fmt.Sprintf(prompts.ToolUnavailablePlan, toolName),
		}
	}
	if mode == ModeYolo {
		// 放行基线;yolo 覆盖 ask/allow 规则(deny 已在前,仍生效)。
		return Decision{Kind: KindAllow, RuleID: "mode.yolo"}
	}
	// default/strict 的基线:strict 非只读→询问;default 的 bash→询问;
	// 未登记的未知工具→询问(保守);其余放行(仍可被 5 的 ask 规则升级)。
	// MCP 工具在 default/strict 一律询问基线(服务端自报的只读标注不可信;plan 档已按
	// 只读标注分类放行);auto_approve 在 5b 单独放行。
	baselineAsk := (mode == ModeStrict && !e.isReadOnly(toolName) && !channelTools[toolName]) ||
		toolName == "bash" || (mcpTool && mode != ModePlan) ||
		(!fileTools[toolName] && !e.isReadOnly(toolName) && !channelTools[toolName])

	// 5. ask 规则:local → project → user,首个命中层询问。
	if layer, rule := layers.Match(EffectAsk, toolName, args); rule != nil {
		return Decision{
			Kind:    KindAsk,
			RuleID:  "rule.ask." + layer,
			Reason:  prompts.PermRuleAsk(layer, rule.Pattern),
			Options: OptionsOnceOnly, // An allow rule cannot override an explicit ask.
		}
	}

	// 5b. auto_approve 的 MCP server:default 档放行其全部工具(显式 deny/ask 规则已在前生效)。
	if meta.AutoApprove && mode == ModeDefault {
		return Decision{Kind: KindAllow, RuleID: "mcp.auto_approve." + meta.Server}
	}

	// 6. allow 规则:local → project → user,首个命中层放行。
	if layer, rule := layers.Match(EffectAllow, toolName, args); rule != nil {
		return Decision{Kind: KindAllow, RuleID: "rule.allow." + layer}
	}

	// 7. 未命中 → 采用 4 的基线。
	if baselineAsk {
		decision := Decision{
			Kind:    KindAsk,
			RuleID:  "mode." + string(mode) + ".ask",
			Reason:  prompts.PermModeAsk(string(mode), toolName),
			Options: OptionsOnceOnly,
		}
		if toolName == "bash" {
			if prefix := commandPrefix(subj); prefix != "" {
				rule := Rule{Tool: "bash", Pattern: prefix + " *", Effect: EffectAllow}
				if _, ok := matchBash([]Rule{rule}, EffectAllow, subj); ok {
					decision.Options, decision.Always = OptionsFull, &rule
				}
			}
		}
		return decision
	}
	return Decision{Kind: KindAllow, RuleID: allowRuleID(mode, toolName, e.isReadOnly(toolName))}
}

func allowRuleID(mode Mode, toolName string, readOnly bool) string {
	if mode == ModePlan || (mode == ModeStrict && readOnly) {
		return "mode." + string(mode) + ".readOnly"
	}
	return "mode." + string(mode) + ".file"
}

// SubjectOf 从参数里抽取判定主体(导出供 agent 组装审批卡片摘要)。
func SubjectOf(toolName string, args json.RawMessage) (string, bool) {
	return subject(toolName, args)
}

// subject 从参数里抽取判定主体:bash→command、read/write/edit→path、
// glob→pattern、grep→path(缺省回落 pattern)、enter_worktree→name、exit_worktree→action。
func subject(toolName string, args json.RawMessage) (string, bool) {
	var m map[string]any
	if len(args) > 0 && json.Unmarshal(args, &m) == nil {
		keys := []string{"command", "path", "pattern"}
		switch toolName {
		case "grep":
			keys = []string{"path", "pattern"}
		case "enter_worktree":
			keys = []string{"name"}
		case "exit_worktree":
			keys = []string{"action"}
		}
		for _, k := range keys {
			if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
				return s, true
			}
		}
	}
	return "", false
}

// commandPrefix 命令前缀:首个词;已知多级命令(git/npm/…)取前两词。
func commandPrefix(cmd string) string {
	words := strings.Fields(cmd)
	if len(words) == 0 {
		return ""
	}
	multi := map[string]bool{
		"git": true, "npm": true, "pnpm": true, "yarn": true, "cargo": true,
		"go": true, "docker": true, "kubectl": true, "brew": true, "pip": true,
	}
	if len(words) >= 2 && multi[words[0]] {
		return words[0] + " " + words[1]
	}
	return words[0]
}
