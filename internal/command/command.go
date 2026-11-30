// Package command 定义 EiCode 的斜杠命令:集中注册、解析、分发与发现。
//
// 命令分三类执行模式:
//   - Local:只读查询,结果以界面通知呈现;
//   - UI:通过控制接口改变界面或会话状态;
//   - Prompt:用预设内容和参数生成用户文本,走普通对话入口发送。
//
// 本包只依赖标准库:命令实现经 Env 接口触达会话、权限、记忆、MCP 等能力,
// 不认识终端渲染框架;键位、焦点与渲染由调用方(TUI)持有。
package command

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
)

// Mode 命令的执行类型。
type Mode int

const (
	// Local 只读查询,结果以界面通知呈现。
	Local Mode = iota
	// UI 通过控制接口改变界面或会话状态。
	UI
	// Prompt 生成预设提示词并作为普通用户消息发送。
	Prompt
)

// Spec 一条命令的定义。
type Spec struct {
	Name    string   // 规范名(不含前缀 /,单个词)
	Aliases []string // 别名,与规范名共用同一命名空间
	Desc    string   // 一句话描述(帮助与候选列表)
	Usage   string   // 用法行,如 "/mode <plan|default|strict|yolo>";空则取 "/"+Name
	Args    string   // 参数提示(帮助与候选列表用)
	Mode    Mode     // 执行类型
	Hidden  bool     // 隐藏:不进通用帮助、Tab 候选与常用提示;仍可显式输入
	Status  string   // 状态栏提示(空闲时展示);空则不展示
	// Validate 检查参数语法并返回已解析的参数;返回 error 表示参数不合法,
	// 分发器会提示用法并把原草稿作为普通对话发送。nil 表示处理函数收到去两端空白的参数字符串。
	Validate func(args string) (any, error)
	// Run 仅用于 Local/UI 模式;v 为已解析的参数。
	Run func(env Env, v any)
	// Prompt 仅用于 Prompt 模式;用已解析的参数 v 生成用户文本。展开失败或结果为空白时只在界面提示。
	Prompt func(v any) (string, error)
}

// Env 命令实现可用的控制接口;由 TUI 适配,命令不依赖具体终端框架。
type Env interface {
	// Notice 在转录区追加一条仅界面可见的通知。
	Notice(text string)
	// Status 更新状态行。
	Status(s string)
	// Submit 把一段文本作为普通用户消息发送(走与手输相同的对话入口)。
	Submit(text string)
	// Commands 返回当前注册表(供 /help 等发现类命令使用)。
	Commands() *Registry
}

// ConflictError 注册时名称或别名冲突。
type ConflictError struct {
	Key    string   // 冲突的小写标识
	Owners []string // 占用该标识的命令规范名
}

func (e *ConflictError) Error() string {
	return fmt.Sprintf("命令标识冲突 %q: %s", e.Key, strings.Join(e.Owners, ", "))
}

// ErrInvalidArgs 参数不合法。
var ErrInvalidArgs = errors.New("参数不合法")

// Registry 命令注册表:完成注册后可并发查询。
type Registry struct {
	byKey map[string]*Entry
	order []string // 规范名的注册顺序
}

// Entry 注册表里的一条命令及其大小写折叠后的全部标识。
type Entry struct {
	Spec
	keys []string
}

// Keys 返回该命令的全部小写标识(规范名在前,别名按声明顺序)。
func (e *Entry) Keys() []string { return append([]string(nil), e.keys...) }

func (e *Entry) snapshot() *Entry {
	out := *e
	out.Aliases = slices.Clone(e.Aliases)
	out.keys = slices.Clone(e.keys)
	return &out
}

// Usage 返回用法行。
func (e *Entry) Usage() string {
	if e.Spec.Usage != "" {
		return e.Spec.Usage
	}
	return "/" + e.Name
}

// NewRegistry 创建空注册表。
func NewRegistry() *Registry {
	return &Registry{byKey: map[string]*Entry{}}
}

func foldKey(s string) (string, error) {
	if s == "" || strings.IndexFunc(s, unicode.IsSpace) >= 0 || strings.HasPrefix(s, "/") {
		return "", fmt.Errorf("非法命令标识 %q:应为不含空白、不带前缀 / 的单个词", s)
	}
	return strings.ToLower(s), nil
}

// Register 登记一条命令。Mode 决定唯一的处理函数;规范名与所有别名共用同一命名空间。
// 失败的那次注册不更新索引。
func (r *Registry) Register(s Spec) error {
	switch s.Mode {
	case Local, UI:
		if s.Run == nil || s.Prompt != nil {
			return fmt.Errorf("命令 %q 的 Local/UI 模式要求只提供 Run", s.Name)
		}
	case Prompt:
		if s.Prompt == nil || s.Run != nil {
			return fmt.Errorf("命令 %q 的 Prompt 模式要求只提供 Prompt", s.Name)
		}
	default:
		return fmt.Errorf("命令 %q 的执行类型无效: %d", s.Name, s.Mode)
	}
	name, err := foldKey(s.Name)
	if err != nil {
		return err
	}
	keys := []string{name}
	for _, a := range s.Aliases {
		k, err := foldKey(a)
		if err != nil {
			return err
		}
		keys = append(keys, k)
	}
	seen := map[string]bool{}
	for _, k := range keys {
		if seen[k] {
			return &ConflictError{Key: k, Owners: []string{name}}
		}
		seen[k] = true
		if owner, ok := r.byKey[k]; ok {
			return &ConflictError{Key: k, Owners: []string{owner.Name, name}}
		}
	}
	s.Aliases = slices.Clone(s.Aliases)
	e := &Entry{Spec: s, keys: keys}
	for _, k := range keys {
		r.byKey[k] = e
	}
	r.order = append(r.order, name)
	return nil
}

// MustRegister 登记命令,失败时 panic(用于内置命令的初始化)。
func (r *Registry) MustRegister(s Spec) {
	if err := r.Register(s); err != nil {
		panic(err)
	}
}

// Lookup 按标识(大小写不敏感)查找并返回命令副本。
func (r *Registry) Lookup(key string) (*Entry, bool) {
	e, ok := r.byKey[strings.ToLower(strings.TrimSpace(key))]
	if !ok {
		return nil, false
	}
	return e.snapshot(), true
}

// Visible 按注册顺序返回可见命令的副本(隐藏项除外)。
func (r *Registry) Visible() []*Entry {
	out := r.visible()
	for i, e := range out {
		out[i] = e.snapshot()
	}
	return out
}

func (r *Registry) visible() []*Entry {
	var out []*Entry
	for _, n := range r.order {
		if e := r.byKey[n]; e != nil && !e.Hidden {
			out = append(out, e)
		}
	}
	return out
}

// All 按注册顺序返回全部命令的副本(含隐藏)。
func (r *Registry) All() []*Entry {
	out := make([]*Entry, 0, len(r.order))
	for _, n := range r.order {
		out = append(out, r.byKey[n].snapshot())
	}
	return out
}

// ────────────────────────────── 解析 ──────────────────────────────

// Parsed 一条草稿的解析结果。
type Parsed struct {
	Raw    string // 原始草稿(未裁剪)
	Kind   DraftKind
	Text   string // Chat:发送正文(原样或去掉一个转义 /)
	CmdKey string // Command:大小写折叠后的命令标识
	Args   string // Command:命令名之后、去掉两端空白的参数原文
	NoArg  string // Command:错误参数提示为空时用于展示帮助的命令名
}

// DraftKind 草稿类别。
type DraftKind int

const (
	// DraftChat 普通对话(含 // 转义与未知命令回退)。
	DraftChat DraftKind = iota
	// DraftEmpty 全空白。
	DraftEmpty
	// DraftBareSlash 只有 "/"。
	DraftBareSlash
	// DraftCommand 已注册的命令名。
	DraftCommand
	// DraftUnknown 以 / 开头但不是已注册命令。
	DraftUnknown
)

// Parse 解析一条草稿。以第一个非空白字符判断前缀;命令名到第一个 Unicode 空白为止。
func Parse(r *Registry, draft string) Parsed {
	p := Parsed{Raw: draft, Text: draft}
	trimmed := strings.TrimLeftFunc(draft, unicode.IsSpace)
	if trimmed == "" {
		p.Kind = DraftEmpty
		return p
	}
	if trimmed[0] != '/' {
		return p
	}
	// 前导空白保留;只对前缀之后的正文判断。
	lead := draft[:len(draft)-len(trimmed)]
	raw := trimmed[1:]
	if strings.TrimSpace(raw) == "" {
		p.Kind = DraftBareSlash
		return p
	}
	if raw[0] == '/' {
		p.Text = lead + raw // 转义:只去掉第一个 /,其余原样
		return p
	}
	name, args := splitName(raw)
	key := strings.ToLower(name)
	if e, ok := r.byKey[key]; ok {
		p.Kind = DraftCommand
		p.CmdKey = e.keys[0]
		p.Args = strings.TrimSpace(args)
		return p
	}
	p.Kind = DraftUnknown
	p.CmdKey = key
	return p
}

// splitName 把 "/" 之后的正文切成命令名与剩余参数:名字到第一个 Unicode 空白为止。
func splitName(body string) (name, args string) {
	i := strings.IndexFunc(body, unicode.IsSpace)
	if i < 0 {
		return body, ""
	}
	return body[:i], body[i:]
}

// ────────────────────────────── 分发 ──────────────────────────────

// Outcome 一次分发的结果。
type Outcome struct {
	Sent   bool // 是否已作为普通对话发送(提示词展开或未知命令回退)
	Action bool // 是否执行了本地/界面动作
}

// Dispatch 解析并执行草稿。返回值告诉调用方是否已经发送了对话;
// 调用方据此决定是否还要自行渲染用户消息。
func Dispatch(r *Registry, env Env, draft string) Outcome {
	p := Parse(r, draft)
	switch p.Kind {
	case DraftEmpty:
		return Outcome{}
	case DraftBareSlash:
		env.Notice("输入 /help 查看可用命令")
		env.Status("输入 /help 查看可用命令")
		return Outcome{}
	case DraftChat:
		env.Submit(p.Text)
		return Outcome{Sent: true}
	case DraftUnknown:
		hint := "未知命令 /" + p.CmdKey + ",输入 /help 查看可用命令"
		env.Notice(hint)
		env.Status(hint)
		env.Submit(draft)
		return Outcome{Sent: true}
	}
	e := r.byKey[p.CmdKey]
	var v any = p.Args
	if e.Validate != nil {
		parsed, err := e.Validate(p.Args)
		if err != nil {
			hint := "用法: " + e.Usage()
			env.Notice(hint)
			env.Status(hint)
			env.Submit(draft)
			return Outcome{Sent: true}
		}
		v = parsed
	}
	if e.Mode == Prompt {
		text, err := e.Prompt(v)
		if err == nil && strings.TrimSpace(text) == "" {
			err = errors.New("提示词为空")
		}
		if err != nil {
			hint := fmt.Sprintf("/%s 展开提示词失败: %v", e.Name, err)
			env.Notice(hint)
			env.Status(hint)
			return Outcome{}
		}
		env.Submit(text)
		return Outcome{Sent: true}
	}
	e.Run(env, v)
	return Outcome{Action: true}
}
