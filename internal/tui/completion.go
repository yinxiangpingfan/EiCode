// completion.go 斜杠命令的 Tab 补全:候选查询来自 internal/command,这里只负责键位、
// 候选列表的状态与在输入框旁的渲染。候选打开时 ↑↓ 移动选择,Enter 只填入命令名(不提交),
// Esc 关闭并保留草稿;编辑草稿后关闭旧候选。
package tui

import (
	"fmt"
	"strings"
	"unicode"

	tui "github.com/grindlemire/go-tui"

	"eicode/internal/command"
)

// completionMaxRows 候选列表最多显示的行数(高度受限,超出可滚动)。
const completionMaxRows = 8

// completion 一次打开中的候选列表。
type completion struct {
	items  []command.Candidate
	sel    int // 当前选中下标
	scroll int // 首行偏移(列表超过 completionMaxRows 时)
}

// open 按草稿查询候选;返回 true 表示已打开(含零匹配:仅刷新提示,不弹列表)。
func (c *ChatApp) openCompletion(draft string) bool {
	c.completing = nil
	items, ok := command.Complete(builtin(c), draft)
	if !ok {
		return false
	}
	switch len(items) {
	case 0:
		c.setStatus("没有匹配的命令;/help 查看可用命令")
		return true
	case 1:
		c.applyCompletion(items[0])
		c.setStatus(items[0].Desc)
		return true
	}
	c.completing = &completion{items: items}
	return true
}

// applyCompletion 用候选替换草稿中的命令名(只替换名字,保留其后已输入的参数)。
func (c *ChatApp) applyCompletion(cand command.Candidate) {
	text := c.editor.Text()
	lead := text[:len(text)-len(strings.TrimLeftFunc(text, unicode.IsSpace))]
	rest := ""
	trimmed := strings.TrimLeftFunc(text, unicode.IsSpace)
	if i := strings.IndexFunc(trimmed, unicode.IsSpace); i >= 0 {
		rest = trimmed[i:]
	}
	c.editor.SetText(lead + cand.Insert + rest)
	c.editor.SetCursorPos(len([]rune(lead + cand.Insert)))
	c.completing = nil
}

func (c *ChatApp) closeCompletion() { c.completing = nil }

// handleCompletionKey 候选打开时的键位;返回 true 表示已消费。
func (c *ChatApp) handleCompletionKey(key tui.KeyEvent) bool {
	cp := c.completing
	if cp == nil {
		return false
	}
	switch key.Key {
	case tui.KeyUp:
		cp.sel = (cp.sel - 1 + len(cp.items)) % len(cp.items)
	case tui.KeyDown:
		cp.sel = (cp.sel + 1) % len(cp.items)
	case tui.KeyEnter:
		c.applyCompletion(cp.items[cp.sel])
		c.setStatus("已填入 " + cp.items[cp.sel].Insert + ";补参数或再按回车执行")
	case tui.KeyEscape, tui.KeyTab:
		c.closeCompletion()
		c.setStatus("已关闭候选")
	default:
		// 其它键:关闭候选,让事件继续走正常输入路径(草稿编辑后再按 Tab 可重新匹配)。
		c.closeCompletion()
		return false
	}
	n := len(cp.items)
	cp.scroll = clampScroll(cp.sel, cp.scroll, n)
	c.redraw()
	return true
}

func clampScroll(sel, scroll, n int) int {
	if sel < scroll {
		return sel
	}
	if sel >= scroll+completionMaxRows {
		return sel - completionMaxRows + 1
	}
	return scroll
}

// completionRows 渲染候选列表的行(最多 completionMaxRows 行),空表示不显示。
func (c *ChatApp) completionRows() []string {
	cp := c.completing
	if cp == nil {
		return nil
	}
	var rows []string
	end := min(len(cp.items), cp.scroll+completionMaxRows)
	for i := cp.scroll; i < end; i++ {
		it := cp.items[i]
		mark := "  "
		if i == cp.sel {
			mark = "> "
		}
		row := mark + it.Insert
		if it.Args != "" {
			row += " " + it.Args
		}
		row += "  — " + it.Desc
		rows = append(rows, row)
	}
	if len(cp.items) > completionMaxRows {
		rows = append(rows, fmt.Sprintf("  (%d/%d) ↑↓ 选择 · Enter 填入 · Esc 关闭", cp.sel+1, len(cp.items)))
	} else {
		rows = append(rows, "  ↑↓ 选择 · Enter 填入 · Esc 关闭")
	}
	return rows
}
