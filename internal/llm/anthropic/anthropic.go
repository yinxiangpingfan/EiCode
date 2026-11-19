// Package anthropic 实现 Anthropic Messages API(/v1/messages)适配器,
// 含 extended thinking。映射权威见 internal/llm/SPEC.md。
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
type block struct {
	Type string `json:"type"`
	Text string `json:"text"`
}
type wireMsg struct {
	Role    string  `json:"role"`
	Content []block `json:"content"`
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
}

type sseEvent struct {
	Type string `json:"type"`
	// message_start
	Message struct {
		Usage struct {
			InputTokens         uint64 `json:"input_tokens"`
			CacheReadInputTokens uint64 `json:"cache_read_input_tokens"`
		} `json:"usage"`
	} `json:"message"`
	// content_block_delta
	Delta struct {
		Type          string `json:"type"`
		ThinkingDelta string `json:"thinking"`
		TextDelta     string `json:"text"`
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

	msgs := make([]wireMsg, 0, len(req.History))
	for _, m := range llm.HistoryTextOnly(req.History) {
		wm := wireMsg{Role: string(m.Role)}
		for _, b := range m.Blocks {
			wm.Content = append(wm.Content, block{Type: "text", Text: b.Text})
		}
		if len(wm.Content) == 0 {
			continue
		}
		msgs = append(msgs, wm)
	}
	if len(msgs) == 0 {
		return nil, fmt.Errorf("历史为空")
	}

	body := request{
		Model:     model,
		MaxTokens: maxTokens,
		Stream:    true,
		Messages:  msgs,
		Thinking:  tc,
	}

	ch := make(chan llm.Event, 16)
	go func() {
		defer close(ch)
		start := time.Now()

		var inTok, outTok, cachedTok uint64
		agg := llm.NewAggregator()
		var mu sync.Mutex // onEvent 串行,仅防御性使用
		streamErr := false // 流内错误后不再发 Done(契约:Error 后仅关 channel)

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
			case "content_block_delta":
				switch ev.Delta.Type {
				case "thinking_delta":
					agg.AddThinking(ev.Delta.ThinkingDelta)
					send(ctx, ch, llm.Event{Kind: llm.EventThinkingDelta, Text: ev.Delta.ThinkingDelta})
				case "text_delta":
					agg.AddText(ev.Delta.TextDelta)
					send(ctx, ch, llm.Event{Kind: llm.EventTextDelta, Text: ev.Delta.TextDelta})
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
