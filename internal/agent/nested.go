// nested.go 嵌套调用:codemode 等复合工具在执行期间调用其它工具。判定、审批与执行
// 都在 runner 内,与模型直接调用走同一条路径;每次调用记入该工具调用的记录供界面展示与落盘。
package agent

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"eicode/internal/llm"
	"eicode/internal/perm"
	"eicode/internal/prompts"
	"eicode/internal/tool"
)

// callLog 一次外层工具调用期间的嵌套调用记录(codemode 的多个嵌套调用并发写入)。
type nestedLog struct {
	mu    sync.Mutex
	calls []llm.NestedCall
}

func (l *nestedLog) add(c llm.NestedCall) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, c)
}

func (r *runner) callLog(id string) *nestedLog {
	r.a.logsMu.Lock()
	defer r.a.logsMu.Unlock()
	if r.a.logs == nil {
		r.a.logs = map[string]*nestedLog{}
	}
	l := r.a.logs[id]
	if l == nil {
		l = &nestedLog{}
		r.a.logs[id] = l
	}
	return l
}

// takeCalls 取走并清除某次工具调用的嵌套记录(外层调用结束时)。
func (r *runner) takeCalls(id string) []llm.NestedCall {
	r.a.logsMu.Lock()
	l := r.a.logs[id]
	delete(r.a.logs, id)
	r.a.logsMu.Unlock()
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.calls
}

// nestedCaller 实现 tool.NestedCaller,经 ctx 交给复合工具的 Execute。
type nestedCaller struct {
	r      *runner
	log    *nestedLog
	parent string // 所属外层工具名(hook 上下文的 parent_tool)
}

func (n nestedCaller) CallNested(ctx context.Context, name string, args json.RawMessage) tool.NestedResult {
	start := time.Now()
	res, ruleID, reason, rejected, hooked := n.r.executeNested(ctx, name, args, n.parent)
	if hooked { // hook:post_tool_use(含被 hook 拒绝的嵌套调用)
		n.r.postToolHook(ctx, name, args, true, n.parent, ruleID, res, time.Since(start).Milliseconds())
	}
	n.log.add(llm.NestedCall{
		Name: name, Args: clipNested(string(args)), Result: clipNested(res.Content),
		IsError: res.IsError, Rejected: rejected, PermRuleID: ruleID, PermReason: reason,
		ElapsedMS: time.Since(start).Milliseconds(), Images: len(res.Images),
	})
	return tool.NestedResult{Result: res, RuleID: ruleID, Reason: reason, Rejected: rejected}
}

// executeNested 与直接调用同一条判定链:deny 回灌、ask 挂起等审批、allow 执行;
// 最后交给注入的执行入口(cmd 用 MCP 客户端实现)。
func (r *runner) executeNested(ctx context.Context, name string, args json.RawMessage, parent string) (tool.Result, string, string, bool, bool) {
	if err := r.checkSkillTool(name, parent); err != nil {
		return skillError(err), "skill.scope", err.Error(), true, false
	}
	var dec perm.Decision
	if r.a.perm != nil {
		dec = r.effectiveDecision(llm.ToolUse{Name: name, Input: args})
		if dec.Kind == perm.KindDeny { // 硬拒绝:不触发 hook
			return tool.Result{Output: tool.Output{Content: dec.Reason}, IsError: true}, dec.RuleID, dec.Reason, true, false
		}
	}
	ruleID := dec.RuleID
	// hook:pre_tool_use 与直接调用同路径(nested=true,parent_tool=外层工具)
	if out, _ := r.preToolHook(ctx, name, args, true, parent, ruleID); out.Deny {
		dres, rule, reason := hookDenyResult(out)
		return dres, rule, reason, true, true
	}
	if r.a.perm != nil && dec.Kind == perm.KindAsk {
		dec.Options, dec.Always = perm.OptionsOnceOnly, nil
		id, rep := r.askUser(ctx, name, args, dec)
		switch {
		case rep.canceled || ctx.Err() != nil:
			r.resolveApproval(id, name, "cancel")
			return tool.Result{Output: tool.Output{Content: prompts.PermCanceledT}, IsError: true}, "rejection.cancel", prompts.PermCanceledT, true, true
		case !rep.allow:
			r.resolveApproval(id, name, "reject")
			reason := prompts.PermRejected(rep.feedback)
			return tool.Result{Output: tool.Output{Content: reason}, IsError: true}, "rejection.user", reason, true, true
		default:
			r.resolveApproval(id, name, "once")
			ruleID = "approval.once"
		}
	}
	if err := ctx.Err(); err != nil {
		return skillError(err), "rejection.cancel", err.Error(), true, true
	}
	if err := r.checkSkillTool(name, parent); err != nil {
		return skillError(err), "skill.scope", err.Error(), true, true
	}
	// Codemode keeps its established executor. Approved packaged scripts may
	// additionally call local tools, including the restricted Plan bash entry.
	if isPackToolName(parent) {
		if t, ok := r.a.tools.Get(name); ok {
			if dec.PlanBash {
				return r.a.tools.ExecutePlanBash(ctx, args), ruleID, "", false, true
			}
			return r.a.tools.ExecuteTool(ctx, t, args), ruleID, "", false, true
		}
	}
	if r.a.exec == nil {
		return tool.Result{Output: tool.Output{Content: prompts.CodemodeNoCallerT}, IsError: true}, ruleID, "", false, true
	}
	res, err := r.a.exec(ctx, name, args)
	if err != nil {
		return tool.Result{Output: tool.Output{Content: err.Error()}, IsError: true}, ruleID, "", false, true
	}
	return res, ruleID, "", false, true
}

const nestedClip = 2 << 10

// clipNested 记录里的参数与结果摘要(首尾保留)。
func clipNested(s string) string {
	if len(s) <= nestedClip {
		return s
	}
	half := nestedClip / 2
	return s[:half] + " … " + s[len(s)-half:]
}
