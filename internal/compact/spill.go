// spill.go L1 预防层(MewCode 式「决策冻结」):原始历史永不修改,每轮请求前基于会话级的
// ReplacementState 生成一份请求视图。每个工具结果的替换决策一旦作出就永久冻结——
// 「替换」的每轮用同一串预览字节,「不替换」的永远跳过——保证发给 API 的前缀逐字节稳定,
// Prompt Cache 不会因为判定翻转(如写盘瞬时失败后恢复)而失效。
package compact

import (
	"fmt"
	"sort"
	"strconv"

	"eicode/internal/llm"
	"eicode/internal/prompts"
)

// SpillWriter 把一份完整结果写盘,返回文件路径;失败返回空串(决策冻结为纯截断预览)。
type SpillWriter interface {
	// WriteSpill 写入完整内容;toolName 用于文件名。
	WriteSpill(toolName, content string) (path string)
}

// SpillFunc 函数式 SpillWriter。
type SpillFunc func(toolName, content string) string

// WriteSpill 实现 SpillWriter。
func (f SpillFunc) WriteSpill(toolName, content string) string { return f(toolName, content) }

// SpillPreview 渲染写盘后的短预览:头 2 KiB + 省略标记(含路径) + 尾 1 KiB;
// 写盘失败(path 为空)时退回纯截断标记。
func SpillPreview(toolName, content, path string) string {
	if len(content) <= SpillHeadBytes+SpillTailBytes {
		return content
	}
	omitted := len(content) - SpillHeadBytes - SpillTailBytes
	head, tail := content[:SpillHeadBytes], content[len(content)-SpillTailBytes:]
	if path == "" {
		return head + fmt.Sprintf(prompts.ToolResultTruncated, omitted, len(content)) + tail
	}
	return head + fmt.Sprintf(prompts.ToolResultSpilled, omitted, len(content), path) + tail
}

// ToolResultTotal 一条消息内全部 tool_result 的合计字节数。
func ToolResultTotal(m llm.Message) int {
	n := 0
	for _, b := range m.Blocks {
		if b.Kind == llm.BlockToolResult && b.ToolResult != nil {
			n += len(b.ToolResult.Content)
		}
	}
	return n
}

// ApplyL1 生成请求视图:对每条 user 消息,按冻结决策应用替换;合计仍超预算的,
// 按体积降序对新块作出「替换」决策(写盘或退回截断)并冻结,直到合计回到预算内。
// 原始 msgs 不被修改;无变化时返回入参本身。
func ApplyL1(msgs []llm.Message, budget int, state *ReplacementState, writer SpillWriter) []llm.Message {
	return applyL1At(msgs, 0, budget, state, writer)
}

func applyL1At(msgs []llm.Message, rawOffset, budget int, state *ReplacementState, writer SpillWriter) []llm.Message {
	if budget <= 0 || state == nil {
		return msgs
	}
	// 同一批结果的查找、选择与落盘必须一起完成,否则并发请求可能看到不同的预览。
	state.mu.Lock()
	defer state.mu.Unlock()
	out := msgs
	for i, m := range msgs {
		rawIndex := rawOffset + i
		if rawIndex < 0 || m.Role != llm.RoleUser || !hasToolResults(m) {
			continue
		}
		view, changed := viewMessage(m, rawIndex, budget, state, writer)
		if !changed {
			continue
		}
		if sameSlice(out, msgs) {
			out = make([]llm.Message, len(msgs))
			copy(out, msgs)
		}
		out[i] = view
	}
	return out
}

// resultKey 以会话原始历史中的位置标识结果。同 ID/同内容的两次结果仍是两个决策。
func resultKey(rawIndex, blockIndex int) string {
	return "v1:" + strconv.Itoa(rawIndex) + ":" + strconv.Itoa(blockIndex)
}

// viewMessage 先应用已冻结的决策,再决定是否替换新块。调用方须持有 state.mu。
func viewMessage(m llm.Message, rawIndex, budget int, state *ReplacementState, writer SpillWriter) (llm.Message, bool) {
	var blocks []llm.Block
	total := 0
	type candidate struct {
		idx, size int
		key       string
	}
	var candidates []candidate
	for i, b := range m.Blocks {
		if b.Kind != llm.BlockToolResult || b.ToolResult == nil {
			continue
		}
		tr := b.ToolResult
		total += len(tr.Content)
		key := resultKey(rawIndex, i)
		if d, ok := state.dec[key]; ok {
			if !d.skip {
				blocks = replaceContent(m, blocks, i, d.preview)
				total += len(d.preview) - len(tr.Content)
			}
		} else if len(tr.Content) >= minSpillableBytes {
			candidates = append(candidates, candidate{i, len(tr.Content), key})
		} else {
			state.freeze(key, replacement{skip: true})
		}
	}

	if total > budget {
		sort.SliceStable(candidates, func(a, b int) bool { return candidates[a].size > candidates[b].size })
	}
	for _, c := range candidates {
		if total <= budget {
			state.freeze(c.key, replacement{skip: true})
			continue
		}
		tr := m.Blocks[c.idx].ToolResult
		path := ""
		if writer != nil {
			path = writer.WriteSpill(tr.Name, tr.Content)
		}
		preview := SpillPreview(tr.Name, tr.Content, path)
		state.freeze(c.key, replacement{preview: preview})
		blocks = replaceContent(m, blocks, c.idx, preview)
		total += len(preview) - c.size
	}
	if blocks == nil {
		return m, false
	}
	m.Blocks = blocks
	return m, true
}

// replaceContent 延迟复制块切片,且不修改原始 ToolResult 对象。
func replaceContent(m llm.Message, blocks []llm.Block, i int, content string) []llm.Block {
	if blocks == nil {
		blocks = append([]llm.Block(nil), m.Blocks...)
	}
	tr := *m.Blocks[i].ToolResult
	tr.Content = content
	blocks[i].ToolResult = &tr
	return blocks
}

// hasToolResults 消息含 tool_result 块。
func hasToolResults(m llm.Message) bool {
	for _, b := range m.Blocks {
		if b.Kind == llm.BlockToolResult {
			return true
		}
	}
	return false
}

// sameSlice 两个切片是否共享底层数组。
func sameSlice(a, b []llm.Message) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	return &a[0] == &b[0]
}
