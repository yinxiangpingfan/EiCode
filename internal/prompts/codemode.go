package prompts

import (
	"fmt"
	"strings"
)

// codemode 工具的模型面文案。描述字节级稳定:不含任何工具名单,server 清单走系统提示词段与 reminder。
const (
	CodemodeName = "codemode"
	// CodemodeDescription 工具描述:怎么写脚本、怎么发现工具、输出与失败语义、限制。
	CodemodeDescription = "Run JavaScript that calls the tools of external MCP servers. The input is raw JavaScript (not JSON, no code fence), " +
		"run as the body of an async function: top-level await and return work. There is no file system, network, or timers — the only way to reach the outside world is tools.\n" +
		"- The MCP servers you can reach are listed in the <mcp_servers> section of the system prompt and in later reminders. " +
		"Call their tools with await tools.mcp__<server>__<tool>({ ...args }). The call resolves to the tool's text output and rejects with an Error " +
		"carrying the tool's message when the call fails, has invalid arguments, or is denied by permissions. " +
		"Calls still running when the script ends are cancelled; earlier calls are not undone.\n" +
		"- You do not see tool names or their arguments up front. Discover them inside the script: ALL_TOOLS lists every tool as { name, description }; " +
		"await searchTools(query, { limit?, namespace? }) ranks tools by relevance (default 8); await describeTool(name) returns a tool's description and signature; " +
		"await describeNamespace(\"mcp__<server>\") lists one server's tools and instructions. These results reach you only if the script returns them, " +
		"so a discovery script ends with return await describeNamespace(\"mcp__coffee\").\n" +
		"- Output: text(value) adds a text item (strings as is, other values as JSON); console.log(...) lines come back in a console block; " +
		"a top-level return value adds the final value; exit() ends the script successfully. Filter and aggregate large results inside the script and return only what you need.\n" +
		"- Optional first line: // @options: {\"timeout_ms\": 60000} (default 120000, max 600000). At most 64 tool calls per script.\n" +
		"- A failing script returns its partial output followed by \"Script error:\"; fix the script and call again. " +
		"A call rejected by permissions says so: do not retry it the same way."
	CodemodeCodeDescription = "JavaScript source: the body of an async function. Call MCP tools with await tools.<name>({...}); output with text() or return."

	CodemodeScriptCompleted = "Script completed"
	CodemodeScriptFailed    = "Script failed"
	CodemodeOutputHeader    = "Output:"
	CodemodeTextDivider     = "==> text %d/%d <=="
	CodemodeImageLine       = "[image %d: %s, %s, saved to %s]"
	CodemodeConsoleOpen     = "<console_output>"
	CodemodeConsoleClose    = "</console_output>"
)

// 参数校验与运行期错误(模型面)。
const (
	CodemodeRequireObjectT = "codemode: arguments must be a JSON object with a non-empty string field \"code\""
	CodemodeOptionsErrorT  = "codemode: invalid // @options line: %s (supported: {\"timeout_ms\": N})"
	CodemodeNoCallerT      = "tool calls are not available in this context"
	CodemodeCallLimitT     = "tool call limit reached (%d calls per script)"
	CodemodeTimedOutT      = "timed out after %s (raise it with a first line // @options: {\"timeout_ms\": N})"
	CodemodeCanceledT      = "canceled"
	CodemodeUnknownToolT   = "tools.%s does not exist."
	CodemodeDidYouMeanT    = " Did you mean %s?"
	CodemodeUnknownHintT   = " describeNamespace(\"mcp__<server>\") lists a server's tools; searchTools(query) finds them by topic."
	CodemodeArgsObjectT    = "%s: arguments must be a JSON object"
	CodemodeDeniedT        = "%s: denied — %s"
)

func CodemodeOptionsError(why string) string { return fmt.Sprintf(CodemodeOptionsErrorT, why) }
func CodemodeCallLimit(n int) string         { return fmt.Sprintf(CodemodeCallLimitT, n) }
func CodemodeTimedOut(d string) string       { return fmt.Sprintf(CodemodeTimedOutT, d) }
func CodemodeUnknownTool(name, hint string) string {
	s := fmt.Sprintf(CodemodeUnknownToolT, name)
	if hint != "" {
		s += fmt.Sprintf(CodemodeDidYouMeanT, hint)
	}
	return s + CodemodeUnknownHintT
}
func CodemodeArgsObject(name string) string { return fmt.Sprintf(CodemodeArgsObjectT, name) }
func CodemodeDenied(name, reason string) string {
	return fmt.Sprintf(CodemodeDeniedT, name, strings.TrimSpace(reason))
}

// CodemodeResult 组装回灌给模型的脚本结果:状态、耗时、输出(以及失败时的错误)。
func CodemodeResult(completed bool, wallSeconds, output, scriptErr string) string {
	status := CodemodeScriptFailed
	if completed {
		status = CodemodeScriptCompleted
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s\nWall time %s seconds\n%s\n", status, wallSeconds, CodemodeOutputHeader)
	if output != "" {
		b.WriteString(output)
		if !strings.HasSuffix(output, "\n") {
			b.WriteString("\n")
		}
	}
	if !completed {
		b.WriteString("Script error: " + strings.TrimSpace(scriptErr) + "\n")
	}
	return b.String()
}
