// Package openairesponses 实现 OpenAI 新版 Responses API(/v1/responses)适配器,
// 思考展示为官方 reasoning summary,含 tool use 与 encrypted reasoning 回传。
// 映射权威见 internal/llm/SPEC.md。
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

func (p *Provider) Name() string { return "openai-responses" }

// wire 类型。input 为异构 item 数组(message / function_call / function_call_output /
// reasoning),用 json.RawMessage 透传以便 reasoning item 原样回传(剥 id)。
type contentPart struct {
	Type string `json:"type"` // input_text | output_text
	Text string `json:"text"`
}
type msgItem struct {
	Role    string        `json:"role"`
	Content []contentPart `json:"content"`
}
type functionCallItem struct {
	Type      string `json:"type"` // "function_call"
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}
type functionCallOutputItem struct {
	Type   string `json:"type"` // "function_call_output"
	CallID string `json:"call_id"`
	Output any    `json:"output"` // 文本,或带图片时的内容片段数组
}
type wireTool struct {
	Type        string          `json:"type"` // "function"
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
	Strict      bool            `json:"strict"`
}
type reasoningCfg struct {
	Effort  string `json:"effort"`
	Summary string `json:"summary"`
}
type request struct {
	Model           string            `json:"model"`
	Instructions    string            `json:"instructions,omitempty"`
	Input           []json.RawMessage `json:"input"`
	MaxOutputTokens int               `json:"max_output_tokens,omitempty"`
	Stream          bool              `json:"stream"`
	Store           bool              `json:"store"`
	Reasoning       *reasoningCfg     `json:"reasoning,omitempty"`
	Include         []string          `json:"include,omitempty"`
	Tools           []wireTool        `json:"tools,omitempty"`
	PromptCacheKey  string            `json:"prompt_cache_key,omitempty"` // 会话 id,提高自动前缀缓存的命中路由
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

// toolResultContent 函数调用输出的内容:没有图片时是纯文本;带图片时是内容片段数组
// (input_text 在前,input_image 的 data URL 在后)。
func toolResultContent(tr *llm.ToolResult) any {
	if len(tr.Images) == 0 {
		return tr.Content
	}
	parts := []any{}
	if tr.Content != "" {
		parts = append(parts, map[string]any{"type": "input_text", "text": tr.Content})
	}
	for _, img := range tr.Images {
		parts = append(parts, map[string]any{"type": "input_image", "image_url": img.DataURL()})
	}
	return parts
}

// toItems 内部消息 → input items(一条消息可展开多条)。
// 政策:思考块仅当带 Signature(encrypted reasoning item)时回传(剥 id);
// 明文思考文本不回传;tool_use → function_call;tool_result → function_call_output。
func toItems(m llm.Message) []json.RawMessage {
	var out []json.RawMessage
	appendMsg := func(role, partType, text string) {
		out = append(out, mustJSON(msgItem{Role: role, Content: []contentPart{{Type: partType, Text: text}}}))
	}
	switch m.Role {
	case llm.RoleUser:
		var text string
		for _, b := range m.Blocks {
			switch b.Kind {
			case llm.BlockText:
				text += b.Text
			case llm.BlockToolResult:
				out = append(out, mustJSON(functionCallOutputItem{
					Type: "function_call_output", CallID: b.ToolResult.ToolID, Output: toolResultContent(b.ToolResult),
				}))
			}
		}
		if text != "" {
			appendMsg("user", "input_text", text)
		}
	case llm.RoleAssistant:
		var text string
		for _, b := range m.Blocks {
			switch b.Kind {
			case llm.BlockText:
				text += b.Text
			case llm.BlockThinking:
				if raw := replayReasoning(b.Signature); raw != nil {
					out = append(out, raw)
				}
			case llm.BlockToolUse:
				args := string(b.ToolUse.Input)
				if args == "" {
					args = "{}"
				}
				out = append(out, mustJSON(functionCallItem{
					Type: "function_call", CallID: b.ToolUse.ID, Name: b.ToolUse.Name, Arguments: args,
				}))
			}
		}
		if text != "" {
			appendMsg("assistant", "output_text", text)
		}
	}
	return out
}

// replayReasoning 校验并剥离 reasoning item 的 id(store:false 下 rs_ id 无效,pi #3369);
// 无 encrypted_content 且 summary 无文本的 item 跳过(pi #2156 同款护栏)。
func replayReasoning(sig string) json.RawMessage {
	if sig == "" {
		return nil
	}
	var item map[string]json.RawMessage
	if err := json.Unmarshal([]byte(sig), &item); err != nil {
		return nil
	}
	if t, ok := item["type"]; !ok || string(t) != `"reasoning"` {
		return nil
	}
	hasContent := false
	if ec, ok := item["encrypted_content"]; ok && len(ec) > 2 {
		hasContent = true
	}
	if !hasContent {
		if sum, ok := item["summary"]; ok && containsSummaryText(sum) {
			hasContent = true
		}
	}
	if !hasContent {
		return nil
	}
	delete(item, "id")
	out, err := json.Marshal(item)
	if err != nil {
		return nil
	}
	return out
}

// containsSummaryText 判断 summary 数组是否有带文本的条目。
func containsSummaryText(summary json.RawMessage) bool {
	var entries []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(summary, &entries) != nil {
		return false
	}
	for _, e := range entries {
		if e.Text != "" {
			return true
		}
	}
	return false
}

// SSE 事件体只解析关心的字段;type 区分事件种类。
type sseEvent struct {
	Type  string `json:"type"`
	Delta string `json:"delta"` // output_text.delta / reasoning_summary_text.delta / function_call_arguments.delta
	// response.output_item.added / response.output_item.done
	Item *struct {
		Type   string `json:"type"`
		ID     string `json:"id"`
		CallID string `json:"call_id"`
		Name   string `json:"name"`
	} `json:"item"`
	ItemID string `json:"item_id"` // function_call_arguments.delta
	// response.completed / response.failed / response.incomplete
	Response struct {
		Usage *struct {
			InputTokens       uint64 `json:"input_tokens"`
			OutputTokens      uint64 `json:"output_tokens"`
			InputTokensDetail *struct {
				CachedTokens uint64 `json:"cached_tokens"`
			} `json:"input_tokens_details"`
		} `json:"usage"`
		Error             *respError        `json:"error"`
		Output            []json.RawMessage `json:"output"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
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

	items := make([]json.RawMessage, 0, len(req.History)+len(req.Prefix))
	for _, m := range llm.WithPrefix(req.Prefix, req.History) {
		items = append(items, toItems(m)...)
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("历史为空")
	}

	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = p.maxTokens
	}

	body := request{
		Model:           model,
		Instructions:    req.System,
		Input:           items,
		MaxOutputTokens: maxTokens,
		Stream:          true,
		Store:           false,
		PromptCacheKey:  req.CacheKey,
	}
	var tools []wireTool
	for _, td := range req.Tools {
		schema := td.Schema
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object"}`)
		}
		tools = append(tools, wireTool{
			Type: "function", Name: td.Name, Description: td.Description, Parameters: schema, Strict: false,
		})
	}
	body.Tools = tools
	if think != nil {
		body.Reasoning = &reasoningCfg{Effort: effort(think.BudgetTokens), Summary: "auto"}
		body.Include = []string{"reasoning.encrypted_content"}
	}

	ch := make(chan llm.Event, 16)
	go func() {
		defer close(ch)
		start := time.Now()

		var usage llm.Usage
		agg := llm.NewAggregator()
		streamErr := false                // 流内错误后不再发 Done(契约:Error 后仅关 channel)
		itemToCall := map[string]string{} // item_id → call_id
		var completed, truncated bool
		var incompleteReason string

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
				send(ch, llm.Event{Kind: llm.EventTextDelta, Text: ev.Delta})
			case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
				agg.AddThinking(ev.Delta)
				send(ch, llm.Event{Kind: llm.EventThinkingDelta, Text: ev.Delta})
			case "response.output_item.added":
				if it := ev.Item; it != nil && it.Type == "function_call" {
					callID := it.CallID
					if callID == "" {
						callID = it.ID
					}
					if it.ID != "" {
						itemToCall[it.ID] = callID
					}
					agg.ToolUseStart(callID, it.Name)
				}
			case "response.function_call_arguments.delta":
				callID := ""
				if ev.ItemID != "" {
					callID = itemToCall[ev.ItemID]
				}
				if callID == "" {
					// 兜底:单工具调用场景直接用唯一已知 call_id
					for _, c := range itemToCall {
						callID = c
						break
					}
				}
				if callID != "" {
					agg.ToolUseInput(callID, ev.Delta)
				}
			case "response.completed":
				completed = true
				if u := ev.Response.Usage; u != nil {
					usage.InputTokens = u.InputTokens
					usage.OutputTokens = u.OutputTokens
					if u.InputTokensDetail != nil {
						usage.CachedTokens = u.InputTokensDetail.CachedTokens
					}
				}
				// 捕获 encrypted reasoning item:剥 id 后存入思考块 Signature,供下轮回传
				for _, raw := range ev.Response.Output {
					var head struct {
						Type string `json:"type"`
					}
					if json.Unmarshal(raw, &head) != nil || head.Type != "reasoning" {
						continue
					}
					if stripped := replayReasoning(string(raw)); stripped != nil {
						agg.EnsureThinkingSignature(string(stripped))
					}
				}
			case "response.incomplete":
				// response.completed 不是显式结束(可携带工具调用);
				// incomplete 才是服务商报告的截断,以 StopTruncated 归一化。
				truncated = true
				if ev.Response.IncompleteDetails != nil && ev.Response.IncompleteDetails.Reason != "" {
					incompleteReason = ev.Response.IncompleteDetails.Reason
				}
			case "response.failed":
				streamErr = true
				e := ev.Response.Error
				if e == nil {
					e = &respError{Code: "failed", Message: "未知错误"}
				}
				send(ch, llm.Event{Kind: llm.EventError, Err: fmt.Errorf("responses: %s: %s", e.Code, e.Message)})
			case "error":
				if ev.Err != nil {
					streamErr = true
					send(ch, llm.Event{Kind: llm.EventError, Err: fmt.Errorf("responses: %s: %s", ev.Err.Code, ev.Err.Message)})
				}
			default:
				// 其余事件忽略(已由 scanSSE 记入开发日志)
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
		stop := llm.StopUnspecified
		stopReason := ""
		if truncated {
			stop = llm.StopTruncated
			stopReason = incompleteReason
			if stopReason == "" {
				stopReason = "incomplete"
			}
		} else if !completed {
			stop = llm.StopTruncated
			stopReason = "eof"
		}
		msg := agg.Message()
		usage.ElapsedMS = time.Since(start).Milliseconds()
		send(ch, llm.Event{Kind: llm.EventDone, Usage: usage, Message: &msg, Stop: stop, StopReason: stopReason})
	}()
	return ch, nil
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage("null")
	}
	return b
}

// send 发送事件;channel 有界且上层必消费到关闭,取消后也不再丢弃
// (终止前的部分消息与错误必须送达)。
func send(ch chan<- llm.Event, ev llm.Event) {
	ch <- ev
}
