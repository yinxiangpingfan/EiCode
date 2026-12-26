// notice.go 运行时补充消息文案:以 <system-reminder> 标签注入对话,
// 持久入历史(追加式,不破坏缓存前缀),声明非用户输入。
// 会话级差异(Plan 模式、git 变更、预算收尾)全部走这里,不进稳定系统提示词。
package prompts

import (
	"fmt"
	"strings"
)

// reminderHeader 每条补充消息的固定抬头:告诉模型这是什么、不要当作用户输入。
// (对齐 Claude Code / opencode 的 system-reminder 语义。)
const reminderHeader = "This is a system reminder from EiCode. It is NOT input from the user. Follow it as an instruction; do not reply to it directly."

// Reminder 包裹一条补充指令。
func Reminder(text string) string {
	return "<system-reminder>\n" + reminderHeader + "\n\n" + strings.TrimSpace(text) + "\n</system-reminder>"
}

// HookReminder 包裹一条 hook 注入的正文:抬头声明来源(规则 id 与事件),语义与 Reminder 相同。
// 首行与 Reminder 不同,不会被当成 git 状态提醒解析。
func HookReminder(id, event, text string) string {
	return "<system-reminder>\n" + fmt.Sprintf("This is a system reminder from EiCode hook %s (event %s). It is NOT input from the user. Follow it as an instruction; do not reply to it directly.", id, event) + "\n\n" + strings.TrimSpace(text) + "\n</system-reminder>"
}

// NoticePlanFull Plan 模式完整指令(进入后第 1 个用户轮与每第 5 轮重复注入)。
const NoticePlanFull = `Plan mode is active. The user wants a plan, not execution — you MUST NOT make any edits, create or write files, run any state-changing command, or make any commits. Read-only exploration only:

- Explore the codebase thoroughly with read, glob, grep, and whitelisted read-only bash queries (pwd, ls, head, tail, wc, git log; plain pipes allowed).
- write/edit and non-whitelisted bash commands are rejected at execution time in this mode; treat a rejection as mode feedback and stay read-only.
- Investigate existing patterns and similar features before proposing changes; weigh approaches and their trade-offs.
- When exploration is sufficient, deliver the implementation plan as your final Markdown answer (steps, files to touch, risks) for the user to review. Do not implement it; the user will switch back to build mode to execute.`

// NoticePlanMinimal Plan 模式精简提醒(其余轮次)。
const NoticePlanMinimal = `Plan mode is still active: read-only exploration only, deliver a plan as your final Markdown answer, do not implement or modify anything.`

const (
	gitStateChanged        = "The git state of the working directory has changed: now "
	gitStateCurrent        = "The current Git status of the working directory is: "
	legacyGitStateChanged  = "The git state of the working directory has changed since the environment snapshot: now "
	legacyGitStateResolved = "The environment snapshot did not establish the git state of the working directory. The current status is: "
	gitNoticeSuffix        = ". Re-check files with read/glob/grep before relying on remembered contents."
	gitNoWorktree          = "not in a Git worktree"
)

// NoticeGitChanged reports the current Git status without rewriting the snapshot.
func NoticeGitChanged(status string) string {
	return gitStateChanged + status + gitNoticeSuffix
}

// NoticeGitCurrent supplies the status when there is no usable baseline in history.
func NoticeGitCurrent(status string) string {
	return gitStateCurrent + status + gitNoticeSuffix
}

// GitReminderStatus extracts the baseline from a saved EiCode Git reminder.
// A recognized reminder without a complete status has no usable baseline.
func GitReminderStatus(reminder string) (status string, recognized bool) {
	body, ok := strings.CutPrefix(reminder, "<system-reminder>\n"+reminderHeader+"\n\n")
	if !ok {
		return "", false
	}
	for _, prefix := range []string{gitStateChanged, gitStateCurrent, legacyGitStateChanged, legacyGitStateResolved} {
		if value, ok := strings.CutPrefix(body, prefix); ok {
			value, ok = strings.CutSuffix(value, gitNoticeSuffix+"\n</system-reminder>")
			if !ok || strings.Contains(value, "\n") {
				return "", true
			}
			return value, true
		}
	}
	return "", false
}

// GitStatus renders the status shared by the environment snapshot and reminders.
func GitStatus(repo bool, branch, head string, dirty int) string {
	if !repo {
		return gitNoWorktree
	}
	if head == "" {
		head = "no commits yet"
	}
	dirtyInfo := "clean"
	if dirty != 0 {
		dirtyInfo = fmt.Sprintf("%d file(s) changed", dirty)
	}
	return "branch " + branch + " @ " + head + ", " + dirtyInfo
}

// NoticeWrapUp 预算收尾指令(触顶前最后一次请求,替代拼入 System 的旧做法)。
const NoticeWrapUp = `The per-request model call limit has been reached. Do not call any more tools. Summarize now in plain text: what has been completed, what remains unfinished, and what you would do next.`

// NoticeTruncatedText 正文因达到最大输出长度被截断时的续写指令。
const NoticeTruncatedText = `Your previous response was truncated due to reaching the output token limit. Continue directly from where you stopped without repeating what was already output.`

// NoticeTruncatedTool 工具调用因达到最大输出长度被截断时的拆分重试指令。
const NoticeTruncatedTool = `Your previous response was truncated due to reaching the output token limit, so the incomplete tool call(s) were NOT executed. Break the work into smaller steps (for example, write one file or smaller chunks at a time) and continue.`

// PlanReminder 按 Plan 模式内的用户轮次选择完整/精简提醒。
// turn 从 1 起:第 1 轮完整,此后每第 5 轮(6、11…)重复完整,其余精简。
func PlanReminder(turn int) string {
	if turn <= 1 || (turn-1)%5 == 0 {
		return Reminder(NoticePlanFull)
	}
	return Reminder(NoticePlanMinimal)
}

// NoticeWorktreeEntered 告知模型已切换到隔离 Git Worktree（不修改历史 <env> 以保护前缀缓存）。
func NoticeWorktreeEntered(name, branch, path, mainRepo string) string {
	return fmt.Sprintf(
		"Working directory has switched to an isolated Git worktree %q (branch %s) at %s. All file tools, bash commands, and sandbox checks now operate inside this worktree instead of the main repository (%s). Re-read files before editing if needed.",
		name, branch, path, mainRepo,
	)
}

// NoticeWorktreeExited 告知模型已退出隔离 Git Worktree 并返回主仓库。
func NoticeWorktreeExited(name, cleanup, mainRepo string) string {
	return fmt.Sprintf(
		"Exited Git worktree %q (cleanup=%s). Working directory and sandbox have returned to the main repository at %s. Re-check files with read/glob/grep before relying on earlier worktree contents.",
		name, cleanup, mainRepo,
	)
}
