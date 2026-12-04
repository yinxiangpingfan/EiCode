// hooks.go hook 引擎在循环里的接入:公共上下文、事件触发、运行记录事件、注入在请求边界排空、
// 工具调用前后的拒绝与观察。触发时机见 SPEC「Hook 接入」。
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"

	"eicode/internal/hook"
	"eicode/internal/llm"
	"eicode/internal/prompts"
	"eicode/internal/tool"
)

// SetHooks 注入 hook 规则引擎(nil = 未启用,行为与从前一致)。
func (a *Agent) SetHooks(h *hook.Engine) { a.hooks = h }

// SetRuntime 记录运行时信息(会话 cwd、模型名),供 hook 上下文的公共字段使用。
func (a *Agent) SetRuntime(cwd, model string) {
	a.mu.Lock()
	if a.cwd != cwd {
		a.clearSkillsLocked()
	}
	a.cwd, a.model = cwd, model
	a.mu.Unlock()
}

func (a *Agent) runtimeInfo() (cwd, model string) {
	a.mu.Lock()
	cwd, model = a.cwd, a.model
	a.mu.Unlock()
	return cwd, model
}

// hookContext 公共字段的底稿;事件专有字段由各触发点补上。
func (r *runner) hookContext() hook.Context {
	cwd, model := r.a.runtimeInfo()
	if m := r.skillModel(); m != "" {
		model = m
	}
	return hook.Context{
		"session_id": r.cacheKey, "cwd": cwd, "mode": string(r.mode), "model": model,
		"provider": r.a.provider.Name(), "project_trusted": r.a.perm != nil && r.a.perm.Trusted(),
	}
}

// fireHook 触发事件,把同步运行记录作为 EventHook 发给 TUI。
func (r *runner) fireHook(ctx context.Context, ev hook.Event, c hook.Context) hook.Outcome {
	if r.a.hooks == nil {
		return hook.Outcome{}
	}
	out := r.a.hooks.Fire(ctx, ev, c)
	for _, run := range out.Runs {
		r.send(Event{Kind: EventHook, HookRuleID: run.RuleID, HookEvent: string(run.Event), HookActions: run.Actions,
			HookStatus: run.Status, HookOutput: run.Output, ElapsedMS: run.ElapsedMS})
	}
	return out
}

// drainReminders 在请求边界取走到期的运行时补充消息与 hook 注入,追加为持久化的补充消息(排在工具结果之后)。
func (r *runner) drainReminders(ctx context.Context, hist []llm.Message) []llm.Message {
	for _, n := range r.a.drainNotices() {
		hist = append(hist, reminderMessage(prompts.Reminder(n)))
	}
	if r.a.hooks == nil {
		return hist
	}
	for _, rm := range r.a.hooks.TakeReminders(ctx) {
		hist = append(hist, reminderMessage(prompts.HookReminder(rm.RuleID, string(rm.Event), rm.Text)))
	}
	return hist
}

func usageContext(u llm.Usage) map[string]any {
	return map[string]any{
		"input_tokens": u.InputTokens, "output_tokens": u.OutputTokens, "cached_tokens": u.CachedTokens,
		"cache_write_tokens": u.CacheWriteTokens, "elapsed_ms": u.ElapsedMS,
	}
}

// turnStartHook user_prompt_submit:Run 开始,紧随用户输入。
func (r *runner) turnStartHook(ctx context.Context, user string) {
	c := r.hookContext()
	c["user_text"] = user
	r.fireHook(ctx, hook.UserPromptSubmit, c)
}

// requestHook pre_model_request:每个真实发出的请求之前;返回排空注入后的历史。
func (r *runner) requestHook(ctx context.Context, hist []llm.Message, kind string) []llm.Message {
	c := r.hookContext()
	c["request_kind"], c["history_messages"] = kind, len(hist)
	r.fireHook(ctx, hook.PreModelRequest, c)
	return r.drainReminders(ctx, hist)
}

// responseHook post_model_request:响应完整之后、派发工具之前。
func (r *runner) responseHook(ctx context.Context, m *llm.Message, u llm.Usage) {
	c := r.hookContext()
	c["assistant_text"], c["usage"] = m.Text(), usageContext(u)
	names := make([]string, 0, len(m.Blocks))
	for _, b := range m.Blocks {
		if b.Kind == llm.BlockToolUse && b.ToolUse != nil {
			names = append(names, b.ToolUse.Name)
		}
	}
	c["tool_calls"] = names
	r.fireHook(ctx, hook.PostModelRequest, c)
}

// stopHook stop:TurnDone 之前,带终止原因、错误、请求数与累计用量。
func (r *runner) stopHook(ctx context.Context, end EndReason, err error) {
	c := r.hookContext()
	c["end_reason"], c["model_calls"], c["usage"] = end.String(), r.requests, usageContext(r.total)
	if err != nil {
		c["error"] = err.Error()
	} else {
		c["error"] = ""
	}
	r.fireHook(ctx, hook.Stop, c)
}

// compactHook post_compact:一次压缩成功之后。
func (r *runner) compactHook(ctx context.Context, trigger string, before, after int) {
	c := r.hookContext()
	c["trigger"], c["before_tokens"], c["after_tokens"] = trigger, before, after
	r.fireHook(ctx, hook.PostCompact, c)
}

func toolInputMap(input json.RawMessage) map[string]any {
	if !json.Valid(input) {
		return map[string]any{}
	}
	dec := json.NewDecoder(bytes.NewReader(input))
	dec.UseNumber()
	var m map[string]any
	if dec.Decode(&m) != nil || m == nil {
		return map[string]any{}
	}
	return m
}

// preToolHook pre_tool_use:权限非 deny 时触发。第二个返回值说明是否触发(决定要不要触发 post)。
func (r *runner) preToolHook(ctx context.Context, name string, input json.RawMessage, nested bool, parent, permRule string) (hook.Outcome, bool) {
	if r.a.hooks == nil {
		return hook.Outcome{}, false
	}
	c := r.hookContext()
	c["tool_name"], c["tool_input"], c["nested"], c["parent_tool"], c["perm_rule"] = name, toolInputMap(input), nested, parent, permRule
	return r.fireHook(ctx, hook.PreToolUse, c), true
}

// hookDenyResult 把拒绝结果转成回灌的工具结果与证据。
func hookDenyResult(out hook.Outcome) (tool.Result, string, string) {
	rule := "hook"
	if len(out.RuleIDs) > 0 {
		rule = "hook." + out.RuleIDs[0]
	}
	return tool.Result{Output: tool.Output{Content: out.Reason}, IsError: true}, rule, out.Reason
}

// postToolHook post_tool_use:工具调用结束时(含被 hook 拒绝的调用)。
func (r *runner) postToolHook(ctx context.Context, name string, input json.RawMessage, nested bool, parent, permRule string, res tool.Result, elapsedMS int64) {
	c := r.hookContext()
	c["tool_name"], c["tool_input"], c["nested"], c["parent_tool"], c["perm_rule"] = name, toolInputMap(input), nested, parent, permRule
	c["is_error"], c["duration_ms"], c["spill"] = res.IsError, elapsedMS, res.Spill
	c["result_preview"] = clipRunes(res.Content, 2<<10)
	r.fireHook(ctx, hook.PostToolUse, c)
}

func clipRunes(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return strings.TrimSpace(string(r[:limit])) + "…"
}
