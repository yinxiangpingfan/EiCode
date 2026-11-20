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
	baseURL  string
	apiKey   string
	model    string
	deepseek bool // base_url 指向 DeepSeek:工具轮 assistant 消息需 reasoning_content 字段
}

func New(cfg *config.Config) *Provider {
	return &Provider{
		baseURL:  cfg.BaseURL,
		apiKey:   cfg.APIKey,
		model:    cfg.Model,
		deepseek: strings.Contains(strings.ToLower(cfg.BaseURL), "deepseek"),
	}
}

func (p *Provider) Name() string { return "openai" }

// wire 类型
type wireTool struct {
	Type     string          `json:"type"` // "function"
	Function wireToolFn      `json:"function"`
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
	Role    string         `json:"role"`
	Content any            `json:"content"` // string;assistant 纯工具调用时为 ""
	ToolCalls []wireToolCall `json:"tool_calls,omitempty"`   // assistant
	ToolCallID string       `json:"tool_call_id,omitempty"` // role=tool
	// DeepSeek 兼容:思考开启时工具轮 assistant 消息必须带 reasoning_content(空串即可);
	// 用指针保证空串也会出现在 wire 上。
	ReasoningContent *string `json:"reasoning_content,omitempty"`
}

type streamOpts struct {
	IncludeUsage bool `json:"include_usage"`
}
type request struct {
	Model         string      `json:"model"`
	Messages      []wireMsg   `json:"messages"`
	Stream        bool        `json:"stream"`
	StreamOptions *streamOpts `json:"stream_options,omitempty"`
	Tools         []wireTool  `json:"tools,omitempty"`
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
				out = append(out, wireMsg{Role: "tool", ToolCallID: b.ToolResult.ToolID, Content: b.ToolResult.Content})
			}
		}
		if text != "" {
			out = append(out, wireMsg{Role: "user", Content: text})
		}
	}
	return out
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
		PromptTokens        uint64 `json:"prompt_tokens"`
		CompletionTokens    uint64 `json:"completion_tokens"`
		PromptTokensDetail  *struct {
			CachedTokens uint64 `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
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
	msgs := make([]wireMsg, 0, len(req.History))
	for _, m := range req.History {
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

	body := request{
		Model:         model,
		Messages:      msgs,
		Stream:        true,
		StreamOptions: &streamOpts{IncludeUsage: true},
		Tools:         tools,
	}

	ch := make(chan llm.Event, 16)
	go func() {
		defer close(ch)
		start := time.Now()

		var usage llm.Usage
		agg := llm.NewAggregator()
		streamErr := false // 流内错误后不再发 Done(契约:Error 后仅关 channel)
		// delta.tool_calls 按 index 聚合:首个片段带 id/name,后续拼 arguments
		tcSeen := map[int]string{} // index → 工具调用 id

		err := llm.HTTP{
			URL:     p.baseURL + "/v1/chat/completions",
			Headers: map[string]string{"Authorization": "Bearer " + p.apiKey},
			Body:    body,
		}.DoSSE(ctx, func(_, data string) {
			if data == "[DONE]" {
				return
			}
			var c chunk
			if err := json.Unmarshal([]byte(data), &c); err != nil {
				return
			}
			if c.Err != nil {
				streamErr = true
				send(ctx, ch, llm.Event{Kind: llm.EventError, Err: fmt.Errorf("openai: %s: %s", c.Err.Type, c.Err.Message)})
				return
			}
			for _, choice := range c.Choices {
				if d := choice.Delta.ReasoningContent; d != "" {
					agg.AddThinking(d)
					send(ctx, ch, llm.Event{Kind: llm.EventThinkingDelta, Text: d})
				}
				if d := choice.Delta.Content; d != "" {
					agg.AddText(d)
					send(ctx, ch, llm.Event{Kind: llm.EventTextDelta, Text: d})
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
			}
		})
		if err != nil || streamErr {
			if err != nil {
				send(ctx, ch, llm.Event{Kind: llm.EventError, Err: err})
			}
			return
		}
		msg := agg.Message()
		usage.ElapsedMS = time.Since(start).Milliseconds()
		send(ctx, ch, llm.Event{Kind: llm.EventDone, Usage: usage, Message: &msg})
	}()
	return ch, nil
}

func send(ctx context.Context, ch chan<- llm.Event, ev llm.Event) {
	select {
	case ch <- ev:
	case <-ctx.Done():
	}
}
