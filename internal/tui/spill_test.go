package tui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"eicode/internal/agent"
	"eicode/internal/llm"
	"eicode/internal/store"
)

func TestSpilledResultLoadsFileOnExpand(t *testing.T) {
	dir := t.TempDir()
	full := strings.Repeat("line\n", 20000) // 100 KB
	path := filepath.Join(dir, "bash-1.txt")
	if err := os.WriteFile(path, []byte(full), 0o600); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(dir, "gone.txt")

	for _, tc := range []struct {
		name, spill, wantLabel string
		wantLines              int // 期望出现的 line 行数(0 = 不应出现)
	}{
		{"present", path, "完整输出已存:" + path, 10},
		{"missing", gone, "文件已不在:" + gone, 0},
	} {
		c := New(nil, &store.Session{}, nil, 0)
		c.onEvent(agent.Event{Kind: agent.EventToolStart, ToolID: "1", ToolName: "bash"})
		c.onEvent(agent.Event{Kind: agent.EventToolEnd, ToolID: "1", ToolName: "bash", ToolOutput: "TRUNCATED-CONTENT", Spill: tc.spill})
		frame := drawTranscript(&c.chat, 300, 12) // 同时完成布局,点击才有着落
		if strings.Contains(frame, "tool-results") {
			t.Fatalf("%s: 折叠时不显示路径细节:\n%s", tc.name, frame)
		}
		clickRow(t, c, toggleTool)
		frame = drawTranscript(&c.chat, 300, 12)
		if !strings.Contains(frame, tc.wantLabel) {
			t.Fatalf("%s: 展开详情缺少 %q:\n%s", tc.name, tc.wantLabel, frame)
		}
		got := len(lineRow.FindAllString(frame, -1))
		if (tc.wantLines > 0 && got < tc.wantLines) || (tc.wantLines == 0 && (got > 0 || !strings.Contains(frame, "TRUNCATED-CONTENT"))) {
			t.Fatalf("%s: 展开详情不符(期望 %d 行 line,实际 %d):\n%s", tc.name, tc.wantLines, got, frame)
		}
	}

	// 恢复会话:路径随 ToolResult 回来
	c := New(nil, &store.Session{}, nil, 0)
	c.session.History = []llm.Message{
		{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{ID: "1", Name: "bash", Input: jsonArgs(`{"command":"x"}`)}}}},
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockToolResult, ToolResult: &llm.ToolResult{ToolID: "1", Name: "bash", Content: "TRUNCATED-CONTENT", Spill: path}}}},
	}
	c.LoadHistory()
	drawTranscript(&c.chat, 300, 12)
	clickRow(t, c, toggleTool)
	if frame := drawTranscript(&c.chat, 300, 12); !strings.Contains(frame, "完整输出已存:"+path) {
		t.Fatalf("恢复后应同样可展开:\n%s", frame)
	}
}

func jsonArgs(s string) json.RawMessage { return json.RawMessage(s) }

// lineRow 渲染帧里一行内容为 "line" 的行(两侧是边框,中间有填充空格)。
var lineRow = regexp.MustCompile(`(?m)│\s+line\s+│`)
