// hooks.go hook 引擎的装配:两层 hooks.yaml、TUI 的 HookController 适配、运行记录的投递通道。
package main

import (
	"context"
	"path/filepath"

	"eicode/internal/hook"
	"eicode/internal/logx"
	"eicode/internal/perm"
	"eicode/internal/store"
	"eicode/internal/tui"
)

// buildHookEngine 装配 hook 规则引擎:用户级 ~/.eicode/hooks.yaml 与项目级 <工作树根>/.eicode/hooks.yaml
// (后者受 /trust 门槛);注入正文超限时与工具结果共用落盘目录。root 不可用时降级为不启用。
func buildHookEngine(cwd, projectKey string, engine *perm.Engine) *hook.Engine {
	root, err := store.Root()
	if err != nil {
		return nil
	}
	opts := hook.Options{Trusted: func() bool { return projectTrusted(engine) }}
	if projDir, err := store.ProjectDir(projectKey); err == nil {
		opts.SpillDir = filepath.Join(projDir, "tool-results")
	}
	return hook.New(cwd, hook.Paths{
		User:    filepath.Join(root, "hooks.yaml"),
		Project: filepath.Join(projectKey, ".eicode", "hooks.yaml"),
	}, opts)
}

// hooksAdapter 把 hook.Engine 适配成 TUI 的 HookController;运行记录经缓冲 channel 送到主循环。
type hooksAdapter struct {
	h       *hook.Engine
	updates chan tui.HookRun
}

func newHooksAdapter(h *hook.Engine) *hooksAdapter {
	a := &hooksAdapter{h: h, updates: make(chan tui.HookRun, 32)}
	h.SetRunSink(func(r hook.Run) {
		select {
		case a.updates <- tui.HookRun{RuleID: r.RuleID, Event: string(r.Event), Actions: r.Actions, ElapsedMS: r.ElapsedMS, Status: r.Status, Output: r.Output}:
		default: // 记录不是关键信息,队列满了就丢(日志里仍有)
			logx.Dev().Info("hook 运行记录丢弃(队列已满)", "rule", r.RuleID)
		}
	})
	return a
}

func (a *hooksAdapter) Summaries() []tui.HookStatus {
	src := a.h.Summaries()
	out := make([]tui.HookStatus, 0, len(src))
	for _, s := range src {
		state := "未载入(解析或校验失败,整层不生效)"
		switch {
		case s.Loaded:
			state = "已加载"
			if !s.Exists {
				state = "已加载(文件已移除,重载前仍生效)"
			}
		case s.Ignored:
			state = "未载入(文件存在,项目未信任而被忽略)"
		case !s.Exists:
			state = "未载入(文件不存在)"
		}
		out = append(out, tui.HookStatus{Name: s.Name, Path: s.Path, Rules: s.Rules, State: state, Err: s.Err, Ignored: s.Ignored})
	}
	return out
}

func (a *hooksAdapter) LoadErrors() []string        { return a.h.LoadErrors() }
func (a *hooksAdapter) Updates() <-chan tui.HookRun { return a.updates }

// postHookError 把加载错误作为一条 failed 记录推给 TUI(/trust 重载后用户能看到项目级规则没生效)。
func (a *hooksAdapter) postHookError(errs []string) {
	for _, e := range errs {
		select {
		case a.updates <- tui.HookRun{RuleID: "hooks.yaml", Event: "reload", Status: "failed", Output: e}:
		default:
			logx.Dev().Info("hook 错误记录丢弃(队列已满)", "err", e)
		}
	}
}

// fireHook 触发一个事件;引擎未启用时什么都不做。
func fireHook(h *hook.Engine, ctx context.Context, ev hook.Event, c hook.Context) {
	if h == nil {
		return
	}
	h.Fire(ctx, ev, c)
}
