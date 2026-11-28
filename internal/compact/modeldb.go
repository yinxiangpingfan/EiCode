// modeldb.go 内置常见模型的窗口表;config.yaml 可覆写,未知模型走默认值。
package compact

import "strings"

// ModelInfo 内置模型表的一行。
type ModelInfo struct {
	Model         string
	ContextWindow int
	MaxOutput     int
}

// modelTable 常见模型的窗口与最大输出(按模型 id 子串匹配,长的在前)。
var modelTable = []ModelInfo{
	// Anthropic
	{"claude-opus-4-7", 1_000_000, 64_000},
	{"claude-opus-4-6", 1_000_000, 64_000},
	{"claude-sonnet-4-6", 1_000_000, 64_000},
	{"claude-sonnet-4-5", 200_000, 64_000},
	{"claude-opus-4-5", 200_000, 64_000},
	{"claude-opus-4-1", 200_000, 32_000},
	{"claude-sonnet-4-1", 200_000, 64_000},
	{"claude-opus-4", 200_000, 32_000},
	{"claude-sonnet-4", 200_000, 64_000},
	{"claude-3-7-sonnet", 200_000, 64_000},
	{"claude-3-5-haiku", 200_000, 8_192},
	{"claude-3-5-sonnet", 200_000, 8_192},
	{"claude-3-opus", 200_000, 4_096},
	{"claude-3-haiku", 200_000, 4_096},
	// OpenAI
	{"gpt-5.2", 400_000, 128_000},
	{"gpt-5.1", 400_000, 128_000},
	{"gpt-5", 400_000, 128_000},
	{"gpt-4.1", 1_000_000, 32_000},
	{"gpt-4o", 128_000, 16_384},
	{"o3", 200_000, 100_000},
	{"o4-mini", 200_000, 100_000},
	// Gemini(openai 兼容端点下常见)
	{"gemini-3", 1_000_000, 64_000},
	{"gemini-2.5", 1_048_576, 65_536},
	{"gemini-2.0", 1_048_576, 8_192},
	// DeepSeek
	{"deepseek-v4", 128_000, 8_192},
	{"deepseek-reasoner", 128_000, 64_000},
	{"deepseek-chat", 128_000, 8_192},
	// 其它开源/兼容端点常见名
	{"qwen3-coder", 1_000_000, 64_000},
	{"qwen3-max", 256_000, 32_000},
	{"qwen3", 262_144, 32_000},
	{"kimi-k2", 256_000, 32_000},
	{"glm-5", 200_000, 32_000},
	{"glm-4.5", 128_000, 96_000},
	{"llama-4", 1_000_000, 16_384},
}

// LookupModel 按模型 id 查内置表(大小写不敏感的子串匹配,命中多个取最长模式)。
func LookupModel(model string) (Limits, bool) {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return Limits{}, false
	}
	best := -1
	var found Limits
	for i, e := range modelTable {
		pat := strings.ToLower(e.Model)
		if strings.Contains(m, pat) && (best < 0 || len(pat) > len(modelTable[best].Model)) {
			best, found = i, Limits{ContextWindow: e.ContextWindow, MaxOutput: e.MaxOutput}
		}
	}
	if best < 0 {
		return Limits{}, false
	}
	return found, true
}

// LimitsFor 按模型与配置覆写得到有效窗口:
// 配置 >0 的字段优先,否则查内置表,都没有用默认值(200k / 32k)。
func LimitsFor(model string, cfgContext, cfgMaxOutput int) Limits {
	lim := Limits{ContextWindow: cfgContext, MaxOutput: cfgMaxOutput}
	if lim.ContextWindow <= 0 || lim.MaxOutput <= 0 {
		if known, ok := LookupModel(model); ok {
			if lim.ContextWindow <= 0 {
				lim.ContextWindow = known.ContextWindow
			}
			if lim.MaxOutput <= 0 {
				lim.MaxOutput = known.MaxOutput
			}
		}
	}
	return lim.Normalized()
}
