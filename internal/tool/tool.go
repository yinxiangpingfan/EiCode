// Package tool 定义 EiCode 的统一工具接口、注册层与内置六工具。
// 契约:Registry.Execute 统一执行 Schema(wire 用)→ Validate(无副作用预检)
// → Execute(副作用)三步链;错误文案即工具结果回灌给 LLM。
package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"eicode/internal/llm"
	"eicode/internal/prompts"
)

// MaxResultBytes 工具结果回灌上限(超出截断,头尾保留)。
const MaxResultBytes = 50 << 10

// Tool 统一工具接口。每个工具声明元数据与两个函数:
// Validate 无副作用预检(可读文件,不可写),Execute 真正执行。
type Tool struct {
	Name        string
	Description string          // LLM 面,英文;说明何时用、约束、失败形态
	Schema      json.RawMessage // 参数 JSON Schema(wire 用)
	CanParallel bool            // 可与其他工具并发执行(read/glob/grep)
	ReadOnly    bool            // 不改变任何状态
	Destructive bool            // 破坏性(覆盖写/执行任意命令)

	// Plan 模式(只读探索)支持:Plan=false 的工具在 Plan 模式下被执行入口拒绝;
	// 工具声明本身不随模式裁剪(保前缀缓存),模式信号走运行时补充消息。
	Plan bool

	Validate func(args json.RawMessage) error
	Execute  func(ctx context.Context, args json.RawMessage) (Output, error)
}

// Output carries the tool text, optional local diff, images and execution state.
type Output struct {
	Content     string
	Images      []llm.Image // 工具结果里的图片(直接进模型;文本里对每张有一行占位说明)
	Diff        string
	Interrupted bool // The parent request interrupted this operation.
}

// Result 一次工具执行的结局。
type Result struct {
	Output
	IsError bool
	Spill   string // 超限结果的完整输出已落盘时的文件路径(空 = 未落盘)
}

// Registry 工具注册层:统一注册、查询、转 API 工具列表、执行。
type Registry struct {
	cwd string

	mu       sync.RWMutex
	tools    map[string]Tool
	order    []string
	spillDir string // 超限结果的落盘目录(空 = 只截断不落盘)
}

// NewRegistry 创建注册层;cwd 为会话项目目录(相对路径与 bash 的基准)。
func NewRegistry(cwd string) *Registry {
	return &Registry{cwd: cwd, tools: map[string]Tool{}}
}

// Cwd 返回当前工具基准工作目录。
func (r *Registry) Cwd() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cwd
}

// SetCwd 原子切换工具基准工作目录（供 Worktree 切换使用，绝不调用 os.Chdir）。
func (r *Registry) SetCwd(cwd string) {
	r.mu.Lock()
	r.cwd = cwd
	r.mu.Unlock()
}

// SetSpillDir 设置超限结果的落盘目录(cmd 用 ~/.eicode/projects/<项目>/tool-results/,
// 并登记为沙箱的只读根);传空关闭落盘。
func (r *Registry) SetSpillDir(dir string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.spillDir = dir
}

// SpillDir 当前落盘目录。
func (r *Registry) SpillDir() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.spillDir
}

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

// Unregister 按名注销工具(目录变化时移除已消失的远端工具);不存在返回 false。
func (r *Registry) Unregister(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.tools[name]; !ok {
		return false
	}
	delete(r.tools, name)
	r.order = slices.DeleteFunc(r.order, func(n string) bool { return n == name })
	return true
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
// 声明不随档位裁剪、描述字节级一致——权限差异由 perm 引擎在派发前强制,
// 模式信号走运行时补充消息;这样工具表在前缀缓存中恒定。
func (r *Registry) Specs() []llm.ToolDef {
	ts := r.Tools()
	out := make([]llm.ToolDef, 0, len(ts))
	for _, t := range ts {
		out = append(out, llm.ToolDef{Name: t.Name, Description: t.Description, Schema: t.Schema})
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
// 权限判定已前移到 perm 引擎(agent 派发前);本入口只执行已批准的调用,
// plan 档受限 bash 走 ExecutePlanBash。
func (r *Registry) Execute(ctx context.Context, name string, args json.RawMessage) Result {
	t, ok := r.Get(name)
	if !ok {
		r.mu.RLock()
		names := strings.Join(r.order, ", ")
		r.mu.RUnlock()
		return errorResult(fmt.Sprintf(prompts.ToolUnknown, name, names))
	}
	return r.ExecuteTool(ctx, t, args)
}

// ExecuteTool runs an already authorized tool definition, including definitions scoped to one session.
func (r *Registry) ExecuteTool(ctx context.Context, t Tool, args json.RawMessage) Result {
	name := t.Name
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
	var spill string
	out.Content, spill = r.limitResult(name, out.Content)
	return Result{Output: out, IsError: out.Interrupted, Spill: spill}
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
	return filepath.Clean(filepath.Join(r.Cwd(), p))
}

// isJSONObject 判断 args 是否为合法 JSON 对象。
func isJSONObject(args json.RawMessage) bool {
	var m map[string]any
	return args != nil && json.Unmarshal(args, &m) == nil
}

// limitResult 工具结果超长时处理:配置了落盘目录就把完整输出写进文件,只保留短预览
// (头 2KB + 尾 1KB,中间给出路径与续读提示,模型按需用 read 分页读);否则只保留头尾。
// 写盘失败退回纯截断。预览长度常量与 eicode-compact 的 L1 预算保持一致。
func (r *Registry) limitResult(toolName, s string) (content, spill string) {
	const head, tail = 2 << 10, 1 << 10
	if len(s) <= MaxResultBytes {
		return s, ""
	}
	omitted, total := len(s)-head-tail, len(s)
	if dir := r.SpillDir(); dir != "" {
		if path, err := writeSpill(dir, toolName, s); err == nil {
			return s[:head] + fmt.Sprintf(prompts.ToolResultSpilled, omitted, total, path) + s[len(s)-tail:], path
		}
	}
	return s[:head] + fmt.Sprintf(prompts.ToolResultTruncated, omitted, total) + s[len(s)-tail:], ""
}

// writeSpill 把完整输出写到 <dir>/<tool>-<纳秒时间戳>.txt(0600);目录不存在则创建。
func writeSpill(dir, toolName, content string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	safe := IdentifierOf(toolName)
	path := filepath.Join(dir, fmt.Sprintf("%s-%d.txt", safe, time.Now().UnixNano()))
	return path, os.WriteFile(path, []byte(content), 0o600)
}

// IdentifierOf 工具名里非 [A-Za-z0-9_-] 的字符换成 _(用于文件名)。
func IdentifierOf(name string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			return r
		}
		return '_'
	}, name)
}

// truncateResult 兜底截断:保留短预览(头 2KB + 尾 1KB),中间省略标记(不落盘的调用点使用)。
func truncateResult(s string) string {
	const head, tail = 2 << 10, 1 << 10
	if len(s) <= MaxResultBytes {
		return s
	}
	return s[:head] + fmt.Sprintf(prompts.ToolResultTruncated, len(s)-head-tail, len(s)) + s[len(s)-tail:]
}

// truncateTail 通用截断(尾部省略)。
func truncateTail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + prompts.ExcerptEllipsis
}
