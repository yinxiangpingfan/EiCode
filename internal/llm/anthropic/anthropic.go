// Package anthropic 实现 Anthropic Messages API(/v1/messages)适配器,
// 含 extended thinking 与 tool use。映射权威见 internal/llm/SPEC.md。
package anthropic

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"eicode/internal/config"
	"eicode/internal/llm"
)

const apiVersion = "2023-06-01"

type Provider struct {
	baseURL   string
	apiKey    string
	model     string
	maxTokens int
	think     *llm.ThinkingOpts
}

func New(cfg *config.Config) *Provider {
	p := &Provider{
		baseURL:   cfg.BaseURL,
		apiKey:    cfg.APIKey,
		model:     cfg.Model,
		maxTokens: cfg.MaxOutputTokens,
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
	Thinking  string          `json:"thinking,omitempty"`
	Signature string          `json:"signature,omitempty"`
	Data      string          `json:"data,omitempty"` // redacted_thinking 不透明载荷
	ID        string          `json:"id,omitempty"`   // tool_use
	Name      string          `json:"name,omitempty"` // tool_use
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"` // tool_result
	Content   any             `json:"content,omitempty"`     // tool_result:文本,或带图片时的内容块数组
	IsError   bool            `json:"is_error,omitempty"`
}

type wireMsg struct {
	Role    string         `json:"role"`
	Content []contentBlock `json:"content"`
}
type thinkingCfg struct {
	Type         string `json:"type"`
	BudgetTokens uint   `json:"budget_tokens"`
}
type cacheControlCfg struct {
	Type string `json:"type"` // "ephemeral":顶层自动缓存,断点由服务端管理
}
type request struct {
	Model        string           `json:"model"`
	MaxTokens    uint             `json:"max_tokens"`
	Stream       bool             `json:"stream"`
	System       string           `json:"system,omitempty"`
	Messages     []wireMsg        `json:"messages"`
	Thinking     *thinkingCfg     `json:"thinking,omitempty"`
	Tools        []toolDef        `json:"tools,omitempty"`
	CacheControl *cacheControlCfg `json:"cache_control,omitempty"` // 顶层自动缓存标记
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
			wm.Content = append(wm.Content, contentBlock{Type: "tool_result", ToolUseID: b.ToolResult.ToolID,
				Content: toolResultContent(b.ToolResult), IsError: b.ToolResult.IsError})
		}
	}
	return wm, len(wm.Content) > 0
}

// toolResultContent 工具结果的内容:没有图片时是纯文本(字节级不变,保缓存);
// 带图片时是内容块数组(文本块在前,base64 图片块在后)。
func toolResultContent(tr *llm.ToolResult) any {
	if len(tr.Images) == 0 {
		return tr.Content
	}
	parts := []any{}
	if tr.Content != "" {
		parts = append(parts, map[string]any{"type": "text", "text": tr.Content})
	}
	for _, img := range tr.Images {
		parts = append(parts, map[string]any{"type": "image", "source": map[string]any{
			"type": "base64", "media_type": img.MIMEType, "data": base64.StdEncoding.EncodeToString(img.Data)}})
	}
	return parts
}

type sseEvent struct {
	Type  string `json:"type"`
	Index int    `json:"index"`
	// message_start
	Message struct {
		Usage struct {
			InputTokens              uint64 `json:"input_tokens"`
			CacheReadInputTokens     uint64 `json:"cache_read_input_tokens"`
			CacheCreationInputTokens uint64 `json:"cache_creation_input_tokens"`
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
		StopReason    string `json:"stop_reason"` // message_delta.delta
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

	explicitMax := req.MaxTokens
	if explicitMax <= 0 {
		explicitMax = p.maxTokens
	}
	maxTokens := uint(8192)
	if explicitMax > 0 {
		maxTokens = uint(explicitMax)
	}
	var tc *thinkingCfg
	if think != nil {
		tc = &thinkingCfg{Type: "enabled", BudgetTokens: think.BudgetTokens}
		// 约束:max_tokens 必须大于 budget_tokens
		if explicitMax <= 0 || maxTokens <= think.BudgetTokens {
			maxTokens = think.BudgetTokens + 8192
		}
	}

	// 全量历史(思考块按三段式政策回传,不再统一剔除);会话级前缀紧跟 <env> 之后。
	msgs := make([]wireMsg, 0, len(req.History)+len(req.Prefix))
	for _, m := range llm.WithPrefix(req.Prefix, req.History) {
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
		Model:        model,
		MaxTokens:    maxTokens,
		Stream:       true,
		System:       req.System,
		Messages:     msgs,
		Thinking:     tc,
		Tools:        tools,
		CacheControl: &cacheControlCfg{Type: "ephemeral"}, // 前缀缓存:顶层自动模式
	}

	ch := make(chan llm.Event, 16)
	go func() {
		defer close(ch)
		start := time.Now()

		var inTok, outTok, cachedTok, cacheWriteTok uint64
		agg := llm.NewAggregator()
		var mu sync.Mutex           // onEvent 串行,仅防御性使用
		idxTool := map[int]string{} // content_block index → tool_use id
		streamErr := false          // 流内错误后不再发 Done(契约:Error 后仅关 channel)
		stop := llm.StopUnspecified
		stopReason := ""
		completed := false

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
				cacheWriteTok = ev.Message.Usage.CacheCreationInputTokens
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
					send(ch, llm.Event{Kind: llm.EventThinkingDelta, Text: ev.Delta.ThinkingDelta})
				case "text_delta":
					agg.AddText(ev.Delta.TextDelta)
					send(ch, llm.Event{Kind: llm.EventTextDelta, Text: ev.Delta.TextDelta})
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
				if ev.Delta.StopReason != "" {
					stopReason = ev.Delta.StopReason
					stop = mapStopReason(ev.Delta.StopReason)
				}
			case "message_stop":
				completed = true
			case "error":
				streamErr = true
				send(ch, llm.Event{Kind: llm.EventError, Err: fmt.Errorf("anthropic: %s: %s", ev.Err.Type, ev.Err.Message)})
			}
		})
		if err != nil || streamErr {
			if err != nil {
				if ctx.Err() != nil {
					// 取消:尽力交付已聚合的部分消息(无结束信号),供上层落盘
					deliverPartial(ch, agg, inTok, outTok, cachedTok, cacheWriteTok, start)
					return
				}
				send(ch, llm.Event{Kind: llm.EventError, Err: err})
			}
			return
		}
		if !completed {
			stop = llm.StopTruncated
			if stopReason == "" {
				stopReason = "eof"
			}
		}
		msg := agg.Message()
		send(ch, llm.Event{
			Kind: llm.EventDone,
			Usage: llm.Usage{
				// 口径统一:input 总量 = 未缓存 + 缓存读 + 缓存写(见 llm.Usage 注释)
				InputTokens:      inTok + cachedTok + cacheWriteTok,
				OutputTokens:     outTok,
				CachedTokens:     cachedTok,
				CacheWriteTokens: cacheWriteTok,
				ElapsedMS:        time.Since(start).Milliseconds(),
			},
			Message:    &msg,
			Stop:       stop,
			StopReason: stopReason,
		})
	}()
	return ch, nil
}

// mapStopReason anthropic stop_reason → 归一化结束信号。
// end_turn/stop_sequence/pause_turn/refusal = 明确不再继续;
// tool_use = 因工具而停;max_tokens = 截断。
func mapStopReason(s string) llm.StopKind {
	switch s {
	case "end_turn", "stop_sequence", "pause_turn", "refusal":
		return llm.StopEndTurn
	case "tool_use":
		return llm.StopToolUse
	case "max_tokens":
		return llm.StopTruncated
	}
	return llm.StopUnspecified
}

// deliverPartial 取消时尽力交付已聚合的部分消息(仅在有内容时)。
func deliverPartial(ch chan<- llm.Event, agg *llm.Aggregator, inTok, outTok, cachedTok, cacheWriteTok uint64, start time.Time) {
	msg := agg.Message()
	if len(msg.Blocks) == 0 {
		return
	}
	ch <- llm.Event{
		Kind: llm.EventDone,
		Usage: llm.Usage{
			InputTokens:      inTok + cachedTok + cacheWriteTok,
			OutputTokens:     outTok,
			CachedTokens:     cachedTok,
			CacheWriteTokens: cacheWriteTok,
			ElapsedMS:        time.Since(start).Milliseconds(),
		},
		Message: &msg,
		Partial: true,
	}
}

// send 发送事件;channel 有界且上层必消费到关闭,取消后也不再丢弃
// (终止前的部分消息与错误必须送达)。
func send(ch chan<- llm.Event, ev llm.Event) {
	ch <- ev
}
