// split.go L2 切分:把历史切成「待摘要旧段」与「保留近期原文」,
// 切分点对齐消息边界,绝不拆散 assistant(tool_use) 与 user(tool_result)。
package compact

import (
	"eicode/internal/llm"
)

// Split 切分结果。
type Split struct {
	Head     []llm.Message // 置顶不变的部分(环境快照等 Origin 非空的会话首条消息)
	Old      []llm.Message // 待摘要的旧段
	Recent   []llm.Message // 保留的近期原文(≤ KeepRecentTokens 且 ≥ MinKeepMessages 条)
	KeepFrom int           // Recent 在原历史中的起始下标(供持久化标记)
}

// SplitHistory 按近期原文预算切分历史:
//   - 首条 Origin=env 的消息始终置顶不参与压缩(保前缀缓存);
//   - 从尾部倒序累计 token,直到达到 KeepRecentTokens 或至少 MinKeepMessages 条;
//   - 切分点落在工具调用对中间时向前扩展到该 assistant(tool_use) 之前。
func SplitHistory(hist []llm.Message, syntheticPrefix ...int) Split {
	sp := Split{}
	rest := hist
	if len(rest) > 0 && rest[0].Origin == llm.OriginEnv {
		sp.Head = rest[:1]
		rest = rest[1:]
	}
	if len(rest) == 0 {
		return sp
	}
	// 从尾部倒序:至少 MinKeepMessages 条,且 token 总量达到 KeepRecentTokens 后才停止。
	cut := len(rest)
	tokens := 0
	for cut > 0 && (len(rest)-cut < MinKeepMessages || tokens < KeepRecentTokens) {
		cut--
		tokens += EstimateMessage(rest[cut])
	}
	// 切分点向前对齐:不能把 assistant(tool_use) 与其后继 tool_result 拆开。
	for cut > 0 && hasToolUse(rest[cut-1]) {
		cut--
	}
	// 切分点向后对齐:保留段不能以孤立的 tool_result 开头(向前走过了头时回退)。
	for cut < len(rest) && isToolResultMessage(rest[cut]) {
		cut++
	}
	if cut >= len(rest) {
		return Split{Head: sp.Head, KeepFrom: len(hist)} // 旧段为空:无可压缩内容
	}
	keepFrom := len(sp.Head) + cut
	if len(syntheticPrefix) > 0 && keepFrom <= syntheticPrefix[0] {
		return Split{Head: sp.Head, Recent: rest, KeepFrom: len(sp.Head)}
	}
	return Split{Head: sp.Head, Old: rest[:cut], Recent: rest[cut:], KeepFrom: keepFrom}
}

// hasToolUse 消息含 tool_use 块。
func hasToolUse(m llm.Message) bool {
	for _, b := range m.Blocks {
		if b.Kind == llm.BlockToolUse {
			return true
		}
	}
	return false
}

// isToolResultMessage 消息以 tool_result 块组成(工具结果回灌消息)。
func isToolResultMessage(m llm.Message) bool {
	for _, b := range m.Blocks {
		if b.Kind == llm.BlockToolResult {
			return true
		}
	}
	return false
}

// round 一个 API 轮次在历史中的区间 [start, end)。
type round struct {
	start, end int
}

// SplitIntoRounds 按轮次分组:一个非 tool_result 的 user 消息开启新一轮,
// 其后的 assistant / user(tool_result) 交替都属于这一轮。
func SplitIntoRounds(hist []llm.Message) []round {
	var out []round
	start := 0
	for i, m := range hist {
		if i > start && m.Role == llm.RoleUser && !isToolResultMessage(m) {
			out = append(out, round{start, i})
			start = i
		}
	}
	if start < len(hist) {
		out = append(out, round{start, len(hist)})
	}
	return out
}

// DropOldestRounds 丢弃最旧的 n 个轮次组,返回剩余消息(保持配对完整)。
func DropOldestRounds(hist []llm.Message, n int) []llm.Message {
	if n <= 0 || len(hist) == 0 {
		return hist
	}
	rounds := SplitIntoRounds(hist)
	if n >= len(rounds) {
		return hist[len(hist):] // 全部丢弃(调用方保证不会发生)
	}
	return hist[rounds[n-1].end:]
}

// PairStart 往前找到某条消息所属轮次的起点。
func PairStart(hist []llm.Message, i int) int {
	for ; i > 0; i-- {
		if hist[i].Role == llm.RoleUser && !isToolResultMessage(hist[i]) {
			return i
		}
	}
	return 0
}
