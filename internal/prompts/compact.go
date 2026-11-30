// compact.go 上下文压缩文案:摘要 Prompt(首尾双重禁工具、先 <analysis> 后 <summary>、
// 九段固定结构)、压缩边界提示、摘要消息包裹。供 eicode-compact 使用。
package prompts

import (
	"fmt"
	"strings"
)

// CompactSystemPrompt 摘要请求的系统指令。开头即强调禁止调用任何工具。
const CompactSystemPrompt = `You are performing a CONTEXT COMPACTION for a coding assistant conversation. You MUST NOT call any tools — output plain text only. You will receive a transcript of an earlier part of the session and produce a structured summary that lets the assistant continue the work with full continuity. Do not add anything that is not supported by the transcript; when the transcript does not contain a detail, say so instead of guessing.`

// CompactUserPrompt 摘要请求的用户指令(含转录正文)。结尾再次强调禁止调用任何工具。
// focus 非空时(手动 /compact <压缩说明>)附上本次压缩重点:只引导模型优先提取有转录依据的相关信息,
// 九段结构与「全部用户消息」原文保留的要求不变。
func CompactUserPrompt(transcript, focus string) string {
	var focusBlock string
	if f := strings.TrimSpace(focus); f != "" {
		focusBlock = `Focus for this compaction: the user asked to prioritise the following. Within the nine sections, give more detail to parts of the transcript that relate to it. Do not invent anything the transcript does not contain; section 6 still lists every user message verbatim.

<focus>
` + f + `
</focus>

`
	}
	return `Your task is to create a detailed summary of the conversation so far, concentrating on the parts that matter for continuing the work. The transcript is between the <transcript> tags.

First, write your working notes inside <analysis>...</analysis>: go through the transcript chronologically and note what was asked, what was done, what failed and how it was fixed. This section is scratch work and will be discarded.

Then write the formal summary inside <summary>...</summary> with EXACTLY these nine numbered sections:

1. Primary Request and Intent: what the user asked for, in order, including any corrections and changes of direction.
2. Key Technical Concepts: frameworks, libraries, protocols, patterns and constraints that matter for the work.
3. Files and Code Sections: every file that was read, created or modified, with the relevant code snippets verbatim when they matter for continuing.
4. Errors and Fixes: each error that occurred and how it was resolved (or that it is still unresolved).
5. Problem Solving: problems investigated, decisions made and their rationale, and alternatives that were rejected.
6. All User Messages: list EVERY user message that is not a tool result, verbatim, in order. Do not paraphrase, merge or shorten them; this section is how the user's exact words are preserved.
7. Pending Tasks: tasks the user asked for that are not finished yet.
8. Current Work: what was being worked on immediately before this summary.
9. Optional Next Step: the next concrete step, if it follows directly from the transcript.

Rules: be precise and concrete; quote exact paths, identifiers, error messages and commands; prefer bullet points; write in the language the user used. Do not call any tools. Output only the <analysis> and <summary> blocks.

` + focusBlock + `<transcript>
` + strings.TrimSpace(transcript) + `
</transcript>

Reminder: do not call any tools; respond with text only.`
}

// NoticeCompactBoundary 压缩后紧随摘要的边界提示。
const NoticeCompactBoundary = `The conversation above this point was replaced by a summary (older messages were compacted to free context space). The summary may omit details or code. Before relying on any file contents, function signatures or command outputs, re-read them with the read tool — never reconstruct code or facts from the summary alone. The user's recent messages below are preserved verbatim.`

// CompactBoundarySummary 把正式摘要包裹为进入历史的那条消息(声明它是摘要,不是用户输入)。
func CompactBoundarySummary(summary string) string {
	return "<system-reminder>\n" + reminderHeader + "\n\n" +
		"This message contains a summary of the earlier conversation (context compaction). Treat it as reference material about the past, not as a request to answer.\n\n" +
		"<summary>\n" + strings.TrimSpace(summary) + "\n</summary>\n</system-reminder>"
}

// CompactStatus TUI 状态行/日志用的压缩结果摘要。
func CompactStatus(trigger string, before, after int) string {
	return fmt.Sprintf("已压缩上下文(%s):约 %d → %d token", trigger, before, after)
}
