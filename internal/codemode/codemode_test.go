package codemode

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"eicode/internal/tool"
)

const coffeeSchema = `{"type":"object","properties":{"drink":{"type":"string","description":"what to order"},"size":{"type":"string","enum":["small","large"]}},"required":["drink","size"],"additionalProperties":false}`

func coffeeCatalog() Catalog {
	return staticCatalog{[]Server{{
		Name: "coffee", Description: "楼下咖啡店", Instructions: "Order coffee.\nOpen 9-5.",
		Tools: []Tool{
			{Name: "mcp__coffee__order_coffee", Description: "Order a coffee", InputSchema: json.RawMessage(coffeeSchema)},
			{Name: "mcp__coffee__menu", Description: "List drinks with prices", InputSchema: json.RawMessage(`{"type":"object","properties":{}}`)},
		},
	}}}
}

type staticCatalog struct{ servers []Server }

func (c staticCatalog) Servers() []Server { return c.servers }

// fakeCaller 记录嵌套调用;res 决定每次调用的结局,block 非空时阻塞到它关闭或 ctx 结束。
type fakeCaller struct {
	mu            sync.Mutex
	calls         []string
	live, maxLive int
	res           func(name string, args json.RawMessage) tool.NestedResult
	block         chan struct{}
}

func (f *fakeCaller) CallNested(ctx context.Context, name string, args json.RawMessage) tool.NestedResult {
	f.mu.Lock()
	f.calls = append(f.calls, name+" "+string(args))
	f.live++
	if f.live > f.maxLive {
		f.maxLive = f.live
	}
	f.mu.Unlock()
	defer func() { f.mu.Lock(); f.live--; f.mu.Unlock() }()
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return tool.NestedResult{Result: tool.Result{Output: tool.Output{Content: "canceled"}, IsError: true}, Rejected: true}
		}
	}
	if f.res != nil {
		return f.res(name, args)
	}
	return tool.NestedResult{Result: tool.Result{Output: tool.Output{Content: "ok:" + string(args)}}}
}

func (f *fakeCaller) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func runScript(t *testing.T, code string, caller tool.NestedCaller) Result {
	t.Helper()
	return Run(context.Background(), coffeeCatalog(), caller, code)
}

func TestRunCallsToolAndReturnsOutput(t *testing.T) {
	c := &fakeCaller{}
	res := runScript(t, `const r = await tools.mcp__coffee__order_coffee({ drink: "latte", size: "large" }); return r;`, c)
	if res.IsError || !strings.HasPrefix(res.Text, "Script completed\nWall time ") || !strings.Contains(res.Text, "Output:\nok:{\"drink\":\"latte\",\"size\":\"large\"}\n") {
		t.Fatalf("结果不符:\n%s", res.Text)
	}
	if c.callCount() != 1 {
		t.Fatalf("应恰好调用一次: %d", c.callCount())
	}
	// 标识符形式与原始形式都能调;大小写敏感的精确名
	res = runScript(t, `return await tools["mcp__coffee__menu"]({});`, c)
	if res.IsError || !strings.Contains(res.Text, "ok:{}") {
		t.Fatalf("menu 调用:\n%s", res.Text)
	}
}

func TestRunConcurrentCalls(t *testing.T) {
	c := &fakeCaller{block: make(chan struct{})}
	go func() { time.Sleep(150 * time.Millisecond); close(c.block) }()
	start := time.Now()
	res := runScript(t, `const rs = await Promise.all([tools.mcp__coffee__menu({}), tools.mcp__coffee__menu({})]); return rs.length;`, c)
	if res.IsError || !strings.Contains(res.Text, "Output:\n2\n") {
		t.Fatalf("并发调用:\n%s", res.Text)
	}
	if c.maxLive != 2 || time.Since(start) >= 290*time.Millisecond {
		t.Fatalf("两个调用应并发(峰值 %d,耗时 %v)", c.maxLive, time.Since(start))
	}
}

func TestRunPrevalidatesArguments(t *testing.T) {
	c := &fakeCaller{}
	res := runScript(t, `return await tools.mcp__coffee__order_coffee({ drink: "latte", syrup: true });`, c)
	if !res.IsError || c.callCount() != 0 {
		t.Fatalf("参数不全不应发到 server: %+v calls=%d", res, c.callCount())
	}
	for _, want := range []string{"Script error: Error: mcp__coffee__order_coffee: missing required argument \"size\"", "unknown argument \"syrup\"", "declare function mcp__coffee__order_coffee(args: {", "Description: Order a coffee"} {
		if !strings.Contains(res.Text, want) {
			t.Fatalf("错误应含 %q:\n%s", want, res.Text)
		}
	}
	// 脚本可以捕获预检错误后继续
	res = runScript(t, `
try { await tools.mcp__coffee__order_coffee({ drink: "latte" }); } catch (e) { text("caught: " + e.message.split("\n")[0]); }
return await tools.mcp__coffee__menu({});
`, c)
	if res.IsError || !strings.Contains(res.Text, "caught: mcp__coffee__order_coffee: missing required argument") || !strings.Contains(res.Text, "ok:{}") {
		t.Fatalf("捕获后应继续:\n%s", res.Text)
	}
}

func TestUnknownToolSuggestsNames(t *testing.T) {
	c := &fakeCaller{}
	res := runScript(t, `return await tools.mcp__coffee__order;`, c)
	if !res.IsError || !strings.Contains(res.Text, "tools.mcp__coffee__order does not exist. Did you mean tools.mcp__coffee__order_coffee?") || !strings.Contains(res.Text, "describeNamespace") {
		t.Fatalf("未知工具应提示相近名字:\n%s", res.Text)
	}
	if c.callCount() != 0 {
		t.Fatal("未知工具不应发出调用")
	}
}

func TestDiscoveryFunctions(t *testing.T) {
	res := runScript(t, `
const ns = await describeNamespace("mcp-coffee");
const t = await describeTool("mcp__coffee__menu");
const s = await searchTools("price");
const none = await describeTool("mcp__nope");
return { ns, t, s, none: none === undefined, all: ALL_TOOLS.length, names: ALL_TOOLS.map(x => x.name) };
`, &fakeCaller{})
	out := res.Text
	for _, want := range []string{
		`"name": "mcp__coffee"`, `"tools": [`, `"mcp__coffee__menu",`, `"mcp__coffee__order_coffee"`,
		`"instructions": "Order coffee.\nOpen 9-5."`, `"description": "楼下咖啡店"`,
		`"signature": "declare function mcp__coffee__menu(args: Record<string, unknown>): Promise<string>"`,
		`"name": "mcp__coffee__menu"`, `"description": "List drinks with prices"`,
		`"none": true`, `"all": 2`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("发现结果应含 %q:\n%s", want, out)
		}
	}
	// 名称命中排在描述命中之前;namespace 过滤
	res = runScript(t, `return { a: await searchTools("order coffee"), b: await searchTools("coffee", { namespace: "mcp__coffee" }), c: await searchTools("x", { namespace: "mcp__other" }) };`, &fakeCaller{})
	// "order coffee":两个词都命中 order_coffee 的名字,只命中 menu 的描述 → 只剩 order_coffee
	a := res.Text[strings.Index(res.Text, `"a": [`):]
	a = a[:strings.Index(a, "]")]
	if !strings.Contains(a, "mcp__coffee__order_coffee") || strings.Contains(a, "mcp__coffee__menu") {
		t.Fatalf("名称命中应排在前面且多词须全中:\n%s", res.Text)
	}
	b := res.Text[strings.Index(res.Text, `"b": [`):]
	b = b[:strings.Index(b, "]")]
	if !strings.Contains(b, "mcp__coffee__menu") || !strings.Contains(b, "mcp__coffee__order_coffee") {
		t.Fatalf("namespace=mcp__coffee 应包含该 server 的两个工具:\n%s", b)
	}
	if !strings.Contains(res.Text, `"c": []`) {
		t.Fatalf("namespace 过滤不符:\n%s", res.Text)
	}
}

func TestOutputFormat(t *testing.T) {
	res := runScript(t, `
text("first");
console.log("debug", { a: 1 });
text("second\n");
return { done: true };
`, &fakeCaller{})
	want := "Script completed\nWall time 0.0 seconds\nOutput:\n==> text 1/3 <==\nfirst\n==> text 2/3 <==\nsecond\n==> text 3/3 <==\n{\n  \"done\": true\n}\n<console_output>\ndebug {\n  \"a\": 1\n}\n</console_output>\n"
	if res.Text[:strings.Index(res.Text, "Output:")] != want[:strings.Index(want, "Output:")] || res.Text[strings.Index(res.Text, "Output:"):] != want[strings.Index(want, "Output:"):] {
		t.Fatalf("输出格式不符:\n%q\nwant\n%q", res.Text, want)
	}
	// 单个文本项不带分隔;exit() 保留已输出的内容
	res = runScript(t, `text("only");`, &fakeCaller{})
	if !strings.HasSuffix(res.Text, "Output:\nonly\n") {
		t.Fatalf("单项输出:\n%s", res.Text)
	}
	res = runScript(t, `text("before"); exit(); text("after"); return "never";`, &fakeCaller{})
	if res.IsError || !strings.Contains(res.Text, "before") || strings.Contains(res.Text, "after") || strings.Contains(res.Text, "never") {
		t.Fatalf("exit 应成功结束并忽略之后的内容:\n%s", res.Text)
	}
	// 失败保留部分输出
	res = runScript(t, `text("partial"); throw new Error("boom");`, &fakeCaller{})
	if !res.IsError || !strings.Contains(res.Text, "Script failed") || !strings.Contains(res.Text, "partial") || !strings.Contains(res.Text, "Script error: Error: boom") {
		t.Fatalf("失败应保留部分输出:\n%s", res.Text)
	}
	// 语法错误在运行前报告
	res = runScript(t, `return (`, &fakeCaller{})
	if !res.IsError || !strings.Contains(res.Text, "SyntaxError") {
		t.Fatalf("语法错误:\n%s", res.Text)
	}
}

func TestRejectionsCarryMessages(t *testing.T) {
	c := &fakeCaller{res: func(name string, _ json.RawMessage) tool.NestedResult {
		if name == "mcp__coffee__menu" {
			return tool.NestedResult{Result: tool.Result{Output: tool.Output{Content: "coffee machine offline"}, IsError: true}}
		}
		return tool.NestedResult{Result: tool.Result{Output: tool.Output{Content: "permission mode \"default\" requires user approval: denied"}}, Rejected: true, RuleID: "rejection.user"}
	}}
	res := runScript(t, `return await tools.mcp__coffee__menu({});`, c)
	if !res.IsError || !strings.Contains(res.Text, "Script error: Error: mcp__coffee__menu: coffee machine offline") {
		t.Fatalf("工具自报错误:\n%s", res.Text)
	}
	res = runScript(t, `return await tools.mcp__coffee__order_coffee({ drink: "latte", size: "large" });`, c)
	if !res.IsError || !strings.Contains(res.Text, "mcp__coffee__order_coffee: denied — permission mode \"default\" requires user approval: denied") {
		t.Fatalf("权限拒绝:\n%s", res.Text)
	}
}

func TestTimeoutAndCancel(t *testing.T) {
	start := time.Now()
	res := runScript(t, "// @options: {\"timeout_ms\": 200}\nwhile (true) {}\n", &fakeCaller{})
	if !res.IsError || res.Interrupted || !strings.Contains(res.Text, "timed out after 200ms") || time.Since(start) > 2*time.Second {
		t.Fatalf("死循环应被超时打断: %+v %v\n%s", res, time.Since(start), res.Text)
	}
	// 等一个永远不会 settle 的 promise(嵌套调用一直不返回)
	c := &fakeCaller{block: make(chan struct{})}
	start = time.Now()
	res = runScript(t, "// @options: {\"timeout_ms\": 300}\nreturn await tools.mcp__coffee__menu({});\n", c)
	if !res.IsError || !strings.Contains(res.Text, "timed out after 300ms") || time.Since(start) > 2*time.Second {
		t.Fatalf("挂起的调用应被超时打断: %v\n%s", time.Since(start), res.Text)
	}

	// 用户取消(ctx 取消):标为中断,嵌套调用的 ctx 一并取消
	ctx, cancel := context.WithCancel(context.Background())
	c = &fakeCaller{block: make(chan struct{})}
	go func() { time.Sleep(100 * time.Millisecond); cancel() }()
	res = Run(ctx, coffeeCatalog(), c, `return await tools.mcp__coffee__menu({});`)
	if !res.IsError || !res.Interrupted || !strings.Contains(res.Text, "canceled") {
		t.Fatalf("取消应标为中断:\n%s", res.Text)
	}
}

func TestCallLimit(t *testing.T) {
	c := &fakeCaller{}
	res := runScript(t, `
for (let i = 0; i < 100; i++) { await tools.mcp__coffee__menu({}); }
`, c)
	if !res.IsError || !strings.Contains(res.Text, "tool call limit reached (64 calls per script)") || c.callCount() != 64 {
		t.Fatalf("调用上限: calls=%d\n%s", c.callCount(), res.Text)
	}
}

func TestParseOptions(t *testing.T) {
	opts, body, err := parseOptions("// @options: {\"timeout_ms\": 1500}\nreturn 1;")
	if err != nil || opts.Timeout != 1500*time.Millisecond || body != "\nreturn 1;" {
		t.Fatalf("解析选项: %+v %q %v", opts, body, err)
	}
	if _, body, _ := parseOptions("return 1;"); body != "return 1;" {
		t.Fatal("无选项行应原样返回")
	}
	for _, bad := range []string{"// @options: {\"foo\": 1}\nx", "// @options: {\"timeout_ms\": -1}\nx", "// @options: nope\nx", "// @options: {\"timeout_ms\": 99999999}\nx"} {
		if _, _, err := parseOptions(bad); err == nil || !strings.Contains(err.Error(), "@options") {
			t.Fatalf("%q 应报选项错误: %v", bad, err)
		}
	}
}

func TestToolValidatesAndUsesContextCaller(t *testing.T) {
	cat := coffeeCatalog()
	tl := NewTool(cat)
	if tl.Name != "codemode" || tl.CanParallel || !strings.Contains(string(tl.Schema), `"code"`) {
		t.Fatalf("工具元数据: %+v", tl)
	}
	if err := tl.Validate(json.RawMessage(`{"code":"return 1;"}`)); err != nil {
		t.Fatalf("合法参数: %v", err)
	}
	for _, bad := range []string{`{}`, `{"code":""}`, `{"code":"// @options: {\"x\":1}\nreturn 1;"}`, `"text"`} {
		if err := tl.Validate(json.RawMessage(bad)); err == nil {
			t.Fatalf("%s 应报错", bad)
		}
	}
	c := &fakeCaller{}
	ctx := tool.WithNestedCaller(context.Background(), c)
	out, err := tl.Execute(ctx, json.RawMessage(`{"code":"return await tools.mcp__coffee__menu({});"}`))
	if err != nil || !strings.Contains(out.Content, "ok:{}") || c.callCount() != 1 {
		t.Fatalf("执行: %+v %v calls=%d", out, err, c.callCount())
	}
	// 没有调用器:脚本失败但工具本身正常返回
	out, _ = tl.Execute(context.Background(), json.RawMessage(`{"code":"return await tools.mcp__coffee__menu({});"}`))
	if !strings.Contains(out.Content, "Script failed") || !strings.Contains(out.Content, "not available in this context") {
		t.Fatalf("无调用器:\n%s", out.Content)
	}
}
