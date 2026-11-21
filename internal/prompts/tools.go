package prompts

// Tool descriptions and parameter help sent with each model request.
const (
	ReadDescription = "Read a text file with 1-based line numbers. Each page is at most 50 KiB and defaults to 2000 lines. Continue with the offset printed at the end. If the first line alone exceeds the byte budget, it is shown as a marked preview. Returns an error for missing or binary files."
	FilePath        = "File path, relative to the working directory or absolute"
	ReadOffset      = "1-based line number to start reading from"
	ReadLimit       = "Maximum number of lines to return (default 2000, max 5000)"

	WriteDescription = "Write a file, replacing its entire content (parent directories are created automatically). Use for new files or full rewrites; for small targeted changes to an existing file prefer edit."
	WritePath        = FilePath + "; parent directories are created automatically"
	WriteContent     = "Full new content of the file (overwrites existing content)"

	EditDescription = "Edit a file by replacing one exact text match. old_text must match the file content exactly (whitespace included) and occur exactly once: zero matches or multiple matches return an error listing the match count and line numbers — extend old_text with surrounding context to make it unique. Prefer edit over write for targeted changes."
	EditOldText     = "Exact text to replace; must occur exactly once in the file (include surrounding lines if needed to make it unique)"
	EditNewText     = "Replacement text"

	GlobDescription = "Find files by glob pattern, respecting .gitignore (use ** for recursive matching, e.g. \"**/*.go\"). Returns matching paths relative to the working directory, capped at 200 results. Use grep to search file contents."
	GlobPattern     = `Glob pattern relative to the working directory, e.g. "*.go" (top level), "**/*.go" (recursive), "internal/*/SPEC.md"`

	GrepDescription = "Search file contents with a regular expression (RE2). Output lines are formatted file:line:text; binary files and paths ignored by .gitignore are skipped. Results are capped at 200 matches. Use glob to find files by name."
	GrepPattern     = "Go regular expression (RE2 syntax) to search for"
	GrepPath        = "File or directory to search (default: the working directory)"

	BashDescription     = "Run a shell command with bash -c in the working directory (environment inherited, stdout and stderr merged, exit code appended). Long-running commands are killed at the timeout. Non-zero exit codes are reported in the output so you can inspect build/test errors."
	BashPlanDescription = "Run a whitelisted read-only shell query in the working directory (pwd, ls, head, tail, wc, git log; plain pipes allowed; stdout and stderr merged, exit code appended). Redirection, substitution, globbing, scripts, tests and any other command are rejected."
	BashCommand         = "Shell command to run with bash -c; pipes, redirection and globs work"
	BashTimeout         = "Timeout in milliseconds (default 120000, max 600000)"
)
