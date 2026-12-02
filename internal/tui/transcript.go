package tui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	tui "github.com/grindlemire/go-tui"

	"eicode/internal/llm"
)

const maxTailPad = 3

type rowAction uint8

const (
	noAction rowAction = iota
	toggleTool
	toggleThinking
	toggleHook
)

type chatRow struct {
	text   string
	style  tui.Style
	spans  []tui.TextSpan
	action rowAction
}

type rowHit struct {
	entry  int
	action rowAction
}

type transcript struct {
	entries []msgView
	rows    [][]chatRow
	ends    []int
	valid   int // number of entries with a valid cumulative height

	width, height int
	total         int
	tailEnd       int
	offset        int
	follow        bool
	revealRow     *rowHit
	panel         *tui.Element
	visible       []rowHit
	markdown      *tui.Buffer
}

func (t *transcript) append(v msgView) int {
	t.entries = append(t.entries, v)
	t.rows = append(t.rows, nil)
	t.ends = append(t.ends, t.start(len(t.ends)))
	return len(t.entries) - 1
}

func (t *transcript) removeLast() {
	i := len(t.entries) - 1
	t.invalidate(i)
	t.entries[i] = msgView{}
	t.entries, t.rows, t.ends = t.entries[:i], t.rows[:i], t.ends[:i]
}

func (t *transcript) invalidate(i int) {
	t.rows[i] = nil
	t.valid = min(t.valid, i)
}

func (t *transcript) page() int { return max(1, t.height-1) }

func (t *transcript) maxScroll() int {
	return max(0, max(t.total, t.tailEnd)-t.height)
}

func (t *transcript) scrollBy(delta int) bool {
	end := t.maxScroll()
	previous := t.offset
	t.offset = min(max(0, t.offset+delta), end)
	t.follow = t.offset == end
	return t.offset != previous
}

func (t *transcript) start(i int) int {
	if i == 0 {
		return 0
	}
	return t.ends[i-1]
}

func (t *transcript) entryAt(y int) int {
	return sort.Search(len(t.ends), func(i int) bool { return t.ends[i] > y })
}

func (t *transcript) reveal(i int, action rowAction) {
	t.revealRow = &rowHit{entry: i, action: action}
}

func (t *transcript) hit(y int) (int, rowAction) {
	i := y - t.panel.ContentRect().Y
	if i >= 0 && i < len(t.visible) {
		return t.visible[i].entry, t.visible[i].action
	}
	return 0, noAction
}

func (t *transcript) layout(width, height int) {
	anchor, line := len(t.entries), 0
	if !t.follow {
		anchor = t.entryAt(t.offset)
		line = t.offset - t.start(anchor)
	}
	if !t.follow || width != t.width || height != t.height {
		t.tailEnd = 0
	}
	if width != t.width {
		clear(t.rows)
		t.valid = 0
	}
	t.width, t.height = width, height
	end := t.start(t.valid)
	for i := t.valid; i < len(t.entries); i++ {
		if t.rows[i] == nil {
			t.rows[i] = t.renderEntry(t.entries[i], width)
		}
		end += len(t.rows[i])
		t.ends[i] = end
	}
	t.total, t.valid = end, len(t.entries)
	if t.follow {
		// Closing markup can remove a temporary row. Keep the viewport in place
		// within a small tail pad that subsequent text can fill.
		pad := min(maxTailPad, max(0, height-2))
		t.tailEnd = min(max(t.tailEnd, end), end+pad)
	}
	if anchor < len(t.entries) {
		t.offset = t.start(anchor) + min(line, len(t.rows[anchor])-1)
	}

	// Keep the clicked header visible while adding as much of the detail as fits.
	if target := t.revealRow; target != nil {
		t.revealRow = nil
		if target.entry < len(t.entries) && height > 0 {
			i := target.entry
			y := t.start(i)
			for _, row := range t.rows[i] {
				if row.action == target.action {
					break
				}
				y++
			}
			endDetail := min(t.ends[i]-1, y+height)
			t.offset = min(y, max(t.offset, endDetail-height))
			t.follow = t.offset >= t.maxScroll()
		}
	}
	if t.follow {
		t.offset = t.maxScroll()
	} else {
		t.offset = min(t.offset, t.maxScroll())
	}
}

func newChatPanel() *tui.Element {
	return tui.New(tui.WithDirection(tui.Column), tui.WithFlexGrow(1),
		tui.WithBorder(tui.BorderSingle), tui.WithBorderStyle(tui.NewStyle().Foreground(tui.Cyan)),
		tui.WithPadding(1), tui.WithScrollable(tui.ScrollVertical), tui.WithScrollOffset(0, 0),
		tui.WithScrollbarHidden(true))
}

func (t *transcript) drawVisible(panel *tui.Element, width, height int) {
	t.layout(max(1, width), max(0, height))
	t.panel = panel
	t.visible = t.visible[:0]
	i := t.entryAt(t.offset)
	y := t.offset
	for ; i < len(t.rows) && len(t.visible) < height; i++ {
		start := t.start(i)
		for _, row := range t.rows[i][max(0, y-start):] {
			if len(t.visible) == height {
				break
			}
			opts := []tui.Option{tui.WithHeight(1), tui.WithWrap(false)}
			if row.spans != nil {
				opts = append(opts, tui.WithRichText(row.spans...))
			} else {
				opts = append(opts, tui.WithText(row.text), tui.WithTextStyle(row.style))
			}
			panel.AddChild(tui.New(opts...))
			t.visible = append(t.visible, rowHit{entry: i, action: row.action})
			y++
		}
	}
}

func (tr *transcript) renderEntry(v msgView, width int) []chatRow {
	dim := tui.NewStyle().Dim()
	red := tui.NewStyle().Foreground(tui.Red)
	var rows []chatRow
	line := func(text string, style tui.Style, action rowAction) {
		rows = append(rows, chatRow{text: clipLine(text, width), style: style, action: action})
	}
	if v.Notice != "" {
		rows = appendPlain(rows, v.Notice, "", width, dim)
		return append(rows, chatRow{})
	}
	if v.Compact != "" {
		// 压缩分割线:一条居中的 dim 分隔,前后各空一行
		rows = append(rows, chatRow{})
		label := "── " + v.Compact + " ──"
		pad := max(0, (width-tui.StringWidth(label))/2)
		rows = append(rows, chatRow{text: strings.Repeat(" ", pad) + clipLine(label, width), style: tui.NewStyle().Foreground(tui.Yellow).Dim()})
		return append(rows, chatRow{})
	}
	if h := v.Hook; h != nil {
		dim, red, yellow := tui.NewStyle().Dim(), tui.NewStyle().Foreground(tui.Red), tui.NewStyle().Foreground(tui.Yellow)
		style, status := dim, h.Status
		switch h.Status {
		case "failed":
			style, status = red, "失败"
		case "denied":
			style, status = yellow, "已拒绝"
		}
		arrow := "▸"
		if h.Expanded {
			arrow = "▾"
		}
		text := fmt.Sprintf("%s ⚙ hook %s · %s", arrow, h.ID, h.Event)
		if h.Actions != "" {
			text += " · " + h.Actions
		}
		text += " · " + status
		if h.ElapsedMS > 0 {
			text += fmt.Sprintf(" %.1fs", float64(h.ElapsedMS)/1000)
		}
		line(text, style, toggleHook)
		if h.Expanded && h.Output != "" {
			rows = appendPlain(rows, limitDetail(h.Output, 2000), "  ", width, dim)
		}
		return rows
	}
	if a := v.Approval; a != nil {
		yellow := tui.NewStyle().Foreground(tui.Yellow).Bold()
		green := tui.NewStyle().Foreground(tui.Green)
		red := tui.NewStyle().Foreground(tui.Red)
		if a.Resolved {
			label, style := "已取消", dim
			switch a.Choice {
			case "once":
				label, style = "✓ 已允许(本次)", green
			case "always":
				label, style = "✓ 已允许(始终,已写入本地规则)", green
			case "reject":
				label, style = "✗ 已拒绝", red
			case "save_failed":
				label, style = "✗ 本地授权未生效", red
			}
			line(fmt.Sprintf("%s %s · %s", label, a.Tool, clipLine(a.Summary, max(10, width-24))), style, noAction)
			return append(rows, chatRow{})
		}
		line("⚠ 权限询问 · "+a.Tool+" · "+a.RuleID, yellow, noAction)
		rows = appendPlain(rows, a.Summary, "  ", width, tui.NewStyle().Bold())
		if a.Reason != "" {
			rows = appendPlain(rows, limitDetail(a.Reason, 2000), "  ", width, dim)
		}
		if a.OnceOnly {
			line("  [y] 本次允许   [n] 拒绝", yellow, noAction)
		} else {
			line("  [y] 本次允许   [a] 始终允许   [n] 拒绝", yellow, noAction)
		}
		line("  (输入框为空时按对应键应答)", dim, noAction)
		return append(rows, chatRow{})
	}
	if t := v.Tool; t != nil {
		arrow, status, style := "▸", "…", dim
		if t.Expanded {
			arrow = "▾"
		}
		switch {
		case t.Interrupted:
			status = "已中断"
		case t.IsError:
			status, style = "✗", red
		case t.Done:
			status = "✓"
		}
		if t.ElapsedMS > 0 {
			status += fmt.Sprintf(" %.1fs", float64(t.ElapsedMS)/1000)
		}
		prefix := fmt.Sprintf("%s %s · %s", arrow, t.Name, status)
		badge := ""
		if t.PermRuleID != "" {
			badge = "  ‹" + t.PermRuleID + "›"
		}
		if summary := clipLine(t.Summary, width-tui.StringWidth(prefix+badge)-2); summary != "" {
			prefix += "  " + summary
		}
		line(prefix+badge, style, toggleTool)
		if t.Expanded {
			if t.PermRuleID != "" {
				rows = appendPlain(rows, "权限: "+t.PermRuleID, "  ", width, dim)
			}
			if t.PermReason != "" {
				rows = appendPlain(rows, limitDetail(t.PermReason, 2000), "  ", width, dim)
			}
			if t.Done && !t.IsError && t.Diff != "" {
				line("  差异", dim.Bold(), noAction)
				rows = appendToolDiff(rows, t.Diff, width, dim)
			}
			if t.WritePreview != nil {
				rows = appendWritePreview(rows, t, width, dim)
			} else if t.Args != "" {
				line("  参数", dim.Bold(), noAction)
				args := limitDetail(t.Args, 8<<10)
				var pretty bytes.Buffer
				if json.Indent(&pretty, []byte(args), "", "  ") == nil {
					args = pretty.String()
				}
				rows = appendPlain(rows, args, "  ", width, dim)
			}
			if t.Script != "" {
				line("  脚本", dim.Bold(), noAction)
				rows = appendPlain(rows, limitDetail(t.Script, 16<<10), "  ", width, dim)
			}
			if len(t.Calls) > 0 {
				line("  调用", dim.Bold(), noAction)
				for _, c := range t.Calls {
					rows = appendNestedCall(rows, c, width)
				}
			}
			if t.Done {
				output, label := t.Result, "结果"
				if output == "" {
					output = "(空)"
				}
				if t.Spill != "" {
					// 落盘的大结果:展开时读文件(最多 256 KiB);文件已不在就显示截断内容并注明
					if full, err := os.ReadFile(t.Spill); err == nil {
						output = string(full)
						if len(output) > maxSpillView {
							output = output[:maxSpillView] + "\n…(仅显示前 256 KiB,完整内容见文件)"
						}
						label = "结果(完整输出已存:" + t.Spill + ")"
					} else {
						label = "结果(完整输出的文件已不在:" + t.Spill + ")"
					}
				}
				line("  "+label, style.Bold(), noAction)
				rows = appendPlain(rows, limitDetail(output, 64<<10), "  ", width, style)
			}
		}
	} else if v.Role == llm.RoleUser {
		line("你", tui.NewStyle().Foreground(tui.Green).Bold(), noAction)
		rows = appendPlain(rows, v.Text, " ", width, tui.NewStyle())
	} else {
		line("EiCode", tui.NewStyle().Foreground(tui.Cyan).Bold(), noAction)
		if v.Thinking != "" {
			label, arrow := "思考", "▾"
			if v.ThinkMS > 0 {
				label = fmt.Sprintf("思考了 %.1fs", float64(v.ThinkMS)/1000)
			}
			if v.Collapsed {
				arrow = "▸"
			}
			line(arrow+" "+label, dim, toggleThinking)
			if !v.Collapsed {
				rows = appendPlain(rows, v.Thinking, " ", width, dim.Italic())
			}
		}
		if v.Text != "" {
			rows = tr.appendMarkdown(rows, v.Text, width)
		}
		if v.Streaming && v.Text == "" && v.Thinking == "" {
			line("…", dim, noAction)
		}
		if v.Err != "" {
			rows = appendPlain(rows, v.Err, "", width, red)
		}
	}
	return append(rows, chatRow{})
}

// appendNestedCall 一行嵌套调用:状态、工具名、耗时、判定证据,下一行是参数与结果首行。
func appendNestedCall(rows []chatRow, c llm.NestedCall, width int) []chatRow {
	dim := tui.NewStyle().Dim()
	red := tui.NewStyle().Foreground(tui.Red)
	status, style := "✓", dim
	switch {
	case c.Rejected:
		status, style = "⊘", red
	case c.IsError:
		status, style = "✗", red
	}
	line := fmt.Sprintf("    %s %s", status, c.Name)
	if c.ElapsedMS > 0 {
		line += fmt.Sprintf(" %.1fs", float64(c.ElapsedMS)/1000)
	}
	if c.PermRuleID != "" {
		line += "  ‹" + c.PermRuleID + "›"
	}
	rows = append(rows, chatRow{text: clipLine(line, width), style: style})
	detail := strings.ReplaceAll(strings.TrimSpace(c.Args), "\n", " ")
	if len(detail) > 80 {
		detail = detail[:80] + "…"
	}
	if res := strings.TrimSpace(c.Result); res != "" {
		if i := strings.IndexByte(res, '\n'); i >= 0 {
			res = res[:i]
		}
		if len(res) > 120 {
			res = res[:120] + "…"
		}
		detail += "  →  " + res
	}
	if detail != "" {
		rows = appendPlain(rows, detail, "      ", width, dim)
	}
	return rows
}

// maxSpillView 展开落盘结果时最多显示的字节数。
const maxSpillView = 256 << 10

func displayText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\t", "    ")
	return strings.Map(func(r rune) rune {
		if r != '\n' && unicode.IsControl(r) {
			return '�'
		}
		return r
	}, s)
}

func appendPlain(rows []chatRow, s, indent string, width int, style tui.Style) []chatRow {
	if width <= len(indent)+1 {
		indent = ""
	}
	width = max(1, width-len(indent))
	for line := range strings.SplitSeq(displayText(s), "\n") {
		start, w := 0, 0
		for pos := 0; pos < len(line); {
			_, cols, n := tui.NextCluster(line[pos:])
			if w+cols > width && pos > start {
				rows = append(rows, chatRow{text: indent + line[start:pos], style: style})
				start, w = pos, 0
			}
			w += cols
			pos += n
		}
		rows = append(rows, chatRow{text: indent + line[start:], style: style})
	}
	return rows
}

func clipLine(s string, width int) string {
	if width <= 0 {
		return ""
	}
	s, _, _ = strings.Cut(s, "\n")
	s = displayText(s)
	w, ellipsisAt := 0, 0
	for i := 0; i < len(s); {
		_, cols, n := tui.NextCluster(s[i:])
		w += cols
		if w > width {
			return s[:ellipsisAt] + "…"
		}
		i += n
		if w < width {
			ellipsisAt = i
		}
	}
	return s
}

func limitDetail(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit] + "\n…(已截断)"
}

func (t *transcript) appendMarkdown(rows []chatRow, text string, width int) []chatRow {
	const maxCells = 128 << 10
	if len(text) > maxCells {
		return appendPlain(rows, text, "", width, tui.NewStyle())
	}
	el := tui.NewMarkdown(tui.WithMarkdownSource(displayText(text)), tui.WithMarkdownWidth(width)).Render(nil)
	height := el.HeightForWidth(width)
	if height < 1 || height > maxCells/width {
		return appendPlain(rows, text, "", width, tui.NewStyle())
	}
	if t.markdown == nil || t.markdown.Width() != width || t.markdown.Height() < height {
		capacity := height
		if t.markdown != nil && t.markdown.Width() == width {
			capacity = min(maxCells/width, max(height, 2*t.markdown.Height()))
		}
		t.markdown = tui.NewBuffer(width, capacity)
	}
	buf := t.markdown
	buf.ClearRect(tui.NewRect(0, 0, width, height))
	el.RenderTo(buf, width, height)
	for y := range height {
		end := width
		for end > 0 && buf.Cell(end-1, y).IsEmpty() {
			end--
		}
		var spans []tui.TextSpan
		var run strings.Builder
		var style tui.Style
		var link string
		flush := func() {
			if run.Len() > 0 {
				spans = append(spans, tui.TextSpan{Text: run.String(), Style: style, Link: link})
				run.Reset()
			}
		}
		for x := 0; x < end; {
			cell := buf.Cell(x, y)
			if !style.Equal(cell.Style) || link != cell.Link {
				flush()
				style, link = cell.Style, cell.Link
			}
			if cell.Rune == 0 {
				run.WriteByte(' ')
			} else {
				run.WriteRune(cell.Rune)
				run.WriteString(cell.Combining)
			}
			x += max(1, int(cell.Width))
		}
		flush()
		rows = append(rows, chatRow{spans: spans})
	}
	return rows
}
