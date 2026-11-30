package command

import (
	"errors"
	"strings"
	"testing"
)

// fakeEnv 记录命令对控制接口的调用。
type fakeEnv struct {
	notices, statuses, submitted []string
	reg                          *Registry
}

func (f *fakeEnv) Notice(s string)     { f.notices = append(f.notices, s) }
func (f *fakeEnv) Status(s string)     { f.statuses = append(f.statuses, s) }
func (f *fakeEnv) Submit(s string)     { f.submitted = append(f.submitted, s) }
func (f *fakeEnv) Commands() *Registry { return f.reg }

func newEnv(r *Registry) *fakeEnv { return &fakeEnv{reg: r} }

func noop(Env, any) {}

func TestRegistryLookupFoldsCaseAndAliases(t *testing.T) {
	r := NewRegistry()
	called := ""
	r.MustRegister(Spec{Name: "New", Aliases: []string{"Clear", "start"}, Desc: "d", Mode: UI,
		Run: func(Env, any) { called = "new" }})
	r.MustRegister(Spec{Name: "skip", Desc: "d", Hidden: true, Run: func(Env, any) { called = "skip" }})
	for _, key := range []string{"new", "NEW", "clear", "Clear", "start"} {
		e, ok := r.Lookup(key)
		if !ok || e.Name != "New" {
			t.Fatalf("Lookup(%q) = %v, %v", key, e, ok)
		}
	}
	if e, ok := r.Lookup("START "); !ok || e.keys[0] != "new" {
		t.Fatalf("别名应大小写折叠并忽略两端空白: %v %v", e, ok)
	}
	if _, ok := r.Lookup("nope"); ok {
		t.Fatal("不存在的命令不应命中")
	}
	env := newEnv(r)
	Dispatch(r, env, "/CLEAR")
	if called != "new" {
		t.Fatalf("/CLEAR 应分发到 new: %q", called)
	}
}

func TestRegisterConflictIsAtomic(t *testing.T) {
	r := NewRegistry()
	r.MustRegister(Spec{Name: "mode", Aliases: []string{"perm"}, Desc: "d", Run: noop})
	r.MustRegister(Spec{Name: "permissions", Desc: "d", Run: noop})
	var err *ConflictError
	// 别名撞已有规范名。
	e := r.Register(Spec{Name: "m", Aliases: []string{"mode"}, Run: noop})
	if !errors.As(e, &err) || err.Key != "mode" || strings.Join(err.Owners, ",") != "mode,m" {
		t.Fatalf("应报告 mode 与 m 冲突: %v", e)
	}
	// 规范名撞已有别名。
	e = r.Register(Spec{Name: "perm", Run: noop})
	if !errors.As(e, &err) || err.Key != "perm" {
		t.Fatalf("应报告 perm 冲突: %v", e)
	}
	// 同一项自身重复。
	e = r.Register(Spec{Name: "dup", Aliases: []string{"dup"}, Run: noop})
	if !errors.As(e, &err) || len(err.Owners) != 1 {
		t.Fatalf("自身重复也应冲突: %v", e)
	}
	// 失败的注册不更新索引。
	for _, k := range []string{"m", "dup"} {
		if _, ok := r.Lookup(k); ok {
			t.Fatalf("%q 不应被登记", k)
		}
	}
	if len(r.All()) != 2 {
		t.Fatalf("注册表应只有 2 条, got %d", len(r.All()))
	}
	// 非法标识与缺处理函数。
	if r.Register(Spec{Name: "a b", Run: noop}) == nil {
		t.Fatal("含空白的名字应被拒绝")
	}
	if r.Register(Spec{Name: "/x", Run: noop}) == nil {
		t.Fatal("带前缀的名字应被拒绝")
	}
	if r.Register(Spec{Name: "x"}) == nil {
		t.Fatal("缺处理函数应被拒绝")
	}
}

func TestParse(t *testing.T) {
	r := NewRegistry()
	r.MustRegister(Spec{Name: "rename", Desc: "d", Run: noop})
	r.MustRegister(Spec{Name: "memory", Aliases: []string{"mem"}, Desc: "d", Run: noop})
	cases := []struct {
		draft string
		kind  DraftKind
		text  string
		key   string
		args  string
	}{
		{"", DraftEmpty, "", "", ""},
		{"  \n", DraftEmpty, "  \n", "", ""},
		{"hello", DraftChat, "hello", "", ""},
		{"  /Users/me/main.go", DraftUnknown, "  /Users/me/main.go", "users/me/main.go", ""},
		{"//plan", DraftChat, "/plan", "", ""},
		{" //plan", DraftChat, " /plan", "", ""},
		{"///x", DraftChat, "//x", "", ""},
		{"/", DraftBareSlash, "/", "", ""},
		{"   / ", DraftBareSlash, "   / ", "", ""},
		{"/RenAme  新 标题\n第二行 ", DraftCommand, "/RenAme  新 标题\n第二行 ", "rename", "新 标题\n第二行"},
		{"/mem\tfoo", DraftCommand, "/mem\tfoo", "memory", "foo"},
		{"/memory", DraftCommand, "/memory", "memory", ""},
	}
	for _, c := range cases {
		p := Parse(r, c.draft)
		if p.Kind != c.kind || p.Text != c.text || p.CmdKey != c.key || p.Args != c.args {
			t.Errorf("Parse(%q) = {%v %q %q %q}, want {%v %q %q %q}", c.draft, p.Kind, p.Text, p.CmdKey, p.Args, c.kind, c.text, c.key, c.args)
		}
	}
}

func TestDispatchRouting(t *testing.T) {
	r := NewRegistry()
	var got any
	r.MustRegister(Spec{Name: "mode", Desc: "d", Usage: "/mode <plan|default>",
		Validate: func(args string) (any, error) {
			if args != "plan" && args != "default" {
				return nil, ErrInvalidArgs
			}
			return "M:" + args, nil
		},
		Run: func(_ Env, v any) { got = v }})
	r.MustRegister(Spec{Name: "review", Desc: "d",
		Prompt: func(args string) string { return "请审查:" + args }})

	env := newEnv(r)
	// 普通对话原样发送。
	if o := Dispatch(r, env, " 多行\n文本 "); !o.Sent || o.Action || env.submitted[0] != " 多行\n文本 " {
		t.Fatalf("普通对话: %+v %q", o, env.submitted)
	}
	// 转义后发送去掉一个 / 的正文。
	Dispatch(r, env, "//mode plan")
	if env.submitted[1] != "/mode plan" {
		t.Fatalf("转义: %q", env.submitted[1])
	}
	// 单独 /。
	env2 := newEnv(r)
	if o := Dispatch(r, env2, "/"); o.Sent || o.Action || len(env2.submitted) != 0 || !strings.Contains(env2.notices[0], "/help") {
		t.Fatalf("单独 /: %+v %v %v", o, env2.notices, env2.submitted)
	}
	// 未知命令:提示 + 原样发送。
	env3 := newEnv(r)
	o := Dispatch(r, env3, "/memroy")
	if !o.Sent || len(env3.submitted) != 1 || env3.submitted[0] != "/memroy" || !strings.Contains(env3.notices[0], "未知命令") || !strings.Contains(env3.notices[0], "/help") {
		t.Fatalf("未知命令: %+v %v %v", o, env3.notices, env3.submitted)
	}
	// 参数错误:用法提示 + 原样发送,不执行。
	env4 := newEnv(r)
	got = nil
	o = Dispatch(r, env4, "/mode typo")
	if !o.Sent || got != nil || !strings.Contains(env4.notices[0], "用法: /mode <plan|default>") || env4.submitted[0] != "/mode typo" {
		t.Fatalf("参数错误: %+v %v %v %v", o, env4.notices, env4.submitted, got)
	}
	// 合法命令:执行,不发送。
	env5 := newEnv(r)
	o = Dispatch(r, env5, "/MODE default")
	if o.Sent || !o.Action || got != "M:default" || len(env5.submitted) != 0 {
		t.Fatalf("合法命令: %+v %v %v", o, got, env5.submitted)
	}
	// 提示词命令:按定义展开后发送。
	env6 := newEnv(r)
	o = Dispatch(r, env6, "/review src/")
	if !o.Sent || o.Action || len(env6.submitted) != 1 || env6.submitted[0] != "请审查:src/" {
		t.Fatalf("提示词命令: %+v %v", o, env6.submitted)
	}
}

func TestDiscoverHelpCompleteHints(t *testing.T) {
	r := NewRegistry()
	r.MustRegister(HelpCommand())
	r.MustRegister(Spec{Name: "new", Aliases: []string{"clear"}, Desc: "新会话", Usage: "/new", Mode: UI, Status: "/new 新会话", Run: noop})
	r.MustRegister(Spec{Name: "memory", Desc: "记忆", Args: "o/f/c/u/a", Run: noop})
	r.MustRegister(Spec{Name: "skip", Desc: "跳过信任", Hidden: true, Run: noop})

	help := HelpText(r)
	for _, want := range []string{"/help [命令]", "(别名 /clear)", "/new", "/memory"} {
		if !strings.Contains(help, want) {
			t.Errorf("帮助缺少 %q:\n%s", want, help)
		}
	}
	if strings.Contains(help, "/skip") {
		t.Error("隐藏命令不应出现在通用帮助")
	}
	if text, ok := HelpFor(r, "clear"); !ok || !strings.Contains(text, "别名: /clear") || !strings.Contains(text, "用法: /new") {
		t.Fatalf("HelpFor(clear) = %q %v", text, ok)
	}
	if text, ok := HelpFor(r, "/skip"); !ok || !strings.Contains(text, "不列入通用帮助") {
		t.Fatalf("HelpFor(/skip) = %q %v", text, ok)
	}
	if _, ok := HelpFor(r, "zzz"); ok {
		t.Error("不存在的命令不应有单项帮助")
	}

	// 补全:/m 命中 memory 与 help 的别名?不,h 没有匹配;/c 命中 new 的别名 clear。
	cs, ok := Complete(r, "/m")
	if !ok || len(cs) != 1 || cs[0].Insert != "/memory" || cs[0].Canonic != "memory" {
		t.Fatalf("Complete(/m) = %+v %v", cs, ok)
	}
	cs, ok = Complete(r, "/c")
	if !ok || len(cs) != 1 || cs[0].Insert != "/clear" || cs[0].Canonic != "new" {
		t.Fatalf("Complete(/c) = %+v %v", cs, ok)
	}
	// / 列出全部可见命令,且隐藏项不参与;排序稳定。
	cs, _ = Complete(r, "/")
	var inserts []string
	for _, c := range cs {
		inserts = append(inserts, c.Insert)
	}
	if strings.Join(inserts, " ") != "/help /memory /new" {
		t.Fatalf("Complete(/) = %v", inserts)
	}
	// 完全匹配优先选名称而非别名:/new → /new。
	cs, _ = Complete(r, "/ne")
	if cs[0].Insert != "/new" {
		t.Fatalf("Complete(/ne) = %v", cs)
	}
	// 非补全位置。
	for _, d := range []string{"", "abc", "//x", "/mem x", "/new ", "/"} {
		if _, ok := Complete(r, d); d != "/" && ok {
			t.Errorf("Complete(%q) 不应可补全", d)
		}
	}
	if cs, ok := Complete(r, "/zz"); !ok || len(cs) != 0 {
		t.Fatalf("无匹配应返回空且可补全: %v %v", cs, ok)
	}
	// 同一个 /clear 注册映射贯通帮助、Tab 与分发。
	if o := Dispatch(r, newEnv(r), "/CLEAR"); !o.Action || o.Sent {
		t.Fatalf("/clear 应作为 new 的别名分发: %+v", o)
	}
	if hints := StatusHints(r); strings.Join(hints, "|") != "/help 帮助|/new 新会话" {
		t.Fatalf("StatusHints = %v", hints)
	}
}
