// Package llm 定义 EiCode 对所有大模型协议的统一抽象。
// 契约与不变式的权威定义见本目录 SPEC.md。
package llm

import "context"

// Role 会话角色。
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// BlockKind 消息内容块种类:思考 | 正文。
type BlockKind int

const (
	BlockThinking BlockKind = iota
	BlockText
)

// Block 顺序保留的内容块;思考块仅用于展示,不入历史。
type Block struct {
	Kind BlockKind
	Text string
}

// Message 一条消息:角色 + 有序内容块。
type Message struct {
	Role   Role
	Blocks []Block
}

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

// TextOnly 剔除思考块,用于下一轮请求的历史重建(架构决策)。
func (m Message) TextOnly() Message {
	out := Message{Role: m.Role}
	for _, b := range m.Blocks {
		if b.Kind == BlockText {
			out.Blocks = append(out.Blocks, b)
		}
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

// ThinkingOpts 思考模式请求参数。
type ThinkingOpts struct {
	BudgetTokens uint
}

// Request 一次流式请求。
type Request struct {
	Model    string    // 空则用 Provider 构造时的默认模型
	History  []Message // 完整多轮历史,末条通常为本轮用户输入
	Thinking *ThinkingOpts
}

// Usage 用量与耗时。
type Usage struct {
	InputTokens  uint64
	OutputTokens uint64
	CachedTokens uint64
	ElapsedMS    int64
}

// EventKind 归一化事件种类。
type EventKind int

const (
	EventThinkingDelta EventKind = iota // 思考增量
	EventTextDelta                      // 正文增量
	EventDone                           // 完成,附 Usage 与聚合的助手消息
	EventError                          // 流中错误
)

// Event 归一化事件:适配器把各家 SSE 映射到这四种。
type Event struct {
	Kind    EventKind
	Text    string   // delta 文本
	Usage   Usage    // Done
	Message *Message // Done:聚合出的本轮助手消息(含思考块,供存储展示)
	Err     error    // Error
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
	msg Message
}

// NewAggregator 新建一个助手消息聚合器。
func NewAggregator() *Aggregator {
	return &Aggregator{Message{Role: RoleAssistant}}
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

// Message 返回聚合出的消息。
func (a *Aggregator) Message() Message { return a.msg }
