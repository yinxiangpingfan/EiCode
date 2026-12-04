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

// openCompletion consumes Tab only at the end of an eligible command draft.
func (c *ChatApp) openCompletion(draft string) bool {
	if c.editor.CursorPos() != tui.ClusterCount(draft) {
		return false
	}
	c.refreshSkillCommands(false)
	items, ok := command.Complete(c.cmds, draft)
	if !ok {
		return false
	}
	switch len(items) {
	case 0:
		c.setStatus("没有匹配的命令;/help 查看可用命令")
	case 1:
		c.applyCompletion(items[0])
		c.setStatus(items[0].Desc)
	default:
		if c.app != nil {
			_, height := c.app.Size()
			if c.completionRoom(height) == 0 {
				c.setStatus("终端高度不足,无法显示命令候选")
				return true
			}
		}
		c.completing = &completion{items: items}
		c.redraw()
	}
	return true
}

// applyCompletion 用候选替换草稿里的命令名(保留前导空白);只在命令名末尾触发,故没有参数要保留。
func (c *ChatApp) applyCompletion(cand command.Candidate) {
	text := c.editor.Text()
	lead := text[:len(text)-len(strings.TrimLeftFunc(text, unicode.IsSpace))]
	c.editor.SetText(lead + cand.Insert)
	c.closeCompletion()
}

func (c *ChatApp) closeCompletion() {
	if c.completing != nil {
		c.completing = nil
		c.redraw()
	}
}

// handleCompletionKey consumes only picker keys; unrelated keys can still scroll chat.
func (c *ChatApp) handleCompletionKey(key tui.KeyEvent) bool {
	cp := c.completing
	if cp == nil || key.Mod != tui.ModNone {
		return false
	}
	switch key.Key {
	case tui.KeyUp:
		cp.sel = (cp.sel - 1 + len(cp.items)) % len(cp.items)
	case tui.KeyDown:
		cp.sel = (cp.sel + 1) % len(cp.items)
	case tui.KeyEnter:
		picked := cp.items[cp.sel]
		c.applyCompletion(picked)
		c.setStatus("已填入 " + picked.Insert + ";补参数或再按回车执行")
	case tui.KeyEscape, tui.KeyTab:
		c.closeCompletion()
		c.setStatus("已关闭候选")
	case tui.KeyLeft, tui.KeyRight, tui.KeyHome, tui.KeyEnd:
		c.closeCompletion()
		return false
	default:
		return false
	}
	c.redraw()
	return true
}

func (c *ChatApp) completionRoom(height int) int {
	// Root padding (2), header and status (2), four gaps, transcript border and padding (4).
	return max(0, height-c.editor.Height()-12)
}

func (c *ChatApp) completionPanel(width, height int) *tui.Element {
	if c.completing == nil {
		return nil
	}
	room := c.completionRoom(height)
	if room == 0 || width <= 0 {
		c.completing = nil
		return nil
	}
	rows := c.completionRows(room)
	panel := tui.New(tui.WithDirection(tui.Column), tui.WithHeight(len(rows)))
	for _, row := range rows {
		panel.AddChild(tui.New(tui.WithHeight(1), tui.WithWrap(false),
			tui.WithTextStyle(tui.NewStyle().Dim()), tui.WithText(clipLine(row, width))))
	}
	return panel
}

func (c *ChatApp) completionRows(room int) []string {
	cp := c.completing
	if cp == nil || room < 1 {
		return nil
	}
	showKeys := room > 1
	if showKeys {
		room--
	}
	count := min(room, completionMaxRows, len(cp.items))
	cp.scroll = min(cp.scroll, len(cp.items)-count)
	cp.scroll = min(max(cp.scroll, cp.sel-count+1), cp.sel)
	rows := make([]string, 0, count+1)
	for i := cp.scroll; i < cp.scroll+count; i++ {
		it := cp.items[i]
		mark := "  "
		if i == cp.sel {
			mark = "> "
		}
		row := mark + it.Insert
		if it.Args != "" {
			row += " " + it.Args
		}
		rows = append(rows, row+"  · "+it.Desc)
	}
	if showKeys {
		keys := "  ↑↓ 选择 · Enter 填入 · Esc 关闭"
		if len(cp.items) > count {
			keys = fmt.Sprintf("  (%d/%d) ↑↓ 选择 · Enter 填入 · Esc 关闭", cp.sel+1, len(cp.items))
		}
		rows = append(rows, keys)
	}
	return rows
}
