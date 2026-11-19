// Package openairesponses 实现 OpenAI 新版 Responses API(/v1/responses)适配器,
// 思考展示为官方 reasoning summary。映射权威见 internal/llm/SPEC.md。
package openairesponses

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

func (p *Provider) Name() string { return "openai-responses" }

type contentPart struct {
	Type string `json:"type"` // input_text | output_text
	Text string `json:"text"`
}
type inputItem struct {
	Role    string        `json:"role"`
	Content []contentPart `json:"content"`
}
type reasoningCfg struct {
	Effort  string `json:"effort"`
	Summary string `json:"summary"`
}
type request struct {
	Model     string        `json:"model"`
	Input     []inputItem   `json:"input"`
	Stream    bool          `json:"stream"`
	Store     bool          `json:"store"`
	Reasoning *reasoningCfg `json:"reasoning,omitempty"`
}

// effort 折算:budget<4096→low、<16384→medium、其余 high(见 SPEC)。
func effort(budget uint) string {
	switch {
	case budget < 4096:
		return "low"
	case budget < 16384:
		return "medium"
	default:
		return "high"
	}
}

// SSE 事件体只解析关心的字段;type 区分事件种类。
type sseEvent struct {
	Type  string `json:"type"`
	Delta string `json:"delta"` // output_text.delta / reasoning_summary_text.delta / reasoning_text.delta
	// response.completed / response.failed / response.incomplete
	Response struct {
		Usage *struct {
			InputTokens  uint64 `json:"input_tokens"`
			OutputTokens uint64 `json:"output_tokens"`
			InputTokensDetail *struct {
				CachedTokens uint64 `json:"cached_tokens"`
			} `json:"input_tokens_details"`
		} `json:"usage"`
		Error *respError `json:"error"`
	} `json:"response"`
	// 顶层 error 事件
	Err *respError `json:"error"`
}

type respError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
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

	items := make([]inputItem, 0, len(req.History))
	for _, m := range llm.HistoryTextOnly(req.History) {
		if m.Text() == "" {
			continue
		}
		part := "input_text"
		if m.Role == llm.RoleAssistant {
			part = "output_text"
		}
		items = append(items, inputItem{
			Role:    string(m.Role),
			Content: []contentPart{{Type: part, Text: m.Text()}},
		})
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("历史为空")
	}

	body := request{
		Model:  model,
		Input:  items,
		Stream: true,
		Store:  false,
	}
	if think != nil {
		body.Reasoning = &reasoningCfg{Effort: effort(think.BudgetTokens), Summary: "auto"}
	}

	ch := make(chan llm.Event, 16)
	go func() {
		defer close(ch)
		start := time.Now()

		var usage llm.Usage
		agg := llm.NewAggregator()
		streamErr := false // 流内错误后不再发 Done(契约:Error 后仅关 channel)

		err := llm.HTTP{
			URL:     p.baseURL + "/v1/responses",
			Headers: map[string]string{"Authorization": "Bearer " + p.apiKey},
			Body:    body,
		}.DoSSE(ctx, func(_, data string) {
			var ev sseEvent
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				return
			}
			switch ev.Type {
			case "response.output_text.delta":
				agg.AddText(ev.Delta)
				send(ctx, ch, llm.Event{Kind: llm.EventTextDelta, Text: ev.Delta})
			case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
				agg.AddThinking(ev.Delta)
				send(ctx, ch, llm.Event{Kind: llm.EventThinkingDelta, Text: ev.Delta})
			case "response.completed":
				if u := ev.Response.Usage; u != nil {
					usage.InputTokens = u.InputTokens
					usage.OutputTokens = u.OutputTokens
					if u.InputTokensDetail != nil {
						usage.CachedTokens = u.InputTokensDetail.CachedTokens
					}
				}
			case "response.failed":
				streamErr = true
				e := ev.Response.Error
				if e == nil {
					e = &respError{Code: "failed", Message: "未知错误"}
				}
				send(ctx, ch, llm.Event{Kind: llm.EventError, Err: fmt.Errorf("responses: %s: %s", e.Code, e.Message)})
			case "error":
				if ev.Err != nil {
					streamErr = true
					send(ctx, ch, llm.Event{Kind: llm.EventError, Err: fmt.Errorf("responses: %s: %s", ev.Err.Code, ev.Err.Message)})
				}
			default:
				// 其余事件忽略(已由 scanSSE 记入开发日志)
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
