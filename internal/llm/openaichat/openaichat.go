// Package openaichat 实现 OpenAI 旧版 Chat Completions 协议适配器,
// 思考展示按事实标准 delta.reasoning_content,含 tool use。
// 映射权威见 internal/llm/SPEC.md。
package openaichat

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"eicode/internal/config"
	"eicode/internal/llm"
)

type Provider struct {
	baseURL   string
	apiKey    string
	model     string
	maxTokens int
	deepseek  bool // base_url 指向 DeepSeek:工具轮 assistant 消息需 reasoning_content 字段
}

func New(cfg *config.Config) *Provider {
	return &Provider{
		baseURL:   cfg.BaseURL,
		apiKey:    cfg.APIKey,
		model:     cfg.Model,
		maxTokens: cfg.MaxOutputTokens,
		deepseek:  strings.Contains(strings.ToLower(cfg.BaseURL), "deepseek"),
	}
}

func (p *Provider) Name() string { return "openai" }

// wire 类型
type wireTool struct {
	Type     string     `json:"type"` // "function"
	Function wireToolFn `json:"function"`
}
type wireToolFn struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}
type wireToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"` // "function"
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"` // JSON 字符串
	} `json:"function"`
}

type wireMsg struct {
	Role       string         `json:"role"`
	Content    any            `json:"content"`                // string;assistant 纯工具调用时为 ""
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`   // assistant
	ToolCallID string         `json:"tool_call_id,omitempty"` // role=tool
	// DeepSeek 兼容:思考开启时工具轮 assistant 消息必须带 reasoning_content(空串即可);
	// 用指针保证空串也会出现在 wire 上。
	ReasoningContent *string `json:"reasoning_content,omitempty"`
}

type streamOpts struct {
	IncludeUsage bool `json:"include_usage"`
}
type request struct {
	Model          string      `json:"model"`
	Messages       []wireMsg   `json:"messages"`
	MaxTokens      int         `json:"max_tokens,omitempty"`
	Stream         bool        `json:"stream"`
	StreamOptions  *streamOpts `json:"stream_options,omitempty"`
	Tools          []wireTool  `json:"tools,omitempty"`
	PromptCacheKey string      `json:"prompt_cache_key,omitempty"` // 会话 id,提高自动前缀缓存的命中路由
}

// toWire 内部消息 → wire 消息(一条内部消息可能展开为多条)。
// 政策:思考块剔除不回传(openai 系无签名机制);
// user 消息里的 ToolResult 块转 role:"tool" 消息,须紧跟 assistant tool_calls。
func toWire(m llm.Message, deepseek bool) []wireMsg {
	m = m.TextOnly()
	var out []wireMsg
	switch m.Role {
	case llm.RoleAssistant:
		wm := wireMsg{Role: "assistant", Content: ""}
		text := ""
		for _, b := range m.Blocks {
			switch b.Kind {
			case llm.BlockText:
				text += b.Text
			case llm.BlockToolUse:
				var c wireToolCall
				c.ID = b.ToolUse.ID
				c.Type = "function"
				c.Function.Name = b.ToolUse.Name
				c.Function.Arguments = string(b.ToolUse.Input)
				if c.Function.Arguments == "" {
					c.Function.Arguments = "{}"
				}
				wm.ToolCalls = append(wm.ToolCalls, c)
			}
		}
		if text == "" && len(wm.ToolCalls) == 0 {
			return nil
		}
		wm.Content = text
		if deepseek && len(wm.ToolCalls) > 0 {
			empty := ""
			wm.ReasoningContent = &empty
		}
		out = append(out, wm)
	case llm.RoleUser:
		// tool 消息在前(紧跟上一条 assistant 的 tool_calls),文本消息在后
		var text string
		for _, b := range m.Blocks {
			switch b.Kind {
			case llm.BlockText:
				text += b.Text
			case llm.BlockToolResult:
				out = append(out, wireMsg{Role: "tool", ToolCallID: b.ToolResult.ToolID, Content: toolResultContent(b.ToolResult)})
			}
		}
		if text != "" {
			out = append(out, wireMsg{Role: "user", Content: text})
		}
	}
	return out
}

// toolResultContent 工具消息的内容:没有图片时是纯文本;带图片时是内容片段数组
// (text 在前,image_url 的 data URL 在后)。
func toolResultContent(tr *llm.ToolResult) any {
	if len(tr.Images) == 0 {
		return tr.Content
	}
	parts := []any{}
	if tr.Content != "" {
		parts = append(parts, map[string]any{"type": "text", "text": tr.Content})
	}
	for _, img := range tr.Images {
		parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": img.DataURL()}})
	}
	return parts
}

type chunk struct {
	Choices []struct {
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			ToolCalls        []struct {
				Index    *int   `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens       uint64 `json:"prompt_tokens"`
		CompletionTokens   uint64 `json:"completion_tokens"`
		PromptTokensDetail *struct {
			CachedTokens uint64 `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		// DeepSeek 官方端点字段(自动上下文缓存);无 prompt_tokens_details 时作为缓存读命中来源
		PromptCacheHitTokens uint64 `json:"prompt_cache_hit_tokens"`
	} `json:"usage"`
	Err *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

func (p *Provider) Stream(ctx context.Context, req llm.Request) (<-chan llm.Event, error) {
	model := req.Model
	if model == "" {
		model = p.model
	}
	msgs := make([]wireMsg, 0, len(req.History)+len(req.Prefix)+1)
	if req.System != "" {
		msgs = append(msgs, wireMsg{Role: "system", Content: req.System})
	}
	for _, m := range llm.WithPrefix(req.Prefix, req.History) {
		msgs = append(msgs, toWire(m, p.deepseek)...)
	}
	if len(msgs) == 0 {
		return nil, fmt.Errorf("历史为空")
	}

	var tools []wireTool
	for _, td := range req.Tools {
		schema := td.Schema
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object"}`)
		}
		t := wireTool{Type: "function"}
		t.Function.Name = td.Name
		t.Function.Description = td.Description
		t.Function.Parameters = schema
		tools = append(tools, t)
	}

	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = p.maxTokens
	}

	body := request{
		Model:          model,
		Messages:       msgs,
		MaxTokens:      maxTokens,
		Stream:         true,
		StreamOptions:  &streamOpts{IncludeUsage: true},
		Tools:          tools,
		PromptCacheKey: req.CacheKey,
	}

	ch := make(chan llm.Event, 16)
	go func() {
		defer close(ch)
		start := time.Now()

		var usage llm.Usage
		agg := llm.NewAggregator()
		streamErr := false // 流内错误后不再发 Done(契约:Error 后仅关 channel)
		finish := ""
		sawDone := false
		// delta.tool_calls 按 index 聚合:首个片段带 id/name,后续拼 arguments
		tcSeen := map[int]string{} // index → 工具调用 id

		err := llm.HTTP{
			URL:     p.baseURL + "/v1/chat/completions",
			Headers: map[string]string{"Authorization": "Bearer " + p.apiKey},
			Body:    body,
		}.DoSSE(ctx, func(_, data string) {
			if data == "[DONE]" {
				sawDone = true
				return
			}
			var c chunk
			if err := json.Unmarshal([]byte(data), &c); err != nil {
				return
			}
			if c.Err != nil {
				streamErr = true
				send(ch, llm.Event{Kind: llm.EventError, Err: fmt.Errorf("openai: %s: %s", c.Err.Type, c.Err.Message)})
				return
			}
			for _, choice := range c.Choices {
				if choice.FinishReason != nil && *choice.FinishReason != "" {
					finish = *choice.FinishReason
				}
				if d := choice.Delta.ReasoningContent; d != "" {
					agg.AddThinking(d)
					send(ch, llm.Event{Kind: llm.EventThinkingDelta, Text: d})
				}
				if d := choice.Delta.Content; d != "" {
					agg.AddText(d)
					send(ch, llm.Event{Kind: llm.EventTextDelta, Text: d})
				}
				for _, tc := range choice.Delta.ToolCalls {
					idx := 0
					if tc.Index != nil {
						idx = *tc.Index
					}
					id := tcSeen[idx]
					if id == "" {
						id = tc.ID
						if id == "" {
							id = fmt.Sprintf("call-%d", idx)
						}
						tcSeen[idx] = id
						agg.ToolUseStart(id, tc.Function.Name)
					}
					if tc.Function.Arguments != "" {
						agg.ToolUseInput(id, tc.Function.Arguments)
					}
				}
			}
			if c.Usage != nil {
				usage.InputTokens = c.Usage.PromptTokens
				usage.OutputTokens = c.Usage.CompletionTokens
				if c.Usage.PromptTokensDetail != nil {
					usage.CachedTokens = c.Usage.PromptTokensDetail.CachedTokens
				}
				if usage.CachedTokens == 0 {
					usage.CachedTokens = c.Usage.PromptCacheHitTokens // DeepSeek 方言
				}
			}
		})
		if err != nil || streamErr {
			if err != nil {
				if ctx.Err() != nil {
					// 取消:尽力交付已聚合的部分消息(无结束信号),供上层落盘
					if m := agg.Message(); len(m.Blocks) > 0 {
						usage.ElapsedMS = time.Since(start).Milliseconds()
						send(ch, llm.Event{Kind: llm.EventDone, Usage: usage, Message: &m, Partial: true})
					}
					return
				}
				send(ch, llm.Event{Kind: llm.EventError, Err: err})
			}
			return
		}
		stop := mapFinishReason(finish)
		stopReason := finish
		if finish == "" && !sawDone {
			stop = llm.StopTruncated
			stopReason = "eof"
		}
		msg := agg.Message()
		usage.ElapsedMS = time.Since(start).Milliseconds()
		send(ch, llm.Event{Kind: llm.EventDone, Usage: usage, Message: &msg, Stop: stop, StopReason: stopReason})
	}()
	return ch, nil
}

// mapFinishReason chat finish_reason → 归一化结束信号。
// stop = 明确结束;tool_calls/function_call = 因工具而停;
// length/content_filter = 服务商截断。
func mapFinishReason(s string) llm.StopKind {
	switch s {
	case "stop":
		return llm.StopEndTurn
	case "tool_calls", "function_call":
		return llm.StopToolUse
	case "length", "content_filter":
		return llm.StopTruncated
	}
	return llm.StopUnspecified
}

// send 发送事件;channel 有界且上层必消费到关闭,取消后也不再丢弃
// (终止前的部分消息与错误必须送达)。
func send(ch chan<- llm.Event, ev llm.Event) {
	ch <- ev
}
