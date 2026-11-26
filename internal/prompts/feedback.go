package prompts

// Built-in result text and recovery guidance. Format arguments are supplied by
// the caller; these strings never decide what work the agent or tools can do.
const (
	ToolNotDispatched   = "[not started: the request was canceled before dispatch]"
	ToolUnknown         = "Unknown tool %q. Available tools: %s."
	ToolUnavailablePlan = "Tool %q is not available in plan mode. Plan mode only offers read-only exploration: read, glob, grep and whitelisted read-only bash queries."
	ToolRequireObject   = "Tool %q arguments must be a JSON object, got: %s"
	ToolInvalidArgs     = "%s: invalid arguments (%v) — check the parameter types against the tool schema"
	ToolResultTruncated = "\n…[truncated %d bytes; head and tail kept, %d bytes total]…\n"
	// ToolResultSpilled 超限结果的完整输出已落盘:省略字节数、总字节数、文件路径。
	ToolResultSpilled = "\n…[%d bytes omitted; the full output (%d bytes) is saved to %s — use the read tool with offset/limit if you need more]…\n"
	ExcerptEllipsis   = "…"

	ReadEmptyPath     = "read: path must not be empty"
	ReadInvalidOffset = "read: offset must be >= 1 (1-based line numbers)"
	ReadInvalidLimit  = "read: limit must be >= 1"
	ReadLimitExceeded = "read: limit must be <= %d"
	ReadFailed        = "read %s failed: %v (check the path with glob first)"
	ReadBinary        = "read %s failed: binary file (contains NUL bytes)"
	ReadPastEnd       = "[%s: empty output; file has %d line(s), offset %d is past the end]"
	ReadPageRange     = "[%s: lines %d-%d of %d"
	ReadContinue      = "; use offset=%d to continue]"
	ReadLineTruncated = " ... [line truncated]"

	WriteEmptyPath = "write: path must not be empty"
	WriteDirectory = "write %s failed: path is a directory"
	WriteFailed    = "write %s failed: %v"
	WriteSuccess   = "Wrote %s (%d bytes, %d line(s))."

	EditNotFound     = "edit %s failed: old_text not found. It must match the file exactly, including whitespace and indentation. Read the file first and copy the exact text (a common cause is outdated content after another edit)."
	EditNotUnique    = "edit %s failed: old_text is not unique — found %d occurrences (starting at line(s) %s). Include more surrounding context lines in old_text so that it matches exactly once."
	EditDiffFailed   = "edit %s failed to generate diff: %w"
	EditEmptyPath    = "edit: path must not be empty"
	EditEmptyOldText = "edit: old_text must not be empty (to create a file use write)"
	EditIdentical    = "edit: old_text and new_text are identical, nothing to apply"
	EditReadFailed   = "edit %s failed: %v (read the file first to confirm its content)"
	EditWriteFailed  = "edit %s failed: %v"
	EditSuccess      = "Replaced 1 occurrence in %s at line %d (%d -> %d bytes)."

	GlobEmptyPattern   = "glob: pattern must not be empty"
	GlobInvalidPattern = "glob: invalid pattern %q: %v"
	GlobWalkFailed     = "glob: walk failed: %v"
	GlobNoMatches      = "No files matched."
	GlobResultLimit    = "\n[showing %d of %d matches]"

	GrepEmptyPattern   = "grep: pattern must not be empty"
	GrepInvalidPattern = "grep: invalid regular expression %q: %v"
	GrepEmptyPath      = "grep: path, when given, must not be empty"
	GrepFailed         = "grep: %v"
	GrepWalkFailed     = "grep: walk failed: %v"
	GrepNoMatches      = "No matches."
	GrepResultLimit    = "\n[stopped after %d matches]"

	BashEmptyCommand   = "bash: command must not be empty"
	BashInvalidTimeout = "bash: timeout_ms must be between %d and %d"
	BashExit           = "[exit %d]"
	BashTimedOut       = "[timeout: killed after %dms]"
	BashCanceled       = "[canceled after %dms]"
	BashFailed         = "[error: %v]"

	BashPlanSupported = "plan mode bash only allows whitelisted read-only queries joined by plain pipes: " +
		"pwd; ls [-lah1FdRtS] [path]...; head|tail [-n N|-N|-c N] [file]...; wc [-clwmL] [file]...; " +
		"git log [-N|-n N] [--oneline] [--stat] [-p] [--follow] [--all] [--no-merges] [--] [rev|path]... " +
		"— no redirection, substitution, globbing or other syntax"
	BashPlanInvalidCommand = "bash (plan mode): %v. %s."
	BashPlanLogicalOr      = "rejected '||'"
	BashPlanEmptyStage     = "rejected empty pipeline stage"
	BashPlanUnclosedQuote  = "rejected unterminated quote"
	BashPlanEmptyCommand   = "command must not be empty"
	BashPlanInvalidChar    = "rejected character %q in %q"
	BashPlanRejected       = "rejected %s"
	BashPlanPwdArguments   = "arguments after pwd"
	BashPlanLsFlag         = "flag %q (ls allows -lah1FdRtS combos and path operands)"
	BashPlanWcFlag         = "flag %q (wc allows -clwmL combos and file operands)"
	BashPlanGitSubcommand  = "subcommand %q (plan mode only allows git log)"
	BashPlanUnknownCommand = "command %q"
	BashPlanExpectedCount  = "rejected flag %q without a numeric argument"
	BashPlanUnknownFlag    = "rejected flag %q"
	BashPlanGitFlag        = "rejected flag %q for git log"
	BashPlanMissingBinary  = "bash (plan mode): executable %q not found"
	BashPlanPipeFailed     = "bash (plan mode): pipe: %v"
	BashPlanStartFailed    = "bash (plan mode): start: %v"
)
