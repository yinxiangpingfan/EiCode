package codemode

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"slices"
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
	if res.IsError || !strings.HasPrefix(res.Text, "Script completed\nWall time ") ||
		!strings.Contains(res.Text, `"text": "ok:{\"drink\":\"latte\",\"size\":\"large\"}"`) || !strings.Contains(res.Text, `"images": []`) {
		t.Fatalf("结果不符(调用应恒返回 {text, images}):\n%s", res.Text)
	}
	if c.callCount() != 1 {
		t.Fatalf("应恰好调用一次: %d", c.callCount())
	}
	// 标识符形式与原始形式都能调;大小写敏感的精确名
	res = runScript(t, `const r = await tools["mcp__coffee__menu"]({}); return [r.text, r.images.length];`, c)
	if res.IsError || !strings.Contains(res.Text, "Output:\n[\n  \"ok:{}\",\n  0\n]\n") {
		t.Fatalf("menu 调用:\n%s", res.Text)
	}
}

func TestRunConcurrentCalls(t *testing.T) {
	c := &fakeCaller{block: make(chan struct{})}
	go func() { time.Sleep(150 * time.Millisecond); close(c.block) }()
	res := runScript(t, `const rs = await Promise.all([tools.mcp__coffee__menu({}), tools.mcp__coffee__menu({})]); return rs.length;`, c)
	if res.IsError || !strings.Contains(res.Text, "Output:\n2\n") {
		t.Fatalf("并发调用:\n%s", res.Text)
	}
	if c.maxLive != 2 {
		t.Fatalf("两个调用应并发(同时进行峰值 %d)", c.maxLive)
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
	_, result, ok := strings.Cut(out, "\nOutput:\n")
	if res.IsError || !ok {
		t.Fatalf("发现脚本应返回结果:\n%s", out)
	}
	var discovery struct {
		Namespace struct{ Tools []string } `json:"ns"`
		Names     []string                 `json:"names"`
	}
	if err := json.Unmarshal([]byte(result), &discovery); err != nil {
		t.Fatalf("发现结果不可解析: %v\n%s", err, out)
	}
	wantNames := []string{"mcp__coffee__menu", "mcp__coffee__order_coffee"}
	for _, names := range [][]string{discovery.Namespace.Tools, discovery.Names} {
		slices.Sort(names)
		if !slices.Equal(names, wantNames) {
			t.Fatalf("工具列表 %v，期望 %v", names, wantNames)
		}
	}
	for _, want := range []string{
		`"name": "mcp__coffee"`,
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
	res := runScript(t, "// @options: {\"timeout_ms\": 200}\nwhile (true) {}\n", &fakeCaller{})
	if !res.IsError || res.Interrupted || !strings.Contains(res.Text, "timed out after 200ms") {
		t.Fatalf("死循环应被超时打断: %+v\n%s", res, res.Text)
	}
	// 等一个永远不会 settle 的 promise(嵌套调用一直不返回)
	c := &fakeCaller{block: make(chan struct{})}
	res = runScript(t, "// @options: {\"timeout_ms\": 300}\nreturn await tools.mcp__coffee__menu({});\n", c)
	if !res.IsError || !strings.Contains(res.Text, "timed out after 300ms") {
		t.Fatalf("挂起的调用应被超时打断:\n%s", res.Text)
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

// imageCaller 返回文本加一张 1x1 PNG 的嵌套调用器。
var testPNG = []byte{
	0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 0x0d, 'I', 'H', 'D', 'R',
	0, 0, 0, 1, 0, 0, 0, 1, 8, 6, 0, 0, 0, 0x1f, 0x15, 0xc4, 0x89,
	0, 0, 0, 0x0d, 'I', 'D', 'A', 'T', 0x78, 0x9c, 0x63, 0, 1, 0, 0, 5, 1, 1, 0x0d, 0x0a, 0x2d, 0xb4,
	0, 0, 0, 0, 'I', 'E', 'N', 'D', 0xae, 0x42, 0x60, 0x82,
}

func TestImagesFromToolCalls(t *testing.T) {
	oldDir := imageDir
	imageDir = t.TempDir()
	defer func() { imageDir = oldDir }()
	c := &fakeCaller{res: func(name string, _ json.RawMessage) tool.NestedResult {
		if name == "mcp__coffee__menu" {
			return tool.NestedResult{Result: tool.Result{Output: tool.Output{Content: "shot", Images: []tool.Image{{MIMEType: "image/png", Data: testPNG}}}}}
		}
		return tool.NestedResult{Result: tool.Result{Output: tool.Output{Content: "none"}}}
	}}
	// 没调 image():图片不进结果,只返回对象
	res := runScript(t, `const r = await tools.mcp__coffee__menu({}); return r.images.length;`, c)
	if res.IsError || len(res.Images) != 0 || !strings.Contains(res.Text, "Output:\n1\n") {
		t.Fatalf("未调用 image() 不应带回图片: %+v\n%s", res.Images, res.Text)
	}
	// 调 image():图片进结果,文本里有占位行,临时副本已写(mcp 没给路径时由 codemode 写)
	res = runScript(t, `
const r = await tools.mcp__coffee__menu({});
text("took " + r.images.length);
image(r.images[0]);
image({ type: "image", mimeType: "image/png", data: r.images[0].data, path: r.images[0].path });
return r.text;
`, c)
	if res.IsError || len(res.Images) != 2 || res.Images[0].MIMEType != "image/png" || len(res.Images[0].Data) != len(testPNG) {
		t.Fatalf("image() 应带回图片: %+v err=%s", res.Images, res.Text)
	}
	if res.Images[0].Path == "" || !strings.HasPrefix(res.Images[0].Path, imageDir) {
		t.Fatalf("应写临时副本: %q", res.Images[0].Path)
	}
	if saved, err := os.ReadFile(res.Images[0].Path); err != nil || !bytes.Equal(saved, testPNG) {
		t.Fatalf("临时副本内容不符: %v", err)
	}
	want := "==> text 1/2 <==\ntook 1\n==> text 2/2 <==\nshot\n[image 1: image/png, 67 B, saved to " + res.Images[0].Path + "]\n[image 2: image/png, 67 B, saved to "
	if !strings.Contains(res.Text, want) {
		t.Fatalf("输出格式不符:\n%s", res.Text)
	}
	// 原始 MCP 图片块也可直接传给 image()
	res = runScript(t, `image({ type: "image", mimeType: "image/png", data: "`+base64.StdEncoding.EncodeToString(testPNG)+`" }); return "ok";`, c)
	if res.IsError || len(res.Images) != 1 {
		t.Fatalf("MCP 图片块:\n%s", res.Text)
	}

	// 非法输入与上限
	for _, code := range []string{
		`image("x")`,
		`image({ mimeType: "text/plain", data: "AAAA" })`,
		`image({ mimeType: "image/png", data: "not base64!" })`,
	} {
		if res := runScript(t, code, c); !res.IsError || !strings.Contains(res.Text, "image():") {
			t.Fatalf("%s 应报错:\n%s", code, res.Text)
		}
	}
	res = runScript(t, `const r = await tools.mcp__coffee__menu({}); for (let i = 0; i < 30; i++) image(r.images[0]); return "ok";`, c)
	if !res.IsError || !strings.Contains(res.Text, "at most 20 images") || len(res.Images) != 20 {
		t.Fatalf("图片数上限: %d\n%s", len(res.Images), res.Text)
	}
	res = runScript(t, `image({ mimeType: "image/png", data: "`+base64.StdEncoding.EncodeToString(make([]byte, MaxImageBytes+1))+`" });`, c)
	if !res.IsError || !strings.Contains(res.Text, "total limit") {
		t.Fatalf("图片总量上限:\n%s", res.Text)
	}
	// 工具层:Images 随 Output 交给 Registry
	tl := NewTool(coffeeCatalog())
	out, err := tl.Execute(tool.WithNestedCaller(context.Background(), c), json.RawMessage(`{"code":"const r = await tools.mcp__coffee__menu({}); image(r.images[0]); return r.text;"}`))
	if err != nil || len(out.Images) != 1 || !strings.Contains(out.Content, "[image 1:") {
		t.Fatalf("工具输出: %+v %v", out, err)
	}
}
