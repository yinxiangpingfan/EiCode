// edit_recovery_test.go 手册 B3 的错误路径:edit 多重匹配被拒绝后,
// 错误文案必须回灌给模型、并在下一次请求的历史里可见,模型据此扩大匹配改对。
package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"eicode/internal/llm"
	"eicode/internal/tool"
)

// 脚本化模型:第 1 次给最小匹配(必然 not unique),第 2 次按错误提示带上文改对。
func TestEditNotUniqueRecoversFromFeedback(t *testing.T) {
	cwd := t.TempDir()
	const src = "package demo\n\nfunc A() {\n\tlogLine(\"same\")\n}\n\nfunc B() {\n\tlogLine(\"same\")\n}\n\nfunc logLine(s string) {}\n"
	path := filepath.Join(cwd, "dup.go")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	tools, _ := tool.Builtin(cwd)

	minimal := `{"path":"dup.go","old_text":"\tlogLine(\"same\")\n","new_text":"\tlogLine(\"only-b\")\n"}`
	ctxual := `{"path":"dup.go","old_text":"func B() {\n\tlogLine(\"same\")\n}","new_text":"func B() {\n\tlogLine(\"only-b\")\n}"}`

	fp := &fakeProvider{rounds: [][]llm.Event{
		{doneMsg(useBlock("e1", "edit", minimal))},
		{doneMsg(useBlock("e2", "edit", ctxual))},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "已改好"})},
	}}
	done := lastEvent(t, New(fp, tools, nil).Run(context.Background(), userMsg("改 B 里那行"), RunOpts{MaxModelCalls: 8}))

	if done.End != EndDone {
		t.Fatalf("应正常完成: %v", done.End)
	}
	// 第一次 edit 被拒:错误文案要含次数与行号(模型能据此扩大匹配)
	first := done.History[2].Blocks[0].ToolResult
	if first == nil || !first.IsError {
		t.Fatalf("首次最小匹配应被拒绝: %+v", first)
	}
	if !strings.Contains(first.Content, "not unique") || !strings.Contains(first.Content, "2 occurrences") {
		t.Fatalf("错误文案应给出匹配次数: %q", first.Content)
	}
	// 第二次请求的历史里必须带着该错误与修复指引
	hist := fp.lastReq.History
	var seen bool
	for _, m := range hist {
		for _, b := range m.Blocks {
			if b.Kind == llm.BlockToolResult && b.ToolResult != nil && strings.Contains(b.ToolResult.Content, "not unique") {
				seen = true
				if !strings.Contains(b.ToolResult.Content, "old_text") {
					t.Fatal("错误文案应指引如何修复(扩大 old_text)")
				}
			}
		}
	}
	if !seen {
		t.Fatal("错误结果必须回灌到后续请求的历史")
	}
	// 最终文件:只改 B 那一处
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(got)
	if strings.Count(text, `logLine("same")`) != 1 || strings.Count(text, `logLine("only-b")`) != 1 {
		t.Fatalf("应只改 B 一处:\n%s", text)
	}
	results := toolResults(done.History)
	if len(results) != 2 || results[1].IsError {
		t.Fatalf("第二次 edit 应成功: %+v", results)
	}
}

// toolResults 按原序收集历史里的工具结果块。
func toolResults(hist []llm.Message) []*llm.ToolResult {
	var out []*llm.ToolResult
	for _, m := range hist {
		for _, b := range m.Blocks {
			if b.Kind == llm.BlockToolResult && b.ToolResult != nil {
				out = append(out, b.ToolResult)
			}
		}
	}
	return out
}
