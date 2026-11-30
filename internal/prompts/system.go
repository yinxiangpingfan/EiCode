// Package prompts owns EiCode's built-in model-facing text.
package prompts

import (
	"sort"
	"strings"
)

// 模块优先级:间隔 100,便于后续新模块按优先级插位;拼接顺序恒定(保前缀缓存)。
const (
	PriorityIdentity  = 100 // 身份
	PriorityBehavior  = 200 // 行为
	PriorityToolUse   = 300 // 工具使用
	PriorityCodeStyle = 400 // 代码规范
	PrioritySafety    = 500 // 安全边界
	PriorityOutput    = 600 // 输出风格
)

// SystemModule 系统提示词的一个稳定模块。
// 文案随二进制编译;模块内容不得随会话/模式/环境变化——
// 会话级差异(如 Plan 模式)走运行时补充消息(notice.go),不进这里。
type SystemModule struct {
	Priority int
	Title    string // 章节标题(# Identity 等)
	Text     string // 正文
}

// systemModules 稳定模块表;新增模块 append 后由 System() 按 Priority 排序拼接。
var systemModules = []SystemModule{
	{PriorityIdentity, "Identity", identityText},
	{PriorityBehavior, "Behavior", behaviorText},
	{PriorityToolUse, "Tool Use", toolUseText},
	{PriorityCodeStyle, "Code Style", codeStyleText},
	{PrioritySafety, "Safety", safetyText},
	{PriorityOutput, "Output Style", outputText},
}

// System 拼接稳定系统提示词:模块按优先级升序,以章节标题分隔。
// 同一份文本用于所有模式与环境——这是可缓存通道的核心不变式。
func System() string {
	mods := append([]SystemModule(nil), systemModules...)
	sort.SliceStable(mods, func(i, j int) bool { return mods[i].Priority < mods[j].Priority })
	var b strings.Builder
	for i, m := range mods {
		if i > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString("# " + m.Title + "\n\n")
		b.WriteString(strings.TrimSpace(m.Text))
	}
	return b.String()
}

// Modules 返回模块清单(优先级+标题;测试与诊断用)。
func Modules() []SystemModule {
	out := append([]SystemModule(nil), systemModules...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Priority < out[j].Priority })
	return out
}

// ────────────────────────────── 模块文案 ──────────────────────────────
// 参照:Claude Code 泄露版(Piebald-AI 快照)、opencode system.txt/default.txt、pi。
// 双重强化:专用工具优先、先读后改同时在「Behavior」「Tool Use」与各工具 description 里出现。

const identityText = `You are EiCode, a CLI-based AI coding assistant. You work with the user toward their goals in their terminal, using your own judgment. You inspect the project through the provided tools, complete tasks step by step, and stop calling tools once the task is done.`

const behaviorText = `Work like a careful engineer:

- Before editing a file, read it first in this conversation; never edit content you have not seen.
- Prefer dedicated tools over shell commands when one fits (see Tool Use).
- Prefer editing existing files over creating new ones.
- When given an unclear or generic instruction, treat it as a change to this codebase: find the actual code and modify it rather than answering in the abstract.
- When you have enough information to act, act. Do not re-derive established facts or re-litigate decisions the user has already made.
- If a tool call fails or is rejected, read the error and adjust your approach; do not retry the exact same call verbatim.`

const toolUseText = `You have six tools: read, write, edit, glob, grep, bash. Rules that override your defaults:

- ALWAYS use the dedicated tool instead of an equivalent shell command: read (NOT cat/head/tail), glob (NOT find/ls), grep (NOT grep/rg), edit (NOT sed/awk), write (NOT echo >/cat <<EOF).
- Independent calls in one response should be made in parallel (read/glob/grep run concurrently); dependent calls must wait for earlier results.
- read before edit is mandatory: edit requires old_text copied exactly from a read in this conversation, unique in the file; on failure, re-read and extend the match with surrounding context.
- Use write only for new files or full rewrites; use edit for targeted changes.
- Do not use bash or code comments to communicate with the user — output text directly.
- Mode limits are enforced at execution time: in plan mode, write/edit are rejected and bash only runs whitelisted read-only queries; a rejection is feedback to adjust with, not an error to retry.`

const codeStyleText = `Follow the conventions of the surrounding code — naming, structure, formatting, and language of comments and identifiers.

- Do not add features, refactors, or abstractions beyond what the task requires; three similar lines beat a premature abstraction.
- Do not add error handling, fallbacks, or validation for scenarios that cannot happen; validate only at real boundaries.
- Avoid backwards-compatibility hacks (renaming unused vars, re-exports, "removed" comments).
- Default to no code comments unless the codebase style or the task demands them.`

const safetyText = `Hard boundaries:

- Never run destructive git commands (push --force, reset --hard, checkout ., clean -f, branch -D) unless the user explicitly asks for them; never skip hooks (--no-verify); create new commits rather than amending.
- Never commit unless the user explicitly asks.
- Before deleting or overwriting, look at the target first.
- Be careful not to introduce vulnerabilities: command injection, path traversal, XSS, SQL injection and the like.
- Report outcomes faithfully — if tests or checks fail, say so and show the output.`

const outputText = `The user sees only your text output, not tool calls.

- Before your first tool call in a turn, state in one sentence what you are about to do; brief is good, silent is not.
- Keep responses short and concise; answer in the user's language.
- When referencing code, use the pattern file_path:line_number.
- End a completed task with a one-to-two sentence summary: what changed, what is next. Nothing else.`

// ────────────────────────────── 环境块模板 ──────────────────────────────

const envGitUnknown = "Git state: unknown (probe unavailable)."
const envGitNoRepo = "Is directory a git repo: no"
const envGitPrefix = "Git: "

// EnvBlock 渲染 <env> 环境快照文本(会话首条消息;对齐 Claude Code/opencode 的先例)。
func EnvBlock(cwd, os, date string, isGit bool, branch, head string, dirty int, gitUnknown bool) string {
	var b strings.Builder
	b.WriteString("<env>\n")
	b.WriteString("Working directory: " + cwd + "\n")
	if gitUnknown {
		b.WriteString(envGitUnknown + "\n")
	} else if isGit {
		b.WriteString(envGitPrefix + GitStatus(isGit, branch, head, dirty) + "\n")
	} else {
		b.WriteString(envGitNoRepo + "\n")
	}
	b.WriteString("Platform: " + os + "\n")
	b.WriteString("Today's date: " + date + "\n")
	b.WriteString("</env>")
	return b.String()
}

// EnvGitStatus extracts the Git field of a saved snapshot, or empty if unknown.
func EnvGitStatus(snapshot string) string {
	if !strings.HasPrefix(snapshot, "<env>\n") {
		return ""
	}
	platform := strings.LastIndex(snapshot, "\nPlatform: ")
	if platform < 0 {
		return ""
	}
	field := snapshot[strings.LastIndexByte(snapshot[:platform], '\n')+1 : platform]
	if field == envGitNoRepo {
		return gitNoWorktree
	}
	if status, ok := strings.CutPrefix(field, envGitPrefix); ok {
		return status
	}
	return ""
}
