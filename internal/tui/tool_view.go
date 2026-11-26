package tui

import (
	"encoding/json"
	"strings"

	tui "github.com/grindlemire/go-tui"

	"eicode/internal/llm"
)

const maxWritePreviewBytes = 16 << 10

type toolView struct {
	Name, Summary, Args, Result string
	Script                      string           // codemode 的脚本源码
	Calls                       []llm.NestedCall // codemode 内部的嵌套调用
	Spill                       string           // 超限结果的完整输出落盘路径
	Diff, Path                  string
	WritePreview                *string
	ElapsedMS                   int64
	Done, IsError, Interrupted  bool
	Expanded                    bool
	PermRuleID, PermReason      string
}

func newToolView(name, summary, args string) *toolView {
	v := &toolView{Name: name, Summary: summary, Args: args}
	if name != "edit" && name != "write" {
		return v
	}
	var input struct {
		Path    string  `json:"path"`
		Content *string `json:"content"`
	}
	if err := json.Unmarshal([]byte(args), &input); err != nil {
		return v
	}
	if input.Path != "" {
		v.Path, v.Summary = input.Path, input.Path
	}
	if name == "write" && input.Content != nil {
		preview := limitDetail(*input.Content, maxWritePreviewBytes)
		v.Summary = input.Path
		v.Args = ""
		v.WritePreview = &preview
	}
	return v
}

func appendToolDiff(rows []chatRow, diff string, width int, dim tui.Style) []chatRow {
	inHunk := false
	for text := range strings.SplitSeq(strings.TrimSuffix(diff, "\n"), "\n") {
		style := dim
		switch {
		case strings.HasPrefix(text, "@@ "):
			inHunk = true
			style = tui.NewStyle().Foreground(tui.Cyan)
		case inHunk && strings.HasPrefix(text, "+"):
			style = tui.NewStyle().Foreground(tui.Green)
		case inHunk && strings.HasPrefix(text, "-"):
			style = tui.NewStyle().Foreground(tui.Red)
		}
		rows = appendPlain(rows, text, "  ", width, style)
	}
	return rows
}

func appendWritePreview(rows []chatRow, t *toolView, width int, dim tui.Style) []chatRow {
	if t.Path != "" {
		rows = appendPlain(rows, "路径: "+limitDetail(t.Path, 8<<10), "  ", width, dim)
	}
	rows = appendPlain(rows, "拟写入内容", "  ", width, dim.Bold())
	text := *t.WritePreview
	if text == "" {
		text = "(空)"
	} else if trimmed, ok := strings.CutSuffix(text, "\r\n"); ok {
		text = trimmed
	} else {
		text = strings.TrimSuffix(text, "\n")
	}
	return appendPlain(rows, text, "  ", width, tui.NewStyle())
}
