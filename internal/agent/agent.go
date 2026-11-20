// Package agent 拥有 EiCode 的朴素 agent 循环与工具执行调度:
// 流式请求 → Done 见工具调用 → 执行(全可并行才并发)→ 结果按原序回灌 → 再请求,
// 直到模型不再调用工具。无护栏版本:无循环上限、无优雅收尾(ReAct 护栏后续在此生长)。
// 对 TUI 只暴露事件 channel,不暴露 Provider。
package agent

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"eicode/internal/llm"
	"eicode/internal/logx"
	"eicode/internal/tool"
)

// EventKind 对上层(TUI)的事件种类。
type EventKind int

const (
	EventThinkingDelta EventKind = iota // 思考增量(透传)
	EventTextDelta                      // 正文增量(透传)
	EventToolStart                      // 工具开始执行
	EventToolEnd                        // 工具执行结束
	EventTurnDone                       // 整轮完成(最终消息+累计 usage+完整历史)
	EventError                          // 致命错误,整轮终止
)

// Event agent 对外事件。工具事件带 ToolID:并行执行时各行独立更新。
type Event struct {
	Kind EventKind
	Text string // delta 文本

	ToolID        string // ToolStart/ToolEnd
	ToolName      string
	ArgsSummary   string // ToolStart:参数摘要
	ToolArgs      string // ToolStart: complete arguments for the detail view
	ResultSummary string // ToolEnd:结果摘要
	ToolOutput    string // ToolEnd: multiline result as returned by the registry
	ToolDiff      string // ToolEnd: optional local edit diff
	IsError       bool   // ToolEnd:是否工具错误
	ElapsedMS     int64  // ToolEnd

	Message *llm.Message  // TurnDone:最终助手消息
	Turn    []llm.Message // TurnDone/Error:本轮新增的消息(含首轮用户输入,供落盘)
	History []llm.Message // TurnDone/Error:完整会话历史
	Usage   llm.Usage     // TurnDone:整轮累计

	Err error // Error
}

// Agent 朴素循环执行器。
type Agent struct {
	provider llm.Provider
	tools    *tool.Registry
}

// New 构造 agent;provider 与 tools 由 cmd 层装配。
func New(provider llm.Provider, tools *tool.Registry) *Agent {
	return &Agent{provider: provider, tools: tools}
}

// Run 跑完整一轮:history 末条应为用户输入。事件流以 TurnDone 或 Error 结束并关闭。
// ctx 取消 = 整轮立即终止(包括正在执行的工具)。
func (a *Agent) Run(ctx context.Context, history []llm.Message) <-chan Event {
	ch := make(chan Event, 64)
	go func() {
		defer close(ch)
		var total llm.Usage
		hist := append([]llm.Message(nil), history...)
		turnBase := len(hist) - 1 // 本轮首条(用户输入)在历史中的下标

		for {
			stream, err := a.provider.Stream(ctx, llm.Request{History: hist, Tools: a.tools.Specs()})
			if err != nil {
				send(ctx, ch, Event{Kind: EventError, Err: err, Turn: hist[turnBase:], History: hist})
				return
			}
			var done llm.Event
			for ev := range stream {
				switch ev.Kind {
				case llm.EventThinkingDelta:
					send(ctx, ch, Event{Kind: EventThinkingDelta, Text: ev.Text})
				case llm.EventTextDelta:
					send(ctx, ch, Event{Kind: EventTextDelta, Text: ev.Text})
				case llm.EventError:
					send(ctx, ch, Event{Kind: EventError, Err: ev.Err, Turn: hist[turnBase:], History: hist})
					return
				case llm.EventDone:
					done = ev
				}
			}
			if ctx.Err() != nil {
				return
			}
			if done.Message == nil {
				send(ctx, ch, Event{Kind: EventError, Err: fmt.Errorf("流结束但没有聚合消息"), Turn: hist[turnBase:], History: hist})
				return
			}
			total.InputTokens += done.Usage.InputTokens
			total.OutputTokens += done.Usage.OutputTokens
			total.CachedTokens += done.Usage.CachedTokens
			total.ElapsedMS += done.Usage.ElapsedMS
			hist = append(hist, *done.Message)

			var uses []llm.ToolUse
			for _, b := range done.Message.Blocks {
				if b.Kind == llm.BlockToolUse && b.ToolUse != nil {
					uses = append(uses, *b.ToolUse)
				}
			}
			if len(uses) == 0 {
				send(ctx, ch, Event{Kind: EventTurnDone, Message: done.Message, Turn: hist[turnBase:], History: hist, Usage: total})
				return
			}

			// 执行:全部 CanParallel 才并发;否则整批串行。
			// 结果一律按原 tool_use 顺序回灌(anthropic 顺序要求)。
			results := make([]llm.Block, len(uses))
			allParallel := true
			for _, u := range uses {
				if t, ok := a.tools.Get(u.Name); !ok || !t.CanParallel {
					allParallel = false
				}
			}
			if allParallel && len(uses) > 1 {
				var wg sync.WaitGroup
				for i := range uses {
					wg.Add(1)
					go func(i int) {
						defer wg.Done()
						results[i] = a.execOne(ctx, ch, uses[i])
					}(i)
				}
				wg.Wait()
			} else {
				for i := range uses {
					results[i] = a.execOne(ctx, ch, uses[i])
				}
			}
			if ctx.Err() != nil {
				return
			}
			hist = append(hist, llm.Message{Role: llm.RoleUser, Blocks: results})
		}
	}()
	return ch
}

// execOne 执行单个工具调用,发 ToolStart/ToolEnd 事件,返回 ToolResult 块。
func (a *Agent) execOne(ctx context.Context, ch chan<- Event, u llm.ToolUse) llm.Block {
	send(ctx, ch, Event{
		Kind: EventToolStart, ToolID: u.ID, ToolName: u.Name,
		ArgsSummary: summarizeArgs(u.Input), ToolArgs: string(u.Input),
	})
	start := time.Now()
	res := a.tools.Execute(ctx, u.Name, u.Input)
	elapsed := time.Since(start).Milliseconds()
	logx.Dev().Info("tool", "name", u.Name, "id", u.ID, "ms", elapsed, "is_error", res.IsError)
	send(ctx, ch, Event{
		Kind: EventToolEnd, ToolID: u.ID, ToolName: u.Name,
		ResultSummary: summarizeResult(res.Content), ToolOutput: res.Content, ToolDiff: res.Diff,
		IsError: res.IsError, ElapsedMS: elapsed,
	})
	return llm.Block{
		Kind:       llm.BlockToolResult,
		ToolResult: &llm.ToolResult{ToolID: u.ID, Name: u.Name, Content: res.Content, IsError: res.IsError, Diff: res.Diff},
	}
}

// summarizeArgs 参数摘要(压缩空白,截断)。
func summarizeArgs(in []byte) string {
	s := strings.Join(strings.Fields(string(in)), " ")
	if len(s) > 160 {
		s = s[:160] + "…"
	}
	return s
}

// summarizeResult 结果摘要(单行化,截断)。
func summarizeResult(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	r := []rune(s)
	if len(r) > 120 {
		s = string(r[:120]) + "…"
	}
	if s == "" {
		s = "(空)"
	}
	return s
}

// send 非阻塞安全发送:ctx 取消时丢弃。
func send(ctx context.Context, ch chan<- Event, ev Event) {
	select {
	case ch <- ev:
	case <-ctx.Done():
	}
}
