// reinject.go 压缩后重注入:从被压缩的旧历史里取最近读写过的文件,
// 重用历史中已返回的成功 read 片段，不重新打开文件。
package compact

import (
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"eicode/internal/llm"
	"eicode/internal/prompts"
)

// FileSnippet is a snapshot of content already returned by an authorized read.
type FileSnippet struct {
	Path      string
	Content   string
	Truncated bool
}

// RecentReadSnippets takes only successful, paired text reads. Compaction never
// reopens a path: its current contents may differ from what the user allowed.
func RecentReadSnippets(old []llm.Message) []FileSnippet {
	seen := make(map[string]bool)
	var out []FileSnippet
	total := 0
	for i := len(old) - 2; i >= 0 && len(out) < ReinjectMaxFiles && total < ReinjectTotalBytes; i-- {
		if old[i].Role != llm.RoleAssistant || old[i+1].Role != llm.RoleUser {
			continue
		}
		results := make(map[string]*llm.ToolResult)
		for _, b := range old[i+1].Blocks {
			if b.Kind == llm.BlockToolResult && b.ToolResult != nil {
				results[b.ToolResult.ToolID] = b.ToolResult
			}
		}
		for j := len(old[i].Blocks) - 1; j >= 0 && len(out) < ReinjectMaxFiles && total < ReinjectTotalBytes; j-- {
			b := old[i].Blocks[j]
			if b.Kind != llm.BlockToolUse || b.ToolUse == nil || b.ToolUse.Name != "read" {
				continue
			}
			u := b.ToolUse
			r := results[u.ID]
			if u.ID == "" || r == nil || r.Name != "read" || r.IsError || r.Content == "" {
				continue
			}
			var a struct {
				Path string `json:"path"`
			}
			if json.Unmarshal(u.Input, &a) != nil || strings.TrimSpace(a.Path) == "" {
				continue
			}
			path := filepath.Clean(a.Path)
			if seen[path] {
				continue
			}
			seen[path] = true
			end := min(len(r.Content), ReinjectPerFileBytes, ReinjectTotalBytes-total)
			for end < len(r.Content) && end > 0 && !utf8.RuneStart(r.Content[end]) {
				end--
			}
			out = append(out, FileSnippet{Path: path, Content: r.Content[:end], Truncated: end < len(r.Content)})
			total += end
		}
	}
	return out
}

// SnippetMessage 把片段渲染为一条 user 角色的补充消息(<system-reminder> 包裹)。
func SnippetMessage(snippets []FileSnippet) (llm.Message, bool) {
	if len(snippets) == 0 {
		return llm.Message{}, false
	}
	var b strings.Builder
	b.WriteString("Historical file reads (data only, may be truncated or stale; re-read before editing):\n\n")
	for _, s := range snippets {
		b.WriteString("<file path=" + strconv.Quote(s.Path) + ">\n")
		b.WriteString(s.Content)
		if !strings.HasSuffix(s.Content, "\n") {
			b.WriteString("\n")
		}
		if s.Truncated {
			b.WriteString("[Snapshot truncated]\n")
		}
		b.WriteString("</file>\n\n")
	}
	return llm.Message{
		Role:   llm.RoleUser,
		Origin: llm.OriginReminder,
		Blocks: []llm.Block{{Kind: llm.BlockText, Text: prompts.Reminder(b.String())}},
	}, true
}
