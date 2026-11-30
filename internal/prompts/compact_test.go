package prompts

import (
	"strings"
	"testing"
)

// 摘要 Prompt:首尾双重禁工具、先 <analysis> 后 <summary>、九段结构、第 6 段原文保留用户消息。
func TestCompactPromptContract(t *testing.T) {
	if !strings.Contains(CompactSystemPrompt, "MUST NOT call any tools") {
		t.Fatal("系统指令开头应强调禁止调用工具")
	}
	u := CompactUserPrompt("TRANSCRIPT-BODY", "")
	if !strings.Contains(u, "TRANSCRIPT-BODY") {
		t.Fatal("应包含转录正文")
	}
	if !strings.Contains(u, "<analysis>") || !strings.Contains(u, "<summary>") {
		t.Fatal("应要求先 analysis 后 summary")
	}
	// 结尾再次禁工具
	if !strings.HasSuffix(strings.TrimSpace(u), "do not call any tools; respond with text only.") {
		t.Fatalf("结尾应再次强调禁止调用工具:\n%s", u[len(u)-200:])
	}
	for _, want := range []string{
		"Primary Request and Intent", "Key Technical Concepts", "Files and Code Sections",
		"Errors and Fixes", "Problem Solving", "All User Messages", "Pending Tasks",
		"Current Work", "Optional Next Step",
	} {
		if !strings.Contains(u, want) {
			t.Fatalf("缺少章节 %q", want)
		}
	}
	if !strings.Contains(u, "verbatim") || !strings.Contains(u, "Do not paraphrase") {
		t.Fatal("第 6 段应要求逐条原文保留用户消息")
	}
}

// 边界提示:要求重新读取、勿凭摘要脑补。
func TestCompactBoundaryNotice(t *testing.T) {
	n := NoticeCompactBoundary
	for _, want := range []string{"re-read them with the read tool", "never reconstruct"} {
		if !strings.Contains(n, want) {
			t.Fatalf("边界提示缺 %q", want)
		}
	}
	s := CompactBoundarySummary("SUMMARY-BODY")
	if !strings.HasPrefix(s, "<system-reminder>") || !strings.Contains(s, "<summary>") || !strings.Contains(s, "SUMMARY-BODY") {
		t.Fatalf("摘要消息包裹: %s", s)
	}
	if !strings.Contains(s, "NOT input from the user") {
		t.Fatal("应声明非用户输入")
	}
}

// 手动 /compact <压缩说明>:说明作为本次压缩重点附进摘要请求,九段结构与第 6 段原文保留不变;
// 空说明(含全空白)不产生 focus 块,与无参请求字节一致。
func TestCompactPromptFocus(t *testing.T) {
	base := CompactUserPrompt("TRANSCRIPT-BODY", "")
	if got := CompactUserPrompt("TRANSCRIPT-BODY", "   \n "); got != base {
		t.Fatal("全空白说明应与无参请求一致")
	}
	if strings.Contains(base, "<focus>") {
		t.Fatal("无说明时不应出现 focus 块")
	}
	u := CompactUserPrompt("TRANSCRIPT-BODY", "重点保留迁移决策\n和待办")
	for _, want := range []string{"<focus>", "重点保留迁移决策\n和待办", "</focus>", "section 6 still lists every user message verbatim", "Do not invent"} {
		if !strings.Contains(u, want) {
			t.Fatalf("带说明的请求缺少 %q", want)
		}
	}
	// 说明在九段结构之后、转录正文之前;结尾仍再次禁工具。
	if i, j, k := strings.Index(u, "9. Optional Next Step"), strings.Index(u, "<focus>"), strings.LastIndex(u, "<transcript>"); !(i < j && j < k) {
		t.Fatalf("focus 块应位于九段结构之后、转录之前: %d %d %d", i, j, k)
	}
	if !strings.HasSuffix(strings.TrimSpace(u), "do not call any tools; respond with text only.") {
		t.Fatal("结尾应再次强调禁止调用工具")
	}
}
