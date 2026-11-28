// Package compact 实现 EiCode 的上下文管理与压缩:
// L1 预防层(工具结果落盘预算)与 L2 兜底层(LLM 结构化摘要)。
// 契约与不变式的权威定义见本目录 SPEC.md。
package compact

// ────────────────────────────── 常量 ──────────────────────────────

// L1 预防层阈值(字节)。
const (
	// MaxToolResultBytes 单条工具结果超过此大小即写盘,对话内只留短预览(工具层执行)。
	MaxToolResultBytes = 50 << 10
	// SpillHeadBytes / SpillTailBytes 写盘后保留的预览长度。
	SpillHeadBytes = 2 << 10
	SpillTailBytes = 1 << 10
	// MaxToolResultTotalBytes 单条消息内全部 tool_result 的合计上限(请求前 L1 执行)。
	MaxToolResultTotalBytes = 100 << 10
	// minSpillableBytes 小于此长度的结果不参与 L1 合计预算写盘(预览比原文还长就本末倒置)。
	minSpillableBytes = SpillHeadBytes + SpillTailBytes + 64
)

// L2 兜底层:窗口与阈值。
const (
	// DefaultContextWindow 未知模型且未配置时的上下文窗口。
	DefaultContextWindow = 200_000
	// DefaultMaxOutput 未知模型且未配置时的最大输出。
	DefaultMaxOutput = 32_000
	// MaxReserveOutput 阈值公式里参与预留的最大输出上限。
	MaxReserveOutput = 32_000
	// ThresholdBuffer 阈值公式里固定预留的缓冲。
	ThresholdBuffer = 20_000
)

// L2 兜底层:近期原文保留与重注入。
const (
	// KeepRecentTokens 保留近期原文的 token 预算(上限)。
	KeepRecentTokens = 10_000
	// MinKeepMessages 保留近期原文的最少消息条数。
	MinKeepMessages = 5
	// ReinjectMaxFiles 重注入的文件数上限。
	ReinjectMaxFiles = 5
	// ReinjectMinFiles 重注入的文件数下限(不足时按实际数量)。
	ReinjectMinFiles = 3
	// ReinjectPerFileBytes 单文件重注入上限(~5k token,按 4 chars/token)。
	ReinjectPerFileBytes = 20 << 10
	// ReinjectTotalBytes 重注入总上限(~25k token,按 4 chars/token)。
	ReinjectTotalBytes = 100 << 10
)

// Token 估算:~4 chars/token。
const charsPerToken = 4
