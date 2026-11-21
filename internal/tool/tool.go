// Package tool 定义 EiCode 的统一工具接口、注册层与内置六工具。
// 契约:Registry.Execute 统一执行 Schema(wire 用)→ Validate(无副作用预检)
// → Execute(副作用)三步链;错误文案即工具结果回灌给 LLM。
package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"eicode/internal/llm"
	"eicode/internal/prompts"
)

// MaxResultBytes 工具结果回灌上限(超出截断,头尾保留)。
const MaxResultBytes = 50 << 10

// Mode 工具执行模式:决定提供给模型的工具列表与执行入口校验。
type Mode int

const (
	ModeBuild Mode = iota // 普通:全部工具
	ModePlan              // Plan:只读探索;禁写入,仅白名单只读 Bash
)

// Tool 统一工具接口。每个工具声明元数据与两个函数:
// Validate 无副作用预检(可读文件,不可写),Execute 真正执行。
type Tool struct {
	Name        string
	Description string          // LLM 面,英文;说明何时用、约束、失败形态
	Schema      json.RawMessage // 参数 JSON Schema(wire 用)
	CanParallel bool            // 可与其他工具并发执行(read/glob/grep)
	ReadOnly    bool            // 不改变任何状态
	Destructive bool            // 破坏性(覆盖写/执行任意命令)

	// Plan 模式(只读探索)支持:Plan=false 的工具不进 Plan 工具列表,
	// 执行入口也拒绝;bash 另走受限命令校验与受控执行。
	Plan bool
	// PlanDescription Plan 模式下的工具描述覆盖(空则沿用 Description)。
	PlanDescription string

	Validate func(args json.RawMessage) error
	Execute  func(ctx context.Context, args json.RawMessage) (Output, error)
}

// Output carries the tool text, optional local diff and execution state.
type Output struct {
	Content     string
	Diff        string
	Interrupted bool // The parent request interrupted this operation.
}

// Result 一次工具执行的结局。
type Result struct {
	Output
	IsError bool
}

// Registry 工具注册层:统一注册、查询、转 API 工具列表、执行。
type Registry struct {
	cwd string

	mu    sync.RWMutex
	tools map[string]Tool
	order []string
}

// NewRegistry 创建注册层;cwd 为会话项目目录(相对路径与 bash 的基准)。
func NewRegistry(cwd string) *Registry {
	return &Registry{cwd: cwd, tools: map[string]Tool{}}
}

// Cwd 返回项目目录。
func (r *Registry) Cwd() string { return r.cwd }

// Register 注册工具;重名报错。
func (r *Registry) Register(t Tool) error {
	if t.Name == "" {
		return fmt.Errorf("工具名不能为空")
	}
	if t.Validate == nil || t.Execute == nil {
		return fmt.Errorf("工具 %s 缺少 Validate/Execute", t.Name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.tools[t.Name]; dup {
		return fmt.Errorf("工具重复注册: %s", t.Name)
	}
	r.tools[t.Name] = t
	r.order = append(r.order, t.Name)
	return nil
}

// Get 按名查工具。
func (r *Registry) Get(name string) (Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	return t, ok
}

// Tools 按注册顺序返回全部工具。
func (r *Registry) Tools() []Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Tool, 0, len(r.order))
	for _, n := range r.order {
		out = append(out, r.tools[n])
	}
	return out
}

// Specs 转成 API 认得的中性工具列表(适配器再转各家 wire 格式)。
func (r *Registry) Specs() []llm.ToolDef {
	return r.SpecsFor(ModeBuild)
}

// SpecsFor 返回该模式下提供给模型的工具列表:
// Plan 过滤掉 Plan=false 的工具,并用 PlanDescription 覆盖描述。
func (r *Registry) SpecsFor(mode Mode) []llm.ToolDef {
	ts := r.Tools()
	out := make([]llm.ToolDef, 0, len(ts))
	for _, t := range ts {
		if mode == ModePlan && !t.Plan {
			continue
		}
		desc := t.Description
		if mode == ModePlan && t.PlanDescription != "" {
			desc = t.PlanDescription
		}
		out = append(out, llm.ToolDef{Name: t.Name, Description: desc, Schema: t.Schema})
	}
	return out
}

type parameterSpec struct {
	Type        string `json:"type"`
	Description string `json:"description"`
}

func objectSchema(properties map[string]parameterSpec, required ...string) json.RawMessage {
	schema, _ := json.Marshal(struct {
		Type                 string                   `json:"type"`
		Properties           map[string]parameterSpec `json:"properties"`
		Required             []string                 `json:"required"`
		AdditionalProperties bool                     `json:"additionalProperties"`
	}{Type: "object", Properties: properties, Required: required})
	return schema
}

// Execute 三步执行链:参数必须是 JSON 对象 → Validate → Execute。
// 任何一步失败都作为 Result{IsError: true} 回灌,不返回 error。
// mode 在入口处强制权限:Plan 拒绝不可用工具,bash 只跑白名单只读命令。
func (r *Registry) Execute(ctx context.Context, mode Mode, name string, args json.RawMessage) Result {
	t, ok := r.Get(name)
	if !ok {
		return errorResult(fmt.Sprintf(prompts.ToolUnknown, name, strings.Join(r.order, ", ")))
	}
	if mode == ModePlan && !t.Plan {
		return errorResult(fmt.Sprintf(prompts.ToolUnavailablePlan, name))
	}
	if mode == ModePlan && name == "bash" {
		return r.execPlanBash(ctx, args)
	}
	if !isJSONObject(args) {
		return errorResult(fmt.Sprintf(prompts.ToolRequireObject, name, truncateTail(string(args), 200)))
	}
	if err := t.Validate(args); err != nil {
		return errorResult(err.Error())
	}
	out, err := t.Execute(ctx, args)
	if err != nil {
		return errorResult(err.Error())
	}
	out.Content = truncateResult(out.Content)
	return Result{Output: out, IsError: out.Interrupted}
}

func errorResult(message string) Result {
	return Result{Output: Output{Content: message}, IsError: true}
}

// resolvePath 相对路径以项目目录为基准解析。
func (r *Registry) resolvePath(p string) string {
	if p == "" {
		return ""
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Clean(filepath.Join(r.cwd, p))
}

// isJSONObject 判断 args 是否为合法 JSON 对象。
func isJSONObject(args json.RawMessage) bool {
	var m map[string]any
	return args != nil && json.Unmarshal(args, &m) == nil
}

// truncateResult 工具结果超长截断:头尾保留,中间省略标记。
func truncateResult(s string) string {
	const head = 32 << 10
	const tail = 16 << 10
	if len(s) <= MaxResultBytes {
		return s
	}
	return s[:head] +
		fmt.Sprintf(prompts.ToolResultTruncated,
			len(s)-head-tail, len(s)) +
		s[len(s)-tail:]
}

// truncateTail 通用截断(尾部省略)。
func truncateTail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + prompts.ExcerptEllipsis
}
