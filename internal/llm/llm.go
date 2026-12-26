// Package llm 定义 EiCode 对所有大模型协议的统一抽象。
// 契约与不变式的权威定义见本目录 SPEC.md。
package llm

import (
	"context"
	"encoding/base64"
	"encoding/json"
)

// Role 会话角色。工具结果作为 user 角色消息回传(anthropic 语义;
// openai 系适配器将其转成各家要求的消息形态)。
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// BlockKind 消息内容块种类:思考 | 正文 | 工具调用 | 工具结果。
type BlockKind int

const (
	BlockThinking BlockKind = iota
	BlockText
	BlockToolUse
	BlockToolResult
)

// ToolUse 一次工具调用(assistant 消息内);Input 为参数 JSON。
type ToolUse struct {
	ID    string
	Name  string
	Input json.RawMessage
}

// ToolResult 工具执行结果(user 消息内的块);Content 为回灌文本。
type ToolResult struct {
	ToolID  string
	Name    string
	Content string
	IsError bool
	Diff    string `json:"-"` // Local display data; provider payloads use Content.
	// 决策证据(eicode 权限引擎):仅持久化与展示,不参与协议编码。
	PermRuleID string `json:"-"`
	PermReason string `json:"-"`
	// 嵌套调用记录(codemode 等复合工具内部调用其它工具):仅持久化与展示,不参与协议编码。
	Calls []NestedCall `json:"-"`
	// 超限结果的完整输出落盘路径:仅持久化与展示,不参与协议编码(路径已写在 Content 里)。
	Spill string `json:"-"`
	// 工具结果里的图片(MCP 工具返回的截图、图表):由各适配器编码成各家格式;
	// 回灌文本里对每张图片有一行占位说明。
	Images []Image `json:"-"`
}

// Image 工具结果里的一张图片(解码后的字节)。Path 是给用户打开的临时副本路径
// (也写进回灌文本),不参与协议编码。
type Image struct {
	MIMEType string
	Data     []byte
	Path     string `json:"-"`
}

// DataURL 图片的 data URL(适配器编码用)。
func (i Image) DataURL() string {
	return "data:" + i.MIMEType + ";base64," + base64.StdEncoding.EncodeToString(i.Data)
}

// NestedCall 复合工具内部的一次工具调用(展示与持久化用)。
type NestedCall struct {
	Name       string `json:"name"`
	Args       string `json:"args"`
	Result     string `json:"result"`
	IsError    bool   `json:"is_error,omitempty"`
	Rejected   bool   `json:"rejected,omitempty"` // 被权限或用户拒绝
	PermRuleID string `json:"perm_rule,omitempty"`
	PermReason string `json:"perm_reason,omitempty"`
	ElapsedMS  int64  `json:"elapsed_ms"`
	Images     int    `json:"images,omitempty"` // 带回的图片数(本体在所属工具结果的 Images 里)
}

// Block 顺序保留的内容块。
// Signature 承载:anthropic thinking 签名 / responses encrypted reasoning item(JSON);
// Redacted 表示 anthropic redacted_thinking(数据在 Signature)。
type Block struct {
	Kind       BlockKind
	Text       string
	Signature  string
	Redacted   bool
	ToolUse    *ToolUse
	ToolResult *ToolResult
}

// Message 一条消息:角色 + 有序内容块。
// Origin 标记系统注入类消息("" = 真实用户输入;env=环境快照;reminder=运行时补充),
// 不参与协议编码,仅用于持久化与展示区分。
type Message struct {
	Role   Role
	Origin string
	Blocks []Block
}

// 消息来源标记(Origin)。
const (
	OriginEnv      = "env"      // 会话首条环境快照
	OriginReminder = "reminder" // system-reminder 运行时补充
	OriginContext  = "context"  // 会话级上下文(AGENTS.md 指令、记忆索引):仅请求可见,不入历史
)

// Text 块文本拼接(展示用)。
func (m Message) Text() string {
	s := ""
	for _, b := range m.Blocks {
		if b.Kind == BlockText {
			s += b.Text
		}
	}
	return s
}

// TextOnly 剔除思考块(正文与工具块保留),供 openai 系历史重建;
// anthropic 全量保留(带签名思考块必须回传),见各适配器。
func (m Message) TextOnly() Message {
	out := Message{Role: m.Role}
	for _, b := range m.Blocks {
		if b.Kind == BlockThinking {
			continue
		}
		out.Blocks = append(out.Blocks, b)
	}
	return out
}

// HistoryTextOnly 整段历史剔除思考块。
func HistoryTextOnly(h []Message) []Message {
	out := make([]Message, 0, len(h))
	for _, m := range h {
		out = append(out, m.TextOnly())
	}
	return out
}

// WithPrefix 返回请求用的消息序列:历史首条若是 <env> 环境快照,会话级前缀紧跟其后;
// 否则前缀在最前。不修改入参切片,前缀消息不进入原始历史下标。
func WithPrefix(prefix, history []Message) []Message {
	if len(prefix) == 0 {
		return history
	}
	out := make([]Message, 0, len(prefix)+len(history))
	head := 0
	if len(history) > 0 && history[0].Origin == OriginEnv {
		head = 1
		out = append(out, history[0])
	}
	out = append(out, prefix...)
	out = append(out, history[head:]...)
	return out
}

// ThinkingOpts 思考模式请求参数。
type ThinkingOpts struct {
	BudgetTokens uint
}

// ToolDef 中性工具定义;适配器负责转成各家 wire 格式。
type ToolDef struct {
	Name        string
	Description string
	Schema      json.RawMessage // 参数 JSON Schema
}

// Request 一次流式请求。
type Request struct {
	Model     string    // 空则用 Provider 构造时的默认模型
	Prefix    []Message // 会话级上下文(指令、记忆索引):排在 History 之前,不占原始历史下标、不参与压缩与持久化
	History   []Message // 完整多轮历史,末条通常为本轮用户输入
	Thinking  *ThinkingOpts
	Tools     []ToolDef // 空 = 不启用工具(纯对话)
	System    string    // 系统指令,经各家原生接口传递;不进持久化历史
	CacheKey  string    // 会话 id:anthropic 顶层 cache_control 自动缓存;OpenAI 系 prompt_cache_key,提高缓存路由命中
	MaxTokens int       // 单次输出 token 上限(0 = 由适配器/配置决定)
}

// Usage 用量与耗时。口径统一:InputTokens = 计费输入总量——
// anthropic 为 input+cache_read+cache_creation,OpenAI 系为 prompt_tokens(已含缓存命中);
// CachedTokens = 缓存读命中的部分;CacheWriteTokens = anthropic 缓存写入(OpenAI 系为 0)。
type Usage struct {
	InputTokens      uint64
	OutputTokens     uint64
	CachedTokens     uint64
	CacheWriteTokens uint64
	ElapsedMS        int64
}

// EventKind 归一化事件种类。
type EventKind int

const (
	EventThinkingDelta EventKind = iota // 思考增量
	EventTextDelta                      // 正文增量
	EventDone                           // 完成,附 Usage 与聚合的助手消息
	EventError                          // 流中错误
)

// StopKind 归一化响应结束状态(仅 EventDone 携带)。
// 正常的流完成标记不等于显式结束本轮。
type StopKind int

const (
	StopUnspecified StopKind = iota // 无显式信号
	StopEndTurn                     // 模型明确结束本回合
	StopToolUse                     // 因工具调用而停
	StopTruncated                   // 服务商报告截断，或无完成标记即断流
)

// Event 归一化事件:适配器把各家 SSE 映射到这四种。
type Event struct {
	Kind       EventKind
	Text       string   // delta 文本
	Usage      Usage    // Done
	Message    *Message // Done:聚合出的本轮助手消息(含思考块,供存储展示)
	Stop       StopKind // Done:结束信号
	StopReason string   // Done:原始结束/截断原因(如 length/max_tokens/max_output_tokens/content_filter/eof)
	Partial    bool     // Done:取消时尽力交付的部分消息(工具参数可能不完整)
	Err        error    // Error
}

// Provider 统一大模型后端接口;新增协议 = 实现此接口。
type Provider interface {
	Name() string
	// Stream 发起流式请求。返回的 error 仅指请求未能建立;
	// 流中错误以 EventError 传递;channel 必然被关闭。
	Stream(ctx context.Context, req Request) (<-chan Event, error)
}

// Aggregator 适配器共用:把 delta 流聚合成有序 Blocks 的助手消息。
type Aggregator struct {
	msg       Message
	toolIndex map[string]int
}

// NewAggregator 新建一个助手消息聚合器。
func NewAggregator() *Aggregator {
	return &Aggregator{msg: Message{Role: RoleAssistant}}
}

// Add 追加一个增量;思考与正文各自聚块,顺序保留。
func (a *Aggregator) Add(kind BlockKind, text string) {
	if text == "" {
		return
	}
	n := len(a.msg.Blocks)
	if n > 0 && a.msg.Blocks[n-1].Kind == kind {
		a.msg.Blocks[n-1].Text += text
		return
	}
	a.msg.Blocks = append(a.msg.Blocks, Block{Kind: kind, Text: text})
}

// AddThinking 追加思考增量。
func (a *Aggregator) AddThinking(s string) { a.Add(BlockThinking, s) }

// AddText 追加正文增量。
func (a *Aggregator) AddText(s string) { a.Add(BlockText, s) }

// SignLastThinking 为最后一个思考块附加签名(anthropic signature_delta)。
func (a *Aggregator) SignLastThinking(sig string) {
	for i := len(a.msg.Blocks) - 1; i >= 0; i-- {
		if a.msg.Blocks[i].Kind == BlockThinking {
			a.msg.Blocks[i].Signature = sig
			return
		}
	}
}

// AddRedactedThinking 记录一个 redacted_thinking 块(anthropic;不透明数据存 Signature)。
func (a *Aggregator) AddRedactedThinking(data string) {
	a.msg.Blocks = append(a.msg.Blocks, Block{
		Kind: BlockThinking, Text: "[Reasoning redacted]", Signature: data, Redacted: true,
	})
}

// EnsureThinkingSignature 为首个未签名思考块补签名;没有思考块则追加一个空文本思考块
// (responses:reasoning item 在 completed 时整体到达,加密载荷存 Signature)。
func (a *Aggregator) EnsureThinkingSignature(sig string) {
	for i := range a.msg.Blocks {
		b := &a.msg.Blocks[i]
		if b.Kind == BlockThinking && !b.Redacted && b.Signature == "" {
			b.Signature = sig
			return
		}
	}
	a.msg.Blocks = append(a.msg.Blocks, Block{Kind: BlockThinking, Signature: sig})
}

// ToolUseStart 记录一个工具调用开始(anthropic content_block_start /
// openaichat 首个 tool_calls 片段 / responses function_call item)。
func (a *Aggregator) ToolUseStart(id, name string) {
	if a.toolIndex == nil {
		a.toolIndex = map[string]int{}
	}
	if _, ok := a.toolIndex[id]; ok {
		return
	}
	a.msg.Blocks = append(a.msg.Blocks, Block{
		Kind:    BlockToolUse,
		ToolUse: &ToolUse{ID: id, Name: name, Input: json.RawMessage(nil)},
	})
	a.toolIndex[id] = len(a.msg.Blocks) - 1
}

// ToolUseInput 追加某工具调用的参数 JSON 片段(流式分片拼接)。
func (a *Aggregator) ToolUseInput(id, fragment string) {
	if a.toolIndex == nil {
		return
	}
	i, ok := a.toolIndex[id]
	if !ok {
		return
	}
	tu := a.msg.Blocks[i].ToolUse
	tu.Input = json.RawMessage(string(tu.Input) + fragment)
}

// ToolUses 返回聚合出的全部工具调用(按出现顺序)。
func (a *Aggregator) ToolUses() []ToolUse {
	var out []ToolUse
	for _, b := range a.msg.Blocks {
		if b.Kind == BlockToolUse && b.ToolUse != nil {
			out = append(out, *b.ToolUse)
		}
	}
	return out
}

// Message 返回聚合出的消息。
func (a *Aggregator) Message() Message { return a.msg }
