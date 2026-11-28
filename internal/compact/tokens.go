// tokens.go Token 估算与窗口阈值。
package compact

import (
	"eicode/internal/llm"
)

// EstimateTokens 按字符数估算一段文本的 token 数(~4 chars/token)。
func EstimateTokens(s string) int {
	return (len(s) + charsPerToken - 1) / charsPerToken
}

// EstimateMessage 估算一条消息的 token 数:正文、思考、工具参数与结果都计入。
func EstimateMessage(m llm.Message) int {
	n := 0
	for _, b := range m.Blocks {
		switch b.Kind {
		case llm.BlockText, llm.BlockThinking:
			n += EstimateTokens(b.Text)
		case llm.BlockToolUse:
			if b.ToolUse != nil {
				n += EstimateTokens(string(b.ToolUse.Input))
			}
		case llm.BlockToolResult:
			if b.ToolResult != nil {
				n += EstimateTokens(b.ToolResult.Content)
			}
		}
	}
	return n
}

// EstimateHistory 估算整段历史的 token 数。
func EstimateHistory(h []llm.Message) int {
	n := 0
	for _, m := range h {
		n += EstimateMessage(m)
	}
	return n
}

// ────────────────────────────── 窗口与阈值 ──────────────────────────────

// Limits 一个模型的窗口与输出上限。
type Limits struct {
	ContextWindow int
	MaxOutput     int
}

// Normalized 返回补齐缺省值的副本(窗口与输出非正时用未知模型的默认值)。
func (l Limits) Normalized() Limits {
	out := l
	if out.ContextWindow <= 0 {
		out.ContextWindow = DefaultContextWindow
	}
	if out.MaxOutput <= 0 {
		out.MaxOutput = DefaultMaxOutput
	}
	return out
}

// Threshold 自动压缩的触发阈值:
// contextWindow - min(maxOutput, 32k) - 20k;小窗口至少保留 1/4 窗口可用(阈值不为负)。
func (l Limits) Threshold() int {
	l = l.Normalized()
	t := l.ContextWindow - min(l.MaxOutput, MaxReserveOutput) - ThresholdBuffer
	if t < l.ContextWindow/4 {
		t = l.ContextWindow / 4
	}
	return t
}
