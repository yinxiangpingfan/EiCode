// Package codemode 让模型用一段 JavaScript 调用 MCP 工具:脚本在 goja 解释器里执行,
// 只能通过 tools.<name>(args) 触达外部世界;每次工具调用在宿主与脚本之间往返,不经过模型,
// 只有脚本的输出回到模型。
//
// 本包不 import agent/mcp/perm:工具目录经 Catalog 接口注入,嵌套调用经 ctx 里的
// tool.NestedCaller(由 agent 实现,与模型直接调用走同一条权限判定路径)。
package codemode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/eventloop"

	"eicode/internal/prompts"
	"eicode/internal/tool"
)

// Tool codemode 可见的一个远端工具。
type Tool struct {
	Name        string // eicode 侧完整名:mcp__<server>__<tool>
	Description string
	InputSchema json.RawMessage
}

// Server codemode 可见的一个 MCP server。
type Server struct {
	Name         string // 配置名
	Description  string
	Instructions string
	Tools        []Tool
}

// Catalog 工具目录来源;每次调用时现取(server 晚连上、list_changed 后下一个脚本自然看到)。
// 由 cmd 用 mcp.Manager 适配。
type Catalog interface {
	Servers() []Server
}

// 限制与缺省。
const (
	DefaultTimeout = 120 * time.Second
	MaxTimeout     = 600 * time.Second
	MaxCalls       = 64
	MaxImages      = 20       // 每段脚本最多交给模型的图片数
	MaxImageBytes  = 16 << 20 // 每段脚本图片总量上限(解码后)
)

var codemodeSchema = json.RawMessage(`{"type":"object","properties":{"code":{"type":"string","description":` +
	func() string { b, _ := json.Marshal(prompts.CodemodeCodeDescription); return string(b) }() +
	`}},"required":["code"],"additionalProperties":false}`)

// NewTool 创建注册进 Registry 的 codemode 工具。
func NewTool(cat Catalog) tool.Tool {
	return tool.Tool{
		Name:        prompts.CodemodeName,
		Description: prompts.CodemodeDescription,
		Schema:      codemodeSchema,
		Validate: func(args json.RawMessage) error {
			code, err := codeFromArgs(args)
			if err != nil {
				return err
			}
			_, _, err = parseOptions(code)
			return err
		},
		Execute: func(ctx context.Context, args json.RawMessage) (tool.Output, error) {
			code, err := codeFromArgs(args)
			if err != nil {
				return tool.Output{Content: err.Error()}, nil
			}
			res := Run(ctx, cat, tool.NestedCallerFrom(ctx), code)
			return tool.Output{Content: res.Text, Images: res.Images, Interrupted: res.Interrupted}, nil
		},
	}
}

func codeFromArgs(args json.RawMessage) (string, error) {
	var a struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(args, &a) != nil || a.Code == "" || json.Unmarshal(args, &map[string]any{}) != nil {
		return "", errors.New(prompts.CodemodeRequireObjectT)
	}
	return a.Code, nil
}

// Result 一次脚本执行的结局。
type Result struct {
	Text        string       // 回灌给模型的完整文本(图片以带路径的占位行表示)
	Images      []tool.Image // 脚本用 image() 交给模型的图片(进 ToolResult.Images)
	IsError     bool
	Interrupted bool // 因 ctx 取消(用户中断)而止
}

type outcome struct {
	ok      bool
	retText string // 格式化后的 return 值("" = 无)
	errText string
}

// Run 执行一段脚本:新建 goja 运行时与事件循环,注入工具桥与查找函数,跑完即丢弃。
// 超时或 ctx 取消时中断解释器并取消未完成的嵌套调用。
func Run(ctx context.Context, cat Catalog, caller tool.NestedCaller, code string) Result {
	opts, body, err := parseOptions(code)
	if err != nil {
		return Result{Text: prompts.CodemodeResult(false, "0.0", "", err.Error()), IsError: true}
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	loop := eventloop.NewEventLoop()
	loop.Start()
	defer loop.Stop()
	r := newRun(ctx, cat, caller, loop)
	out := make(chan outcome, 1)
	var vmRef atomic.Pointer[goja.Runtime]
	loop.RunOnLoop(func(vm *goja.Runtime) {
		vmRef.Store(vm)
		r.setup(vm, out)
		if _, err := vm.RunString(wrapScript(body)); err != nil {
			out <- outcome{errText: errorText(err)}
		}
	})

	timer := time.NewTimer(opts.Timeout)
	defer timer.Stop()
	select {
	case o := <-out:
		return o.format(time.Since(start), r.output)
	case <-ctx.Done():
		interrupt(vmRef.Load(), ctx.Err())
		loop.StopNoWait()
		o := outcome{errText: prompts.CodemodeCanceledT}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			o.errText = prompts.CodemodeTimedOut(opts.Timeout.String())
		}
		res := o.format(time.Since(start), r.output)
		res.Interrupted = true
		return res
	case <-timer.C:
		interrupt(vmRef.Load(), nil)
		loop.StopNoWait()
		return outcome{errText: prompts.CodemodeTimedOut(opts.Timeout.String())}.format(time.Since(start), r.output)
	}
}

// interrupt 请求中断正在运行的脚本;解释器可能正空等工具结果,之后由调用器的 ctx 取消收尾。
func interrupt(vm *goja.Runtime, cause error) {
	if vm == nil {
		return
	}
	v := any("interrupted")
	if cause != nil {
		v = cause
	}
	vm.Interrupt(v)
}

func (o outcome) format(elapsed time.Duration, out *outputCollector) Result {
	return Result{
		Text:    prompts.CodemodeResult(o.ok, fmt.Sprintf("%.1f", elapsed.Seconds()), out.render(o.retText), o.errText),
		Images:  out.imageList(),
		IsError: !o.ok,
	}
}

// errorText 把解释器抛出的异常整理成文本(含调用栈,便于定位脚本的行)。
func errorText(err error) string {
	if err == nil {
		return "unknown error"
	}
	var ex *goja.Exception
	if errors.As(err, &ex) {
		s := ex.Error()
		if frames := ex.Stack(); len(frames) > 1 {
			s += "\n" + stackLines(frames)
		}
		return s
	}
	var ie *goja.InterruptedError
	if errors.As(err, &ie) {
		return "execution interrupted"
	}
	return err.Error()
}

func stackLines(frames []goja.StackFrame) string {
	var b bytes.Buffer
	for i, f := range frames {
		if i == 0 {
			continue // 首帧就是错误信息本身
		}
		b.WriteString("    at ")
		f.Write(&b)
		b.WriteByte('\n')
	}
	return b.String()
}
