package prompts

// Tool descriptions and parameter help sent with each model request.
// 描述与模式无关(字节级一致,保缓存);Plan 限制在执行层强制,描述里只静态说明行为。
// 双重强化:专用工具优先/先读后改等关键规则同时出现在系统提示词 Tool Use 模块。
const (
	ReadDescription = "Read a text file with 1-based line numbers. ALWAYS use this instead of cat/head/tail. Each page is at most 50 KiB and defaults to 2000 lines. Continue with the offset printed at the end. If the first line alone exceeds the byte budget, it is shown as a marked preview. Returns an error for missing or binary files."
	FilePath        = "File path, relative to the working directory or absolute"
	ReadOffset      = "1-based line number to start reading from"
	ReadLimit       = "Maximum number of lines to return (default 2000, max 5000)"

	WriteDescription = "Write a file, replacing its entire content (parent directories are created automatically). Use for new files or full rewrites; for small targeted changes to an existing file ALWAYS prefer edit."
	WritePath        = FilePath + "; parent directories are created automatically"
	WriteContent     = "Full new content of the file (overwrites existing content)"

	EditDescription = "Edit a file by replacing one exact text match. You must read the file in this conversation before editing. old_text must match the file content exactly (whitespace included) and occur exactly once: zero matches or multiple matches return an error listing the match count and line numbers — extend old_text with surrounding context to make it unique. Prefer edit over write for targeted changes."
	EditOldText     = "Exact text to replace; must occur exactly once in the file (include surrounding lines if needed to make it unique)"
	EditNewText     = "Replacement text"

	GlobDescription = "Find files by glob pattern, respecting .gitignore (use ** for recursive matching, e.g. \"**/*.go\"). ALWAYS use this instead of find/ls. Returns matching paths relative to the working directory, capped at 200 results. Use grep to search file contents."
	GlobPattern     = `Glob pattern relative to the working directory, e.g. "*.go" (top level), "**/*.go" (recursive), "internal/*/SPEC.md"`

	GrepDescription = "Search file contents with a regular expression (RE2). ALWAYS use this instead of grep/rg in bash. Output lines are formatted file:line:text; binary files and paths ignored by .gitignore are skipped. Results are capped at 200 matches. Use glob to find files by name."
	GrepPattern     = "Go regular expression (RE2 syntax) to search for"
	GrepPath        = "File or directory to search (default: the working directory)"

	BashDescription = "Run a shell command with bash -c in the working directory (environment inherited, stdout and stderr merged, exit code appended). IMPORTANT: avoid this for reading or searching files — use read/glob/grep instead; fall back to bash only when no dedicated tool fits. Long-running commands are killed at the timeout. Non-zero exit codes are reported in the output so you can inspect build/test errors. In plan mode only whitelisted read-only queries pass (pwd, ls, head, tail, wc, git log; plain pipes); anything else is rejected."
	BashCommand     = "Shell command to run with bash -c; pipes, redirection and globs work"
	BashTimeout     = "Timeout in milliseconds (default 120000, max 600000)"

	EnterWorktreeDescription = "Create and switch into an isolated Git worktree inside the current repository (.eicode/worktrees/<name> on branch eicode/<name>), or enter an existing idle managed worktree with that name. Use this when isolating risky refactors, parallel experiments, or multi-file edits from the main working tree. Cannot be nested inside an existing worktree and requires a Git repository."
	EnterWorktreeName        = "Optional short name for the worktree (alphanumeric start, [a-zA-Z0-9._-], max 64 chars). Omit to auto-generate a unique name."

	ExitWorktreeDescription = "Exit the currently active managed Git worktree and return to the main repository working tree. Use action=\"keep\" to keep the worktree directory and branch on disk, or action=\"remove\" to delete them (if uncommitted changes or new commits exist, the user will be prompted to confirm before any deletion)."
	ExitWorktreeAction      = "Exit action: \"keep\" (preserve directory and branch) or \"remove\" (delete directory and branch, prompting user if dirty or ahead)"
)
