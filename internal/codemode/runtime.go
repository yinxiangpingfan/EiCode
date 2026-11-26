package codemode

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/eventloop"

	"eicode/internal/prompts"
	"eicode/internal/tool"
)

// run 一次脚本执行的状态:目录快照、输出、调用计数与终结标记。
type run struct {
	ctx      context.Context
	caller   tool.NestedCaller
	loop     *eventloop.EventLoop
	output   *outputCollector
	calls    int // 嵌套调用计数(只在事件循环线程读写)
	finished atomic.Bool
	servers  []Server
	byName   map[string]Tool
}

func newRun(ctx context.Context, cat Catalog, caller tool.NestedCaller, loop *eventloop.EventLoop) *run {
	r := &run{ctx: ctx, caller: caller, loop: loop, output: &outputCollector{}, byName: map[string]Tool{}}
	if cat != nil {
		r.servers = cat.Servers()
	}
	for _, s := range r.servers {
		for _, t := range s.Tools {
			r.byName[t.Name] = t
		}
	}
	return r
}

// prelude 在解释器里先于用户脚本执行:搭好 tools 代理、查找函数、输出函数和 console。
const prelude = `
const __fmt = (x) => typeof x === "string" ? x : x === undefined ? "undefined" : JSON.stringify(x, null, 2);
const __argsJSON = (name, args) => {
	if (args === undefined || args === null) return "{}";
	if (typeof args !== "object" || Array.isArray(args)) throw new TypeError(name + ": arguments must be a plain object");
	return JSON.stringify(args);
};
const __rawTools = {};
for (const n of __toolNames) {
	const fn = (args) => __call(n, __argsJSON(n, args));
	__rawTools[n] = fn;
	__rawTools[n.replace(/[^A-Za-z0-9_]/g, "_")] = fn;
}
globalThis.tools = new Proxy(__rawTools, {
	get(t, p, r) {
		if (typeof p === "string" && !(p in t) && !(p in Object.prototype) && p !== "then" && p !== "toJSON") {
			throw new TypeError(__unknownTool(p));
		}
		return Reflect.get(t, p, r);
	},
});
globalThis.ALL_TOOLS = Object.freeze(__allTools.map((t) => Object.freeze({ name: String(t.name), description: String(t.description) })));
globalThis.searchTools = async (query, opts) => __searchTools(String(query === undefined || query === null ? "" : query), opts ? opts.namespace : undefined, opts ? opts.limit : undefined);
globalThis.describeTool = async (name) => __describeTool(String(name));
globalThis.describeNamespace = async (name) => __describeNamespace(String(name));
globalThis.text = (v) => __text(__fmt(v));
globalThis.image = (v) => {
	if (!v || typeof v !== "object") throw new TypeError("image(): expected an image object { mimeType, data } (base64) or an MCP image block");
	const o = v.type === "image" ? { mimeType: v.mimeType, data: v.data, path: v.path } : v;
	return __image(String(o.mimeType || ""), String(o.data || ""), String(o.path || ""));
};
const __EXIT = new Error("exit");
globalThis.exit = () => { __exit(); throw __EXIT; };
const __log = (...a) => __console(a.map(__fmt).join(" "));
globalThis.console = { log: __log, info: __log, warn: __log, error: __log, debug: __log };
`

// wrapScript 把用户代码包成 async 函数体(首行与前缀同行,行号保持一致),并把结局交给 __done。
func wrapScript(body string) string {
	return "(async () => {" + body + "\n})().then(" +
		`v => __done(true, v === undefined ? "" : __fmt(v), v !== undefined), e => __done(false, "", false, e && e.stack ? String(e.stack) : String(e)))`
}

// setup 在事件循环线程上注入宿主函数并执行 prelude。
func (r *run) setup(vm *goja.Runtime, out chan<- outcome) {
	var names []string
	var all []map[string]string
	for _, s := range r.servers {
		for _, t := range s.Tools {
			names = append(names, t.Name)
			all = append(all, map[string]string{"name": t.Name, "description": t.Description})
		}
	}
	sort.Strings(names)
	_ = vm.Set("__toolNames", names)
	_ = vm.Set("__allTools", all)
	_ = vm.Set("__unknownTool", func(p string) string { return prompts.CodemodeUnknownTool(p, r.suggest(p)) })
	_ = vm.Set("__call", func(name, argsJSON string) *goja.Promise { return r.call(vm, name, argsJSON) })
	_ = vm.Set("__searchTools", r.searchTools)
	_ = vm.Set("__describeTool", func(name string) goja.Value { return nilOrValue(vm, r.describeTool(name)) })
	_ = vm.Set("__describeNamespace", func(name string) goja.Value { return nilOrValue(vm, r.describeNamespace(name)) })
	_ = vm.Set("__text", func(s string) {
		if !r.finished.Load() {
			r.output.add(s, false)
		}
	})
	_ = vm.Set("__console", func(s string) {
		if !r.finished.Load() {
			r.output.add(s, true)
		}
	})
	_ = vm.Set("__exit", func() { r.finish(out, outcome{ok: true}) })
	_ = vm.Set("__image", func(mimeType, data, path string) {
		if err := r.addImage(mimeType, data, path); err != nil {
			panic(newError(vm, err.Error()))
		}
	})
	_ = vm.Set("__done", func(ok bool, ret string, hasValue bool, errText string) {
		if !ok {
			r.finish(out, outcome{errText: strings.TrimSpace(errText)})
			return
		}
		o := outcome{ok: true}
		if hasValue {
			o.retText = ret
		}
		r.finish(out, o)
	})
	if _, err := vm.RunString(prelude); err != nil {
		out <- outcome{errText: "codemode prelude: " + err.Error()}
	}
}

// finish 第一个终结事件胜出:记录输出并把结局交还给等待的调用方。
func (r *run) finish(out chan<- outcome, o outcome) {
	if r.finished.CompareAndSwap(false, true) {
		out <- o
	}
}

// call 一次嵌套工具调用:预检 → 计数 → 在别的 goroutine 调用嵌套调用器 → 结果回到事件循环 resolve/reject。
func (r *run) call(vm *goja.Runtime, name, argsJSON string) *goja.Promise {
	p, resolve, reject := vm.NewPromise()
	fail := func(msg string) *goja.Promise {
		_ = reject(newError(vm, msg))
		return p
	}
	if r.finished.Load() {
		return fail("the script has already finished")
	}
	t, ok := r.byName[name]
	if !ok {
		return fail(prompts.CodemodeUnknownTool(name, r.suggest(name)))
	}
	args := json.RawMessage(argsJSON)
	if err := tool.CheckArgs(name, t.Description, t.InputSchema, args); err != nil {
		return fail(err.Error())
	}
	if r.calls >= MaxCalls {
		return fail(prompts.CodemodeCallLimit(MaxCalls))
	}
	r.calls++
	if r.caller == nil {
		return fail(prompts.CodemodeNoCallerT)
	}
	go func() {
		res := r.caller.CallNested(r.ctx, name, args)
		r.loop.RunOnLoop(func(vm *goja.Runtime) {
			switch {
			case res.Rejected:
				why := res.Content
				if why == "" {
					why = res.Reason
				}
				_ = reject(newError(vm, prompts.CodemodeDenied(name, why)))
			case res.IsError:
				_ = reject(newError(vm, name+": "+res.Content))
			default:
				_ = resolve(vm.ToValue(callValue(res)))
			}
		})
	}()
	return p
}

// callValue 嵌套调用交给脚本的对象:{ text, images: [{ mimeType, data(base64), path }] }。
// 类型恒定,脚本不会因为偶尔出现图片而出错。
func callValue(res tool.NestedResult) map[string]any {
	images := make([]any, 0, len(res.Images))
	for _, img := range res.Images {
		images = append(images, map[string]any{"mimeType": img.MIMEType, "data": base64.StdEncoding.EncodeToString(img.Data), "path": img.Path})
	}
	return map[string]any{"text": res.Content, "images": images}
}

// imageDir 图片临时副本目录(测试可改)。
var imageDir = filepath.Join(os.TempDir(), "eicode", "images")

// addImage 脚本用 image() 交给模型的一张图片:校验、执行上限、没有临时副本就写一份。
func (r *run) addImage(mimeType, dataB64, path string) error {
	if !strings.HasPrefix(mimeType, "image/") {
		return fmt.Errorf("image(): mimeType must be an image type, got %q", mimeType)
	}
	data, err := base64.StdEncoding.DecodeString(dataB64)
	if err != nil {
		return errors.New("image(): data must be base64")
	}
	have := r.output.imageList()
	if len(have) >= MaxImages {
		return fmt.Errorf("image(): at most %d images per script", MaxImages)
	}
	total := 0
	for _, img := range have {
		total += len(img.Data)
	}
	if total+len(data) > MaxImageBytes {
		return fmt.Errorf("image(): images exceed the %s total limit per script", humanSize(MaxImageBytes))
	}
	img := tool.Image{MIMEType: mimeType, Data: data, Path: path}
	if img.Path == "" {
		if p, err := writeImage(img.MIMEType, data); err == nil {
			img.Path = p
		}
	}
	r.output.addImage(img)
	return nil
}

// writeImage 把图片写到临时副本目录(<纳秒时间戳>.<ext>,0600)。
func writeImage(mime string, data []byte) (string, error) {
	if err := os.MkdirAll(imageDir, 0o700); err != nil {
		return "", err
	}
	ext := map[string]string{"image/png": "png", "image/jpeg": "jpg", "image/gif": "gif", "image/webp": "webp"}[mime]
	if ext == "" {
		ext = "img"
	}
	path := filepath.Join(imageDir, fmt.Sprintf("%d.%s", time.Now().UnixNano(), ext))
	return path, os.WriteFile(path, data, 0o600)
}

func humanSize(n int) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// suggest 给写错的工具名找相近名字(最多 5 个,包含匹配,大小写不敏感)。
func (r *run) suggest(name string) string {
	lower := strings.ToLower(name)
	var hits []string
	for n := range r.byName {
		if lower != "" && strings.Contains(strings.ToLower(n), lower) {
			hits = append(hits, "tools."+n)
		}
	}
	sort.Strings(hits)
	if len(hits) > 5 {
		hits = hits[:5]
	}
	return strings.Join(hits, ", ")
}

// newError 造一个普通的 JS Error(名字是 Error 而不是 GoError,堆栈首行即消息)。
func newError(vm *goja.Runtime, msg string) goja.Value {
	if v, err := vm.New(vm.Get("Error"), vm.ToValue(msg)); err == nil {
		return v
	}
	return vm.NewGoError(errors.New(msg))
}

// nilOrValue 没查到时返回 undefined(而不是 null):map 的 nil 是类型化 nil,不能放进 any 再判空。
func nilOrValue(vm *goja.Runtime, m map[string]any) goja.Value {
	if m == nil {
		return goja.Undefined()
	}
	return vm.ToValue(m)
}

// searchTools 按关键词排序:名称命中优先于描述命中,多词全中优先;namespace 限定某个 server。
func (r *run) searchTools(query, namespace string, limit int) []map[string]any {
	if limit <= 0 {
		limit = 8
	}
	if limit > 50 {
		limit = 50
	}
	terms := strings.Fields(strings.ToLower(query))
	ns := normalizeNamespace(namespace)
	type hit struct {
		name  string
		score int
	}
	var hits []hit
	for _, s := range r.servers {
		if ns != "" && normalizeNamespace(s.Name) != ns {
			continue
		}
		for _, t := range s.Tools {
			score := 0
			lname, ldesc := strings.ToLower(t.Name), strings.ToLower(t.Description)
			for _, term := range terms {
				switch {
				case strings.Contains(lname, term):
					score += 3
				case strings.Contains(ldesc, term):
					score++
				default:
					score = -1 << 30 // 多词须全中
				}
			}
			if score < 0 || (len(terms) > 0 && score == 0) {
				continue
			}
			hits = append(hits, hit{t.Name, score})
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].name < hits[j].name
	})
	out := make([]map[string]any, 0, min(len(hits), limit))
	for _, h := range hits {
		if len(out) == limit {
			break
		}
		out = append(out, map[string]any{"name": h.name, "description": r.byName[h.name].Description})
	}
	return out
}

// describeTool 工具的描述与签名(按完整名或标识符形式查找)。
func (r *run) describeTool(name string) map[string]any {
	t, ok := r.lookup(name)
	if !ok {
		return nil
	}
	return map[string]any{
		"name": t.Name, "description": t.Description,
		"signature": tool.RenderSignature(t.Name, t.InputSchema),
	}
}

// describeNamespace 一个 server 的说明与工具名;接受 coffee、mcp__coffee、mcp-coffee。
func (r *run) describeNamespace(name string) map[string]any {
	ns := normalizeNamespace(name)
	for _, s := range r.servers {
		if normalizeNamespace(s.Name) != ns {
			continue
		}
		names := make([]string, 0, len(s.Tools))
		for _, t := range s.Tools {
			names = append(names, t.Name)
		}
		res := map[string]any{"name": "mcp__" + normalizeNamespace(s.Name), "tools": names}
		if s.Description != "" {
			res["description"] = s.Description
		}
		if s.Instructions != "" {
			res["instructions"] = s.Instructions
		}
		return res
	}
	return nil
}

func (r *run) lookup(name string) (Tool, bool) {
	if t, ok := r.byName[name]; ok {
		return t, true
	}
	for n, t := range r.byName {
		if identifier(n) == name {
			return t, true
		}
	}
	return Tool{}, false
}

// normalizeNamespace 小写、- 换 _、去掉 mcp_ 前缀:mcp-coffee、mcp__coffee、Coffee 都归一为 coffee。
func normalizeNamespace(s string) string {
	s = strings.ReplaceAll(strings.ToLower(strings.TrimSpace(s)), "-", "_")
	return strings.TrimLeft(strings.TrimPrefix(s, "mcp"), "_")
}

func identifier(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			return r
		}
		return '_'
	}, s)
}

// ---- 输出收集与渲染 ----

type outputItem struct {
	text    string
	console bool
}

// outputCollector 收集 text()/return、console 输出与 image() 图片;事件循环线程写,调用方读,需加锁。
type outputCollector struct {
	mu     sync.Mutex
	items  []outputItem
	images []tool.Image
}

func (c *outputCollector) add(text string, console bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items = append(c.items, outputItem{text: text, console: console})
}

func (c *outputCollector) addImage(img tool.Image) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.images = append(c.images, img)
}

func (c *outputCollector) imageList() []tool.Image {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]tool.Image(nil), c.images...)
}

// render 按固定格式拼出回灌文本:多个文本项各带 ==> text N/M <== 分隔,图片各一行占位
// (类型、大小、临时副本路径),console 输出集中在 <console_output> 块;没有输出返回空串。
func (c *outputCollector) render(ret string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var texts, console []string
	for _, it := range c.items {
		if it.console {
			console = append(console, it.text)
		} else {
			texts = append(texts, it.text)
		}
	}
	if ret != "" {
		texts = append(texts, ret)
	}
	var b strings.Builder
	for i, t := range texts {
		if len(texts) > 1 {
			fmt.Fprintf(&b, "%s\n", fmt.Sprintf(prompts.CodemodeTextDivider, i+1, len(texts)))
		}
		b.WriteString(t)
		if !strings.HasSuffix(t, "\n") {
			b.WriteString("\n")
		}
	}
	for i, img := range c.images {
		b.WriteString(fmt.Sprintf(prompts.CodemodeImageLine, i+1, img.MIMEType, humanSize(len(img.Data)), img.Path) + "\n")
	}
	if len(console) > 0 {
		fmt.Fprintf(&b, "%s\n%s\n%s\n", prompts.CodemodeConsoleOpen, strings.Join(console, "\n"), prompts.CodemodeConsoleClose)
	}
	return b.String()
}
