package compact

import (
	"strings"
	"testing"

	"eicode/internal/llm"
)

func user(text string) llm.Message {
	return llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: text}}}
}

func assistant(text string) llm.Message {
	return llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: text}}}
}

func envMsg() llm.Message {
	m := user("<env>cwd</env>")
	m.Origin = llm.OriginEnv
	return m
}

func toolUseMsg(id, name string) llm.Message {
	return llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockToolUse,
		ToolUse: &llm.ToolUse{ID: id, Name: name, Input: []byte(`{"path":"a.go"}`)}}}}
}

func toolResultMsg(id, name, content string) llm.Message {
	return llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockToolResult,
		ToolResult: &llm.ToolResult{ToolID: id, Name: name, Content: content}}}}
}

// ────────────────────────────── L1:单消息合计预算 ──────────────────────────────

type memSpill struct{ paths []string }

func (m *memSpill) WriteSpill(toolName, content string) string {
	p := "/spill/" + toolName + "-" + strings.Repeat("x", 1) + string(rune(len(m.paths)+'0')) + ".txt"
	m.paths = append(m.paths, p)
	return p
}

func TestLimitToolResultsSpillsLargestFirst(t *testing.T) {
	big := strings.Repeat("a", 60<<10)
	mid := strings.Repeat("b", 30<<10)
	small := strings.Repeat("c", 20<<10) // 合计 110 KiB > 100 KiB 预算
	msg := llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{
		{Kind: llm.BlockToolResult, ToolResult: &llm.ToolResult{ToolID: "1", Name: "bash", Content: small}},
		{Kind: llm.BlockToolResult, ToolResult: &llm.ToolResult{ToolID: "2", Name: "bash", Content: mid}},
		{Kind: llm.BlockToolResult, ToolResult: &llm.ToolResult{ToolID: "3", Name: "read", Content: big}},
	}}
	w := &memSpill{}
	st := NewReplacementState()
	out := ApplyL1([]llm.Message{msg}, MaxToolResultTotalBytes, st, w)
	if ToolResultTotal(out[0]) > MaxToolResultTotalBytes {
		t.Fatalf("合计应回落到预算内: %d", ToolResultTotal(out[0]))
	}
	// 最大的 big 先被写盘(60K→3K 后合计 53K 已在预算内),mid 与 small 保留原文
	r3, r2, r1 := out[0].Blocks[2].ToolResult, out[0].Blocks[1].ToolResult, out[0].Blocks[0].ToolResult
	if !strings.Contains(r3.Content, "bytes omitted") || !strings.Contains(r3.Content, "is saved to ") {
		t.Fatalf("big 应写盘: %.200s", r3.Content[2040:])
	}
	if r2.Content != mid {
		t.Fatalf("预算已满足,mid 不应再写盘: %d", len(r2.Content))
	}
	if r1.Content != small {
		t.Fatalf("small 不应被动: %d", len(r1.Content))
	}
	if len(w.paths) != 1 {
		t.Fatalf("应只写最大的一个: %v", w.paths)
	}
	// 原始历史不被修改:存的是原文
	if msg.Blocks[2].ToolResult.Content != big {
		t.Fatal("入参消息不得被修改(历史存原文)")
	}
}

// 决策冻结:第一轮写盘失败 → 冻结为 truncated 预览;第二轮即使写盘能成功,预览字节也不变。
func TestL1DecisionFrozenAcrossTurns(t *testing.T) {
	msg := toolResultMsg("1", "bash", strings.Repeat("q", 150<<10))
	st := NewReplacementState()
	// 第一轮:写盘失败
	fail := SpillFunc(func(string, string) string { return "" })
	out1 := ApplyL1([]llm.Message{msg}, MaxToolResultTotalBytes, st, fail)
	c1 := out1[0].Blocks[0].ToolResult.Content
	if !strings.Contains(c1, "truncated") {
		t.Fatalf("第一轮应退回纯截断: %.200s", c1[2040:])
	}
	// 第二轮:写盘恢复,但决策已冻结,预览必须逐字节相同
	ok := &memSpill{}
	out2 := ApplyL1([]llm.Message{msg}, MaxToolResultTotalBytes, st, ok)
	c2 := out2[0].Blocks[0].ToolResult.Content
	if c1 != c2 {
		t.Fatal("冻结后预览字节不得变化(否则前缀缓存失效)")
	}
	if len(ok.paths) != 0 {
		t.Fatal("冻结为截断的块不应再尝试写盘")
	}
	// 第三轮:依旧相同
	out3 := ApplyL1([]llm.Message{msg}, MaxToolResultTotalBytes, st, ok)
	if out3[0].Blocks[0].ToolResult.Content != c1 {
		t.Fatal("第三轮仍应逐字节相同")
	}
}

// 已替换的块用同一串预览;预算内的块冻结为「不替换」。
func TestL1NoopWhenWithinBudgetAndFreezeSkip(t *testing.T) {
	msg := toolResultMsg("1", "read", strings.Repeat("s", 10<<10))
	st := NewReplacementState()
	w := &memSpill{}
	out := ApplyL1([]llm.Message{msg}, MaxToolResultTotalBytes, st, w)
	if len(out) != 1 || out[0].Blocks[0].ToolResult.Content != msg.Blocks[0].ToolResult.Content {
		t.Fatal("预算内不应改动")
	}
	// 下一轮把预算调到 0 以外的小值:决策已冻结为不替换,依旧原文
	out = ApplyL1([]llm.Message{msg}, 1<<10, st, w)
	if out[0].Blocks[0].ToolResult.Content != msg.Blocks[0].ToolResult.Content {
		t.Fatal("冻结为不替换的块不得再被替换")
	}
	if len(w.paths) != 0 {
		t.Fatal("不应写盘")
	}
}

// 无变化时返回入参本身(同一底层数组),避免无谓拷贝。
func TestL1ReturnsInputWhenUnchanged(t *testing.T) {
	in := []llm.Message{toolResultMsg("1", "read", "short")}
	st := NewReplacementState()
	out := ApplyL1(in, MaxToolResultTotalBytes, st, &memSpill{})
	if &out[0] != &in[0] {
		t.Fatal("无变化应返回入参本身")
	}
}

// ────────────────────────────── 阈值与窗口 ──────────────────────────────

func TestThresholdFormula(t *testing.T) {
	cases := []struct {
		lim  Limits
		want int
	}{
		{Limits{200_000, 64_000}, 148_000}, // 200k - min(64k,32k)=32k - 20k
		{Limits{200_000, 8_000}, 172_000},  // 200k - 8k - 20k
		{Limits{1_000_000, 64_000}, 948_000},
		{Limits{0, 0}, 148_000},          // 未知模型默认 200k/32k
		{Limits{40_000, 32_000}, 10_000}, // 小窗口:阈值不为负,至少 1/4
	}
	for _, c := range cases {
		if got := c.lim.Threshold(); got != c.want {
			t.Errorf("%+v: got %d want %d", c.lim, got, c.want)
		}
	}
}

func TestLimitsForConfigOverrideAndTable(t *testing.T) {
	if l := LimitsFor("claude-sonnet-4-5", 0, 0); l.ContextWindow != 200_000 || l.MaxOutput != 64_000 {
		t.Fatalf("内置表: %+v", l)
	}
	if l := LimitsFor("unknown-model-xyz", 0, 0); l.ContextWindow != DefaultContextWindow || l.MaxOutput != DefaultMaxOutput {
		t.Fatalf("未知模型默认: %+v", l)
	}
	if l := LimitsFor("unknown-model-xyz", 123_456, 7_000); l.ContextWindow != 123_456 || l.MaxOutput != 7_000 {
		t.Fatalf("配置覆写: %+v", l)
	}
	if l := LimitsFor("gpt-4o", 0, 0); l.ContextWindow != 128_000 {
		t.Fatalf("gpt-4o: %+v", l)
	}
}

func TestEstimateTokens(t *testing.T) {
	if got := EstimateTokens(strings.Repeat("a", 4000)); got != 1000 {
		t.Fatalf("估算: %d", got)
	}
	if got := EstimateMessage(user(strings.Repeat("b", 800))); got != 200 {
		t.Fatalf("消息估算: %d", got)
	}
}

// ────────────────────────────── 切分 ──────────────────────────────

func TestSplitHistoryKeepsEnvAndRecent(t *testing.T) {
	hist := []llm.Message{envMsg()}
	for i := 0; i < 20; i++ { // 每轮 ≈ 2000+4000 字节 ≈ 1500 token,20 轮 ≈ 30k token
		hist = append(hist, user(strings.Repeat("u", 2000)), assistant(strings.Repeat("a", 4000)))
	}
	sp := SplitHistory(hist)
	if len(sp.Head) != 1 || sp.Head[0].Origin != llm.OriginEnv {
		t.Fatalf("环境快照应置顶保留: %+v", sp.Head)
	}
	if len(sp.Old) == 0 {
		t.Fatal("应有可压缩旧段")
	}
	if len(sp.Recent) < MinKeepMessages {
		t.Fatalf("至少保留 %d 条: %d", MinKeepMessages, len(sp.Recent))
	}
	// 近期原文 token 预算:至少达到 KeepRecentTokens(除非历史本身很短)
	if Est := EstimateHistory(sp.Recent); Est < KeepRecentTokens {
		t.Fatalf("近期原文应累计到预算: %d", Est)
	}
	if sp.KeepFrom != 1+len(sp.Old) {
		t.Fatalf("KeepFrom: %d", sp.KeepFrom)
	}
	// 拼回去应等于原历史
	if n := len(sp.Head) + len(sp.Old) + len(sp.Recent); n != len(hist) {
		t.Fatalf("切分应无损: %d vs %d", n, len(hist))
	}
}

func TestSplitHistoryNeverBreaksToolPairs(t *testing.T) {
	hist := []llm.Message{envMsg()}
	// 大量旧消息撑起旧段(每轮 ≈ 3000 字节 ≈ 750 token)
	for i := 0; i < 30; i++ {
		hist = append(hist, user(strings.Repeat("u", 3000)), assistant(strings.Repeat("a", 3000)))
	}
	// 末尾放一个工具调用对,且让它落在切分点附近
	hist = append(hist,
		user("do it"),
		toolUseMsg("t1", "read"),
		toolResultMsg("t1", "read", strings.Repeat("r", 200)),
		assistant("done"),
	)
	sp := SplitHistory(hist)
	if len(sp.Recent) == 0 {
		t.Fatal("应有近期原文")
	}
	if isToolResultMessage(sp.Recent[0]) {
		t.Fatal("近期原文不能以孤立的 tool_result 开头")
	}
	if len(sp.Old) > 0 && hasToolUse(sp.Old[len(sp.Old)-1]) {
		t.Fatal("旧段不能以未配对的 tool_use 结尾")
	}
}

func TestSplitHistoryShortHistoryHasNoOld(t *testing.T) {
	hist := []llm.Message{envMsg(), user("hi"), assistant("hello")}
	sp := SplitHistory(hist)
	if len(sp.Old) != 0 || len(sp.Recent) != 2 {
		t.Fatalf("短历史应无旧段: %+v", sp)
	}
}

func TestSplitIntoRoundsAndDropOldest(t *testing.T) {
	hist := []llm.Message{
		user("q1"), toolUseMsg("t1", "read"), toolResultMsg("t1", "read", "r1"), assistant("a1"),
		user("q2"), assistant("a2"),
		user("q3"), assistant("a3"),
	}
	rounds := SplitIntoRounds(hist)
	if len(rounds) != 3 || rounds[0].start != 0 || rounds[0].end != 4 || rounds[1].start != 4 || rounds[2].end != len(hist) {
		t.Fatalf("轮次分组: %+v", rounds)
	}
	got := DropOldestRounds(hist, 1)
	if got[0].Text() != "q2" {
		t.Fatalf("丢最旧一组后应从 q2 开始: %+v", got[0])
	}
}

// ────────────────────────────── 摘要解析与超限识别 ──────────────────────────────

func TestExtractSummaryDropsAnalysis(t *testing.T) {
	out := "<analysis>draft notes</analysis>\n<summary>\n1. Primary Request...\n2. ...\n</summary>"
	s, err := ExtractSummary(out)
	if err != nil || !strings.Contains(s, "Primary Request") || strings.Contains(s, "draft") {
		t.Fatalf("摘要提取: %q %v", s, err)
	}
	if _, err := ExtractSummary("<analysis>only draft</analysis>"); err == nil {
		t.Fatal("空摘要应报错")
	}
	if _, err := ExtractSummary(""); err == nil {
		t.Fatal("空输出应报错")
	}
}

func TestIsOverflowErr(t *testing.T) {
	cases := map[string]bool{
		"anthropic: prompt_too_long: foo":            true,
		"context_length_exceeded":                    true,
		"HTTP 400: maximum context length is 128000": true,
		"连接失败":                                       false,
		"model response truncated":                   false,
	}
	for msg, want := range cases {
		if got := IsOverflowErr(errString(msg)); got != want {
			t.Errorf("%q: got %v want %v", msg, got, want)
		}
	}
}

type errString string

func (e errString) Error() string { return string(e) }

// ────────────────────────────── 熔断器 ──────────────────────────────

func TestBreakerTripsAfterThreeFailures(t *testing.T) {
	var b Breaker
	for i := 0; i < MaxAutoFailures-1; i++ {
		b.RecordFailure()
		if b.Tripped() {
			t.Fatalf("第 %d 次失败不应熔断", i+1)
		}
	}
	b.RecordFailure()
	if !b.Tripped() {
		t.Fatal("连续 3 次失败应熔断")
	}
	b.RecordSuccess()
	if b.Tripped() {
		t.Fatal("成功后应恢复")
	}
}

// ────────────────────────────── 重注入 ──────────────────────────────

func TestRecentReadSnippetsOnlyUsesSuccessfulHistoricalReads(t *testing.T) {
	ok := func(id, text string) llm.Message { return toolResultMsg(id, "read", text) }
	denied := ok("denied", "must not be injected")
	denied.Blocks[0].ToolResult.IsError = true
	old := []llm.Message{
		toolUseMsg("old", "read"), ok("old", "old snapshot"),
		toolUseMsg("new", "read"), ok("new", "new snapshot"),
		toolUseMsg("denied", "read"), denied,
		toolUseMsg("unmatched", "read"), ok("another", "unmatched result"),
	}
	got := RecentReadSnippets(old)
	if len(got) != 1 || got[0].Path != "a.go" || got[0].Content != "new snapshot" {
		t.Fatalf("expected newest authorized snapshot, got %+v", got)
	}
}
