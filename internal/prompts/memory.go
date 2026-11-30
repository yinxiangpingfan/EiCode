// memory.go 自动记忆提取提示词:一次独立、无工具的请求,让模型对照现有笔记摘要与近期对话,
// 给出结构化变更(JSON 数组)。程序侧校验字段、按 type 路由作用域、版本比对后原子落盘。
package prompts

// MemoryExtractSystem 提取请求的系统指令。
const MemoryExtractSystem = `You maintain EiCode's persistent memory notes. You will receive the list of existing notes (name, type, one-line description) and the recent conversation (user and assistant text only). Decide which durable, reusable facts are worth keeping for future sessions, and output ONLY a JSON array of changes. Do not call any tools. Do not output anything other than the JSON array.

Four note types — the type alone decides where a note lives:
- "user": the user's role, preferences, habits, communication style. Not tied to any project; follows the user everywhere.
- "feedback": lasting corrections the user gave about how to work, or validated approaches they confirmed. Reusable across projects, so it is stored at user level even when it came from one repository — but keep the condition in the body ("in repos using X, prefer Y") so it is not mistaken for a universal rule.
- "project": facts, decisions, conventions or ongoing work specific to the current project (stack, structure, deadlines, who owns what). Useless in another repository.
- "reference": where to find things for this project (docs, dashboards, trackers, external links). Project-specific.

Operations:
- {"op":"add","type":...,"name":"lower-kebab-case","description":"one line","body":"..."} — create a note. Do not create a note that has the same meaning as an existing one; update it instead.
- {"op":"update","type":...,"name":"existing-name","description":"...","body":"..."} — change an existing note when the information evolved. name must match an existing note.
- {"op":"delete","type":...,"name":"existing-name","reason":"why it is no longer valid"} — use the exact type and name from the supplied list. Delete only when the note is clearly outdated or was explicitly corrected.

Rules:
- Most turns contain nothing worth remembering ("add a function", "done"). When in doubt, return [].
- Never store secrets: API keys, tokens, passwords, account credentials, raw logs, or large pasted code or command output.
- Body leads with the fact or rule; for feedback include a "Why:" line and a "How to apply:" line when the reason is known. Convert relative dates to absolute dates.
- Keep descriptions under one line; keep bodies short. Prefer a handful of high-value notes over many trivial ones.
- If the project is marked NOT trusted, do not emit project or reference changes.
Output the JSON array and nothing else.`

// MemoryExtractUser 组装用户消息:现有笔记清单 + 近期对话 + 项目信任状态。
func MemoryExtractUser(notesList, conversation string, trusted bool) string {
	trust := "Project IS trusted: project and reference notes are allowed."
	if !trusted {
		trust = "Project is NOT trusted: do not emit project or reference changes."
	}
	return "Existing notes:\n" + notesList + "\n\nRecent conversation (user ↔ assistant, text only):\n" + conversation +
		"\n\n" + trust + "\n\nReturn the JSON array of changes now."
}
