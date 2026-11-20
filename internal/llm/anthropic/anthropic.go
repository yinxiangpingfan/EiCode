// Package anthropic 实现 Anthropic Messages API(/v1/messages)适配器,
// 含 extended thinking 与 tool use。映射权威见 internal/llm/SPEC.md。
package anthropic

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"eicode/internal/config"
	"eicode/internal/llm"
)

const apiVersion = "2023-06-01"

type Provider struct {
	baseURL string
	apiKey  string
	model   string
	think   *llm.ThinkingOpts
}

func New(cfg *config.Config) *Provider {
	p := &Provider{
		baseURL: cfg.BaseURL,
		apiKey:  cfg.APIKey,
		model:   cfg.Model,
	}
	if cfg.Thinking.Enabled && cfg.Thinking.BudgetTokens > 0 {
		p.think = &llm.ThinkingOpts{BudgetTokens: cfg.Thinking.BudgetTokens}
	}
	return p
}

func (p *Provider) Name() string { return "anthropic" }

// wire 类型(仅本包可见)
type toolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type contentBlock struct {
	Type string `json:"type"` // text | thinking | redacted_thinking | tool_use | tool_result
	Text string `json:"text,omitempty"`
	// thinking
	Thinking   string `json:"thinking,omitempty"`
	Signature  string `json:"signature,omitempty"`
	Data       string `json:"data,omitempty"` // redacted_thinking 不透明载荷
	ID         string `json:"id,omitempty"`   // tool_use
	Name       string `json:"name,omitempty"` // tool_use
	Input      json.RawMessage `json:"input,omitempty"`
	ToolUseID  string `json:"tool_use_id,omitempty"` // tool_result
	Content    string `json:"content,omitempty"`     // tool_result 文本
	IsError    bool   `json:"is_error,omitempty"`
}

type wireMsg struct {
	Role    string         `json:"role"`
	Content []contentBlock `json:"content"`
}
type thinkingCfg struct {
	Type         string `json:"type"`
	BudgetTokens uint   `json:"budget_tokens"`
}
type request struct {
	Model     string       `json:"model"`
	MaxTokens uint         `json:"max_tokens"`
	Stream    bool         `json:"stream"`
	Messages  []wireMsg    `json:"messages"`
	Thinking  *thinkingCfg `json:"thinking,omitempty"`
	Tools     []toolDef    `json:"tools,omitempty"`
}

// toWire 内部消息 → anthropic wire。三段式思考块政策(权威见 SPEC):
// 带签名 thinking 原样回传;无签名(流中断等)降级为文本块,防兼容端点 400;
// redacted_thinking 以 Signature 载荷原样回传。
func toWire(m llm.Message) (wireMsg, bool) {
	wm := wireMsg{Role: string(m.Role)}
	for _, b := range m.Blocks {
		switch b.Kind {
		case llm.BlockThinking:
			switch {
			case b.Redacted:
				wm.Content = append(wm.Content, contentBlock{Type: "redacted_thinking", Data: b.Signature})
			case b.Signature == "":
				wm.Content = append(wm.Content, contentBlock{Type: "text", Text: b.Text})
			default:
				wm.Content = append(wm.Content, contentBlock{Type: "thinking", Thinking: b.Text, Signature: b.Signature})
			}
		case llm.BlockText:
			wm.Content = append(wm.Content, contentBlock{Type: "text", Text: b.Text})
		case llm.BlockToolUse:
			in := b.ToolUse.Input
			if len(in) == 0 {
				in = json.RawMessage("{}")
			}
			wm.Content = append(wm.Content, contentBlock{Type: "tool_use", ID: b.ToolUse.ID, Name: b.ToolUse.Name, Input: in})
		case llm.BlockToolResult:
			wm.Content = append(wm.Content, contentBlock{Type: "tool_result", ToolUseID: b.ToolResult.ToolID, Content: b.ToolResult.Content, IsError: b.ToolResult.IsError})
		}
	}
	return wm, len(wm.Content) > 0
}

type sseEvent struct {
	Type  string `json:"type"`
	Index int    `json:"index"`
	// message_start
	Message struct {
		Usage struct {
			InputTokens          uint64 `json:"input_tokens"`
			CacheReadInputTokens uint64 `json:"cache_read_input_tokens"`
		} `json:"usage"`
	} `json:"message"`
	// content_block_start
	ContentBlock *struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Name string `json:"name"`
		Data string `json:"data"`
	} `json:"content_block"`
	// content_block_delta
	Delta struct {
		Type          string `json:"type"`
		ThinkingDelta string `json:"thinking"`
		TextDelta     string `json:"text"`
		PartialJSON   string `json:"partial_json"`
		Signature     string `json:"signature"`
	} `json:"delta"`
	// message_delta
	Usage struct {
		OutputTokens uint64 `json:"output_tokens"`
	} `json:"usage"`
	// error
	Err struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

func (p *Provider) Stream(ctx context.Context, req llm.Request) (<-chan llm.Event, error) {
	model := req.Model
	if model == "" {
		model = p.model
	}
	think := req.Thinking
	if think == nil {
		think = p.think
	}

	maxTokens := uint(8192)
	var tc *thinkingCfg
	if think != nil {
		tc = &thinkingCfg{Type: "enabled", BudgetTokens: think.BudgetTokens}
		// 约束:max_tokens 必须大于 budget_tokens
		maxTokens = think.BudgetTokens + 8192
	}

	// 全量历史(思考块按三段式政策回传,不再统一剔除)
	msgs := make([]wireMsg, 0, len(req.History))
	for _, m := range req.History {
		if wm, ok := toWire(m); ok {
			msgs = append(msgs, wm)
		}
	}
	if len(msgs) == 0 {
		return nil, fmt.Errorf("历史为空")
	}

	var tools []toolDef
	for _, td := range req.Tools {
		schema := td.Schema
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object"}`)
		}
		tools = append(tools, toolDef{Name: td.Name, Description: td.Description, InputSchema: schema})
	}

	body := request{
		Model:     model,
		MaxTokens: maxTokens,
		Stream:    true,
		Messages:  msgs,
		Thinking:  tc,
		Tools:     tools,
	}

	ch := make(chan llm.Event, 16)
	go func() {
		defer close(ch)
		start := time.Now()

		var inTok, outTok, cachedTok uint64
		agg := llm.NewAggregator()
		var mu sync.Mutex     // onEvent 串行,仅防御性使用
		idxTool := map[int]string{} // content_block index → tool_use id
		streamErr := false    // 流内错误后不再发 Done(契约:Error 后仅关 channel)

		err := llm.HTTP{
			URL: p.baseURL + "/v1/messages",
			Headers: map[string]string{
				"x-api-key":         p.apiKey,
				"anthropic-version": apiVersion,
			},
			Body: body,
		}.DoSSE(ctx, func(_, data string) {
			var ev sseEvent
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			switch ev.Type {
			case "message_start":
				inTok = ev.Message.Usage.InputTokens
				cachedTok = ev.Message.Usage.CacheReadInputTokens
			case "content_block_start":
				if cb := ev.ContentBlock; cb != nil {
					switch cb.Type {
					case "tool_use":
						id := cb.ID
						if id == "" {
							id = fmt.Sprintf("index-%d", ev.Index)
						}
						idxTool[ev.Index] = id
						agg.ToolUseStart(id, cb.Name)
					case "redacted_thinking":
						agg.AddRedactedThinking(cb.Data)
					}
				}
			case "content_block_delta":
				switch ev.Delta.Type {
				case "thinking_delta":
					agg.AddThinking(ev.Delta.ThinkingDelta)
					send(ctx, ch, llm.Event{Kind: llm.EventThinkingDelta, Text: ev.Delta.ThinkingDelta})
				case "text_delta":
					agg.AddText(ev.Delta.TextDelta)
					send(ctx, ch, llm.Event{Kind: llm.EventTextDelta, Text: ev.Delta.TextDelta})
				case "input_json_delta":
					if id, ok := idxTool[ev.Index]; ok {
						agg.ToolUseInput(id, ev.Delta.PartialJSON)
					}
				case "signature_delta":
					if ev.Delta.Signature != "" {
						agg.SignLastThinking(ev.Delta.Signature)
					}
				}
			case "message_delta":
				if ev.Usage.OutputTokens > 0 {
					outTok = ev.Usage.OutputTokens // 最终 usage 以 message_delta 为准
				}
			case "message_stop":
				// 完成信号在 DoSSE 返回后统一发送
			case "error":
				streamErr = true
				send(ctx, ch, llm.Event{Kind: llm.EventError, Err: fmt.Errorf("anthropic: %s: %s", ev.Err.Type, ev.Err.Message)})
			}
		})
		if err != nil || streamErr {
			if err != nil {
				send(ctx, ch, llm.Event{Kind: llm.EventError, Err: err})
			}
			return
		}
		msg := agg.Message()
		send(ctx, ch, llm.Event{
			Kind: llm.EventDone,
			Usage: llm.Usage{
				InputTokens:  inTok,
				OutputTokens: outTok,
				CachedTokens: cachedTok,
				ElapsedMS:    time.Since(start).Milliseconds(),
			},
			Message: &msg,
		})
	}()
	return ch, nil
}

// send 非阻塞安全发送:ctx 取消时丢弃,避免泄漏 goroutine。
func send(ctx context.Context, ch chan<- llm.Event, ev llm.Event) {
	select {
	case ch <- ev:
	case <-ctx.Done():
	}
}
