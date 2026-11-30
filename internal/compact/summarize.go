// summarize.go L2 摘要生成:构造无工具、无思考的摘要请求,解析 <analysis>/<summary>,
// 摘要请求自身超限时按轮次分组丢弃最旧组重试。
package compact

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"eicode/internal/llm"
	"eicode/internal/prompts"
)

// ErrEmptySummary 模型返回了空的摘要正文。
var ErrEmptySummary = errors.New("摘要正文为空")

// MaxOverflowRetries 摘要请求超限时的最大重试次数(第 4 步)。
const MaxOverflowRetries = 3

// summaryTimeout 单次摘要请求的总超时。
const summaryTimeout = 5 * time.Minute

// Summarizer 生成摘要的依赖。
type Summarizer struct {
	Provider llm.Provider
}

// Summary 一次成功摘要的产物。
type Summary struct {
	Text  string // <summary> 正文(不含 <analysis> 草稿)
	Usage llm.Usage
}

// ────────────────────────────── 超限错误识别 ──────────────────────────────

// overflowPatterns 上下文超限错误的特征(三家协议与常见兼容端点)。
var overflowPatterns = []string{
	"prompt_too_long", "context_length_exceeded", "maximum context length",
	"context window", "context length", "too many tokens", "input length and",
	"exceeds the model",
}

// IsOverflowErr 判断错误是否为上下文超限(用于响应式压缩与摘要降级)。
func IsOverflowErr(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	for _, p := range overflowPatterns {
		if strings.Contains(s, p) {
			return true
		}
	}
	return false
}

// ────────────────────────────── 摘要解析 ──────────────────────────────

// analysisRe 匹配 <analysis>...</analysis>(解析时整体丢弃)。
var analysisRe = regexp.MustCompile(`(?s)<analysis>.*?</analysis>`)

// ExtractSummary 从模型输出里提取正式摘要:丢弃 <analysis> 草稿,只取 <summary>正文;
// 无标签时按回退规则接受非空文本。
func ExtractSummary(out string) (string, error) {
	s := analysisRe.ReplaceAllString(out, "")
	if i := strings.Index(s, "<summary>"); i >= 0 {
		s = s[i+len("<summary>"):]
		if j := strings.Index(s, "</summary>"); j >= 0 {
			s = s[:j]
		}
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", ErrEmptySummary
	}
	return s, nil
}

// ────────────────────────────── 摘要请求与降级重试 ──────────────────────────────

// Generate 对旧段消息生成摘要;失败返回 error(调用方按熔断计数)。
// focus 非空时为手动 /compact 附带的压缩说明:附进摘要请求,每次降级重试都继续携带;
// 只影响这一次摘要,不进入历史或持久化记录。
func (s *Summarizer) Generate(ctx context.Context, old []llm.Message, focus ...string) (*Summary, error) {
	if len(old) == 0 {
		return nil, errors.New("没有可摘要的消息")
	}
	ctx, cancel := context.WithTimeout(ctx, summaryTimeout)
	defer cancel()
	rounds := SplitIntoRounds(old)
	if len(rounds) == 0 {
		return nil, errors.New("没有可摘要的消息")
	}

	// 降级链路:按轮次分组 → 丢弃最旧的组 → 重试,最多 MaxOverflowRetries 次;
	// 仍超限则再丢弃剩余组数的 20%(向上取整,至少 1 组)后重试。
	k := 0 // 已丢弃的轮次组数
	for attempt := 0; ; attempt++ {
		cur := trimToCompleteRounds(old[rounds[k].start:])
		if len(cur) == 0 {
			return nil, errors.New("没有可摘要的消息")
		}
		res, err := s.generateOnce(ctx, cur, focus...)
		if err == nil {
			return res, nil
		}
		if !IsOverflowErr(err) || ctx.Err() != nil {
			return nil, err
		}
		if attempt >= MaxOverflowRetries {
			// 第 5 步:再丢弃剩余的 20%(向上取整,至少 1 组)
			remaining := len(rounds) - k
			drop := max(1, (remaining+4)/5)
			if k+drop >= len(rounds) {
				return nil, err
			}
			k += drop
			continue
		}
		if k+1 >= len(rounds) {
			return nil, err
		}
		k++
	}
}

// generateOnce 发起一次摘要请求并解析结果。
func (s *Summarizer) generateOnce(ctx context.Context, old []llm.Message, focus ...string) (*Summary, error) {
	req := llm.Request{
		History:  buildSummaryInput(old, focus...),
		System:   prompts.CompactSystemPrompt,
		Tools:    nil, // 首尾双重禁工具之外,声明层也不给工具
		Thinking: nil, // 关闭思考:用 <analysis> 草稿替代
	}
	stream, err := s.Provider.Stream(ctx, req)
	if err != nil {
		return nil, err
	}
	var text strings.Builder
	var done *llm.Event
	for ev := range stream {
		switch ev.Kind {
		case llm.EventTextDelta:
			text.WriteString(ev.Text)
		case llm.EventDone:
			e := ev
			done = &e
		case llm.EventError:
			return nil, ev.Err
		}
	}
	if done == nil {
		return nil, errors.New("摘要流没有完成信号")
	}
	out := text.String()
	if out == "" && done.Message != nil {
		out = done.Message.Text()
	}
	summary, err := ExtractSummary(out)
	if err != nil {
		return nil, err
	}
	return &Summary{Text: summary, Usage: done.Usage}, nil
}

// buildSummaryInput 把待摘要的旧段作为一条 user 消息交给模型(附摘要指令与可选的压缩说明)。
func buildSummaryInput(old []llm.Message, focus ...string) []llm.Message {
	f := ""
	if len(focus) > 0 {
		f = focus[0]
	}
	return []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: prompts.CompactUserPrompt(transcript(old), f)}}}}
}

// transcript 把旧段消息渲染为纯文本转录(角色 + 内容),供摘要模型阅读。
func transcript(msgs []llm.Message) string {
	var b strings.Builder
	for _, m := range msgs {
		switch m.Role {
		case llm.RoleUser:
			b.WriteString("[USER]\n")
		case llm.RoleAssistant:
			b.WriteString("[ASSISTANT]\n")
		}
		for _, blk := range m.Blocks {
			switch blk.Kind {
			case llm.BlockText, llm.BlockThinking:
				if blk.Text != "" {
					b.WriteString(blk.Text)
					b.WriteString("\n")
				}
			case llm.BlockToolUse:
				if tu := blk.ToolUse; tu != nil {
					fmt.Fprintf(&b, "[TOOL_USE %s] %s\n", tu.Name, string(tu.Input))
				}
			case llm.BlockToolResult:
				if tr := blk.ToolResult; tr != nil {
					fmt.Fprintf(&b, "[TOOL_RESULT %s%s] %s\n", tr.Name, errSuffix(tr.IsError), tr.Content)
				}
			}
		}
	}
	return b.String()
}

func errSuffix(isErr bool) string {
	if isErr {
		return " error"
	}
	return ""
}

// trimToCompleteRounds 修整切片:起点不是孤立 tool_result,终点不是未配对的 tool_use。
func trimToCompleteRounds(msgs []llm.Message) []llm.Message {
	for len(msgs) > 0 && isToolResultMessage(msgs[0]) {
		msgs = msgs[1:]
	}
	n := len(msgs)
	for n > 0 && hasToolUse(msgs[n-1]) {
		n--
	}
	return msgs[:n]
}
