// session_summary.go 会话列表的后台语义摘要提示词:一次独立、无工具的请求,
// 只发有界的用户与助手正文;模型返回「标题行 + 空行 + 摘要段」。
package prompts

import "strings"

// SessionSummarySystem 摘要请求的系统指令。
const SessionSummarySystem = `You write a short title and a one-paragraph summary for a coding-assistant conversation, for display in a session list. Reply in the user's language. Output exactly this shape and nothing else:

Title: <at most 40 characters, no quotes>
<blank line>
<2–4 sentences: what the user wanted, what was decided or changed, and anything left open. Plain text, no lists, no code.>

Do not call tools. Do not invent details that are not in the conversation. Never include secrets, tokens, passwords, API keys, or raw file contents.`

// SessionSummaryUser 组装用户消息(正文已过滤凭证、有界)。
func SessionSummaryUser(text string) string {
	return "Conversation excerpts (user ↔ assistant, text only):\n\n" + strings.TrimSpace(text) + "\n\nWrite the title and summary now."
}

// ParseSessionSummary 解析模型输出;不合形状时标题为空、全文作为摘要。
func ParseSessionSummary(out string) (title, summary string) {
	out = strings.TrimSpace(out)
	if i := strings.Index(out, "```"); i >= 0 { // 容忍围栏
		out = strings.Map(func(r rune) rune {
			if r == '`' {
				return -1
			}
			return r
		}, out)
	}
	out = strings.TrimSpace(out)
	if strings.HasPrefix(strings.ToLower(out), "title:") {
		rest := out[len("title:"):]
		nl := strings.Index(rest, "\n")
		if nl < 0 {
			return strings.TrimSpace(rest), ""
		}
		return strings.TrimSpace(rest[:nl]), strings.TrimSpace(rest[nl+1:])
	}
	// 没有前缀:第一行当标题
	if nl := strings.Index(out, "\n"); nl >= 0 && nl <= 80 {
		return strings.TrimSpace(out[:nl]), strings.TrimSpace(out[nl+1:])
	}
	return "", out
}
