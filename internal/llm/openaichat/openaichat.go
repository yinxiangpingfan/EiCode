// Package openaichat 实现 OpenAI 旧版 Chat Completions 协议适配器,
// 思考展示按事实标准 delta.reasoning_content。映射权威见 internal/llm/SPEC.md。
package openaichat

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"eicode/internal/config"
	"eicode/internal/llm"
)

type Provider struct {
	baseURL string
	apiKey  string
	model   string
}

func New(cfg *config.Config) *Provider {
	return &Provider{baseURL: cfg.BaseURL, apiKey: cfg.APIKey, model: cfg.Model}
}

func (p *Provider) Name() string { return "openai" }

type wireMsg struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}
type streamOpts struct {
	IncludeUsage bool `json:"include_usage"`
}
type request struct {
	Model         string      `json:"model"`
	Messages      []wireMsg   `json:"messages"`
	Stream        bool        `json:"stream"`
	StreamOptions *streamOpts `json:"stream_options,omitempty"`
}

type chunk struct {
	Choices []struct {
		Delta struct {
			Content         string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     uint64 `json:"prompt_tokens"`
		CompletionTokens uint64 `json:"completion_tokens"`
		PromptTokensDetail *struct {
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
	for _, m := range llm.HistoryTextOnly(req.History) {
		if m.Text() == "" {
			continue
		}
		msgs = append(msgs, wireMsg{Role: string(m.Role), Content: m.Text()})
	}
	if len(msgs) == 0 {
		return nil, fmt.Errorf("历史为空")
	}
	body := request{
		Model:         model,
		Messages:      msgs,
		Stream:        true,
		StreamOptions: &streamOpts{IncludeUsage: true},
	}

	ch := make(chan llm.Event, 16)
	go func() {
		defer close(ch)
		start := time.Now()

		var usage llm.Usage
		agg := llm.NewAggregator()
		streamErr := false // 流内错误后不再发 Done(契约:Error 后仅关 channel)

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
