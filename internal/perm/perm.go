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
//     strict 非只读询问;default 文件放行、bash 询问)
//  5. ask 规则(local → project → user,首个命中层询问)
//  6. allow 规则(local → project → user,首个命中层放行)
//  7. 未命中 → 采用 4 的基线
package perm

import (
	"encoding/json"
	"fmt"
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
	OptionsOnceOnly                // [y]本次 [n]拒绝(危险单次确认)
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

// readOnlyTools 只读工具(不改变任何状态)。
var readOnlyTools = map[string]bool{
	"read": true, "glob": true, "grep": true,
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

	mu     sync.RWMutex
	layers *Layers
	sb     *Sandbox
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
}

// Reload 重新加载三层规则(写入「始终允许」后调用)。
func (e *Engine) Reload() error {
	layers, err := LoadLayers(e.layers.paths)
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

// NeedTrust 报告项目内存在权限文件但尚未信任(未信任前项目内两层被忽略)。
func (e *Engine) NeedTrust() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.layers.NeedTrust
}

// Trust 标记信任当前项目并重载(项目内两层自此生效)。
func (e *Engine) Trust() error {
	if err := e.layers.MarkTrusted(); err != nil {
		return err
	}
	return e.Reload()
}

// WriteAlways 把「始终允许」的提议规则写入本地层并重载。
// 用户按下「始终允许」是显式信任动作:一并落信任标记(项目内两层自此生效)。
func (e *Engine) WriteAlways(r Rule) error {
	if err := e.layers.AppendAlways(r); err != nil {
		return err
	}
	// 无条件落信任标记:显式审批即信任(幂等;亦覆盖首次写入前文件不存在
	// 导致 NeedTrust 尚为 false、写入后反被门槛拦截的时序)。
	if err := e.layers.MarkTrusted(); err != nil {
		return err
	}
	return e.Reload()
}

// Evaluate 判定一次工具调用。args 为原始 JSON 参数。
func (e *Engine) Evaluate(mode Mode, toolName string, args json.RawMessage) Decision {
	e.mu.RLock()
	layers, sb := e.layers, e.sb
	e.mu.RUnlock()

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
	if mode == ModePlan && !readOnlyTools[toolName] {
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
	baselineAsk := (mode == ModeStrict && !readOnlyTools[toolName]) ||
		toolName == "bash" ||
		(!fileTools[toolName] && !readOnlyTools[toolName])

	// 5. ask 规则:local → project → user,首个命中层询问。
	if layer, rule := layers.Match(EffectAsk, toolName, args); rule != nil {
		return Decision{
			Kind:    KindAsk,
			RuleID:  "rule.ask." + layer,
			Reason:  prompts.PermRuleAsk(layer, rule.Pattern),
			Options: OptionsFull,
			Always:  proposedAlways(toolName, rule.Pattern, subj),
		}
	}

	// 6. allow 规则:local → project → user,首个命中层放行。
	if layer, rule := layers.Match(EffectAllow, toolName, args); rule != nil {
		return Decision{Kind: KindAllow, RuleID: "rule.allow." + layer}
	}

	// 7. 未命中 → 采用 4 的基线。
	if baselineAsk {
		return Decision{
			Kind:    KindAsk,
			RuleID:  "mode." + string(mode) + ".ask",
			Reason:  prompts.PermModeAsk(string(mode), toolName),
			Options: OptionsFull,
			Always:  proposedAlways(toolName, "", subj),
		}
	}
	return Decision{Kind: KindAllow, RuleID: allowRuleID(mode, toolName)}
}

func allowRuleID(mode Mode, toolName string) string {
	if mode == ModePlan || (mode == ModeStrict && readOnlyTools[toolName]) {
		return "mode." + string(mode) + ".readOnly"
	}
	return "mode." + string(mode) + ".file"
}

// SubjectOf 从参数里抽取判定主体(导出供 agent 组装审批卡片摘要)。
func SubjectOf(toolName string, args json.RawMessage) (string, bool) {
	return subject(toolName, args)
}

// subject 从参数里抽取判定主体:bash→command、read/write/edit→path、
// glob→pattern、grep→path(缺省回落 pattern)。
func subject(toolName string, args json.RawMessage) (string, bool) {
	var m map[string]any
	if len(args) > 0 && json.Unmarshal(args, &m) == nil {
		keys := []string{"command", "path", "pattern"}
		if toolName == "grep" {
			keys = []string{"path", "pattern"}
		}
		for _, k := range keys {
			if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
				return s, true
			}
		}
	}
	return "", false
}

// proposedAlways 构造「始终允许」的提议规则:bash→命令前缀(git status *),
// 其余沿用触发规则的模式;显式空 pattern 时不提供「始终」。
func proposedAlways(toolName, pattern, subj string) *Rule {
	if toolName == "bash" {
		prefix := commandPrefix(subj)
		if prefix == "" {
			return nil
		}
		return &Rule{Tool: "bash", Pattern: prefix + " *", Effect: EffectAllow}
	}
	if pattern == "" {
		return nil
	}
	return &Rule{Tool: toolName, Pattern: pattern, Effect: EffectAllow}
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
