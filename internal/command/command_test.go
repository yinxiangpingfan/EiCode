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
	r.MustRegister(Spec{Name: "skip", Desc: "d", Mode: UI, Hidden: true, Run: func(Env, any) { called = "skip" }})
	for _, key := range []string{"new", "NEW", "clear", "Clear", "start"} {
		e, ok := r.Lookup(key)
		if !ok || e.Name != "New" {
			t.Fatalf("Lookup(%q) = %v, %v", key, e, ok)
		}
	}
	if e, ok := r.Lookup("START "); !ok || e.Keys()[0] != "new" {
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

func TestRegistryMetadataIsIsolated(t *testing.T) {
	r := NewRegistry()
	aliases := []string{"Clear"}
	r.MustRegister(Spec{Name: "New", Aliases: aliases, Desc: "新会话", Mode: UI, Run: noop})
	aliases[0] = "changed"

	found, ok := r.Lookup("clear")
	if !ok || len(found.Aliases) != 1 || found.Aliases[0] != "Clear" {
		t.Fatalf("注册表未保留声明的别名: %+v", found)
	}
	for _, entry := range []*Entry{found, r.All()[0], r.Visible()[0]} {
		entry.Aliases[0] = "changed"
		entry.Name, entry.Desc, entry.Hidden = "changed", "changed", true
	}
	if help := HelpText(r); !strings.Contains(help, "/New  (别名 /Clear)") || !strings.Contains(help, "新会话") {
		t.Fatalf("HelpText 在修改命令副本后改变: %q", help)
	}
	if cs, ok := Complete(r, "/CL"); !ok || len(cs) != 1 || cs[0].Insert != "/clear" || cs[0].Canonic != "new" {
		t.Fatalf("Complete 在修改命令副本后改变: %v %v", cs, ok)
	}
}

func TestRegisterConflictIsAtomic(t *testing.T) {
	r := NewRegistry()
	r.MustRegister(Spec{Name: "mode", Aliases: []string{"perm"}, Desc: "d", Mode: UI, Run: noop})
	r.MustRegister(Spec{Name: "permissions", Desc: "d", Mode: Local, Run: noop})
	var err *ConflictError
	// 别名撞已有规范名。
	e := r.Register(Spec{Name: "m", Aliases: []string{"MODE"}, Mode: UI, Run: noop})
	if !errors.As(e, &err) || err.Key != "mode" || strings.Join(err.Owners, ",") != "mode,m" {
		t.Fatalf("应报告 mode 与 m 冲突: %v", e)
	}
	// 规范名撞已有别名。
	e = r.Register(Spec{Name: "perm", Mode: Local, Run: noop})
	if !errors.As(e, &err) || err.Key != "perm" {
		t.Fatalf("应报告 perm 冲突: %v", e)
	}
	// 同一项自身重复。
	e = r.Register(Spec{Name: "dup", Aliases: []string{"dup"}, Mode: Local, Run: noop})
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
}

func TestRegisterRejectsInvalidKeys(t *testing.T) {
	r := NewRegistry()
	for _, key := range []string{"", "a b", " a", "a\u00a0", "a\vb", "a\u2003b", "/x"} {
		for _, spec := range []Spec{
			{Name: key, Mode: Local, Run: noop},
			{Name: "valid", Aliases: []string{"valid-alias", key}, Mode: Local, Run: noop},
		} {
			if err := r.Register(spec); err == nil {
				t.Fatalf("应拒绝含非法标识 %q 的注册: name=%q aliases=%q", key, spec.Name, spec.Aliases)
			}
		}
	}
	if len(r.All()) != 0 {
		t.Fatal("非法注册不应更新注册表")
	}
	for _, key := range []string{"valid", "valid-alias"} {
		if _, ok := r.Lookup(key); ok {
			t.Fatalf("非法注册的标识 %q 不应被索引", key)
		}
	}
}

func TestRegisterRejectsInconsistentHandlers(t *testing.T) {
	r := NewRegistry()
	prompt := func(any) (string, error) { return "prompt", nil }
	for _, spec := range []Spec{
		{Name: "local-missing-run", Mode: Local},
		{Name: "local-with-prompt", Mode: Local, Run: noop, Prompt: prompt},
		{Name: "ui-with-prompt", Mode: UI, Prompt: prompt},
		{Name: "prompt-missing-handler", Mode: Prompt},
		{Name: "prompt-with-run-only", Mode: Prompt, Run: noop},
		{Name: "prompt-with-both", Mode: Prompt, Run: noop, Prompt: prompt},
		{Name: "unknown-mode", Mode: Mode(99), Run: noop},
	} {
		if err := r.Register(spec); err == nil {
			t.Errorf("应拒绝注册 %q", spec.Name)
		}
		if _, ok := r.Lookup(spec.Name); ok {
			t.Errorf("非法注册 %q 不应被索引", spec.Name)
		}
	}
	if len(r.All()) != 0 {
		t.Fatal("非法注册不应更新注册表")
	}
}

func TestParse(t *testing.T) {
	r := NewRegistry()
	r.MustRegister(Spec{Name: "rename", Desc: "d", Mode: UI, Run: noop})
	r.MustRegister(Spec{Name: "memory", Aliases: []string{"mem"}, Desc: "d", Mode: UI, Run: noop})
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
		{"\u2003/\u00a0\t", DraftBareSlash, "\u2003/\u00a0\t", "", ""},
		{"/ rename", DraftUnknown, "/ rename", "", ""},
		{"/\u2003mem", DraftUnknown, "/\u2003mem", "", ""},
		{"/RenAme  新 标题\n第二行 ", DraftCommand, "/RenAme  新 标题\n第二行 ", "rename", "新 标题\n第二行"},
		{"/mem\tfoo", DraftCommand, "/mem\tfoo", "memory", "foo"},
		{"\u2003/mem\u00a0Foo", DraftCommand, "\u2003/mem\u00a0Foo", "memory", "Foo"},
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
	r.MustRegister(Spec{Name: "mode", Desc: "d", Usage: "/mode <plan|default>", Mode: UI,
		Validate: func(args string) (any, error) {
			if args != "plan" && args != "default" {
				return nil, ErrInvalidArgs
			}
			return "M:" + args, nil
		},
		Run: func(_ Env, v any) { got = v }})
	r.MustRegister(Spec{Name: "exit", Mode: UI, Run: noop})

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
	// 单独 / (允许前后空白)。
	for _, draft := range []string{"/", " \t/\u2003\n"} {
		env := newEnv(r)
		if o := Dispatch(r, env, draft); o.Sent || o.Action || len(env.submitted) != 0 || len(env.notices) != 1 || !strings.Contains(env.notices[0], "/help") {
			t.Fatalf("单独 / %q: %+v %v %v", draft, o, env.notices, env.submitted)
		}
	}
	// 未知命令:提示 + 原样发送。命令名不能与 / 分开。
	for _, draft := range []string{"/memroy", "/ exit", " \t/\u2003exit "} {
		env := newEnv(r)
		if o := Dispatch(r, env, draft); !o.Sent || o.Action || len(env.submitted) != 1 || env.submitted[0] != draft ||
			len(env.notices) != 1 || !strings.Contains(env.notices[0], "未知命令") || !strings.Contains(env.notices[0], "/help") {
			t.Fatalf("未知命令 %q: %+v %v %v", draft, o, env.notices, env.submitted)
		}
	}
	// 参数错误:用法提示 + 原样发送,不执行。
	env = newEnv(r)
	o := Dispatch(r, env, "/mode typo")
	if !o.Sent || o.Action || got != nil || len(env.notices) != 1 || !strings.Contains(env.notices[0], "用法: /mode <plan|default>") ||
		len(env.submitted) != 1 || env.submitted[0] != "/mode typo" {
		t.Fatalf("参数错误: %+v %v %v %v", o, env.notices, env.submitted, got)
	}
	// 合法命令:执行,不发送。
	env = newEnv(r)
	o = Dispatch(r, env, "/MODE default")
	if o.Sent || !o.Action || got != "M:default" || len(env.submitted) != 0 {
		t.Fatalf("合法命令: %+v %v %v", o, got, env.submitted)
	}
}

func TestBuiltinsRejectExtraArguments(t *testing.T) {
	r := Builtins(Actions{
		Resume: func(string) { t.Error("malformed /resume ran its handler") },
		Exit:   func() { t.Error("malformed exit ran its handler") },
	})
	for _, tc := range []struct{ draft, usage string }{
		{"/help status extra", "/help [命令]"},
		{" \t/H /status\u2003extra ", "/help [命令]"},
		{"/resume 1\t2", "/resume [序号|ID]"},
		{"/exit later", "/exit"},
		{"/QuIt later", "/exit"},
	} {
		t.Run(tc.draft, func(t *testing.T) {
			env := newEnv(r)
			if out := Dispatch(r, env, tc.draft); !out.Sent || out.Action {
				t.Errorf("expected ordinary message fallback: %+v", out)
			}
			if len(env.submitted) != 1 || env.submitted[0] != tc.draft {
				t.Errorf("expected one verbatim submission: %q", env.submitted)
			}
			if len(env.notices) != 1 || env.notices[0] != "用法: "+tc.usage {
				t.Errorf("expected canonical usage %q: %q", tc.usage, env.notices)
			}
		})
	}
}

func TestDispatchPromptUsesParsedValue(t *testing.T) {
	type reviewArgs struct{ path string }
	r := NewRegistry()
	expansions := 0
	r.MustRegister(Spec{Name: "review", Mode: Prompt, Usage: "/review <路径>",
		Validate: func(args string) (any, error) {
			if args == "" {
				return nil, ErrInvalidArgs
			}
			return reviewArgs{path: args}, nil
		},
		Prompt: func(v any) (string, error) {
			expansions++
			return " 请审查:" + v.(reviewArgs).path + "\n", nil
		}})
	env := newEnv(r)
	o := Dispatch(r, env, "/REVIEW\tSrc/\nFile ")
	if !o.Sent || o.Action || expansions != 1 || len(env.submitted) != 1 || env.submitted[0] != " 请审查:Src/\nFile\n" {
		t.Fatalf("提示词命令: %+v %q (展开 %d 次)", o, env.submitted, expansions)
	}

	env = newEnv(r)
	o = Dispatch(r, env, "/review\t")
	if !o.Sent || o.Action || expansions != 1 || len(env.submitted) != 1 || env.submitted[0] != "/review\t" ||
		len(env.notices) != 1 || !strings.Contains(env.notices[0], "用法: /review <路径>") {
		t.Fatalf("提示词参数错误: %+v %q %q (展开 %d 次)", o, env.submitted, env.notices, expansions)
	}
}

func TestDispatchPromptExpansionFailureStaysLocal(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		err        error
		want       string
	}{
		{"error", "不能发送", errors.New("无法读取模板"), "无法读取模板"},
		{"empty", "", nil, "提示词为空"},
		{"blank", " \t\n\u2003", nil, "提示词为空"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRegistry()
			r.MustRegister(Spec{Name: "review", Mode: Prompt, Prompt: func(v any) (string, error) {
				if v != "Src/\nFile" {
					t.Errorf("无 Validate 的 Prompt 应收到原参数: %#v", v)
				}
				return tc.text, tc.err
			}})
			env := newEnv(r)
			o := Dispatch(r, env, "/review\tSrc/\nFile ")
			if o.Sent || o.Action || len(env.submitted) != 0 || len(env.notices) != 1 || !strings.Contains(env.notices[0], tc.want) ||
				len(env.statuses) != 1 || !strings.Contains(env.statuses[0], tc.want) {
				t.Fatalf("展开失败应只提示 %q: %+v %q %q %q", tc.want, o, env.submitted, env.notices, env.statuses)
			}
		})
	}
}

func TestDiscoverHelpCompleteHints(t *testing.T) {
	r := NewRegistry()
	r.MustRegister(HelpCommand())
	r.MustRegister(Spec{Name: "new", Aliases: []string{"clear"}, Desc: "新会话", Usage: "/new", Mode: UI, Status: "/new 新会话", Run: noop})
	r.MustRegister(Spec{Name: "memory", Desc: "记忆", Args: "o/f/c/u/a", Mode: UI, Run: noop})
	r.MustRegister(Spec{Name: "skip", Desc: "跳过信任", Mode: UI, Hidden: true, Run: noop})

	help := HelpText(r)
	for _, want := range []string{"/help [命令]", "(别名 /clear)", "/new", "/memory", "参数: o/f/c/u/a"} {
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
	if !ok || len(cs) != 1 || cs[0].Insert != "/memory" || cs[0].Canonic != "memory" || cs[0].Args != "o/f/c/u/a" {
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
	for _, d := range []string{"", "abc", "//x", "/mem x", "/new ", "/ memory", "/\u2003memory"} {
		if _, ok := Complete(r, d); ok {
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

// /hooks:只读报告走 Notice 与状态行;带参数按语法错误回退给模型。
func TestHooksCommand(t *testing.T) {
	r := Builtins(Actions{HooksReport: func() string { return "hook 规则: 2 条" }})
	env := newEnv(r)
	Dispatch(r, env, "/hooks")
	if len(env.notices) != 1 || env.notices[0] != "hook 规则: 2 条" || len(env.statuses) != 1 || !strings.Contains(env.statuses[0], "/trust") {
		t.Fatalf("通知与状态: %v %v", env.notices, env.statuses)
	}
	if spec, ok := r.Lookup("hooks"); !ok || spec.Mode != Local {
		t.Fatalf("/hooks 应为 Local 命令: %+v %v", spec, ok)
	}
	env = newEnv(r)
	Dispatch(r, env, "/hooks extra")
	if len(env.submitted) != 1 || env.submitted[0] != "/hooks extra" {
		t.Fatalf("带参数应原样发给模型: %v", env.submitted)
	}
	if len(env.notices) != 1 || !strings.Contains(env.notices[0], "/hooks") {
		t.Fatalf("应提示用法: %v", env.notices)
	}
}

func TestWorktreeCommand(t *testing.T) {
	var calls []string
	r := Builtins(Actions{
		WorktreeList: func() string {
			calls = append(calls, "list")
			return "主仓库: /repo\n托管 Worktree（共 1 个）"
		},
		WorktreeEnter:  func(name string) { calls = append(calls, "enter:"+name) },
		WorktreeExit:   func() { calls = append(calls, "exit") },
		WorktreeRemove: func(name string) { calls = append(calls, "remove:"+name) },
		WorktreePrune:  func() { calls = append(calls, "prune") },
	})

	spec, ok := r.Lookup("wt")
	if !ok || spec.Name != "worktree" || spec.Mode != UI {
		t.Fatalf("/wt 应指向 worktree(UI): %+v %v", spec, ok)
	}

	valid := []struct {
		draft string
		want  string
	}{
		{"/worktree", "list"},
		{"/WT list", "list"},
		{"/wt enter", "enter:"},
		{"/worktree enter feat-a", "enter:feat-a"},
		{"/wt exit", "exit"},
		{"/worktree remove feat-a", "remove:feat-a"},
		{"/wt prune", "prune"},
	}
	for _, tc := range valid {
		calls = nil
		env := newEnv(r)
		out := Dispatch(r, env, tc.draft)
		if !out.Action || out.Sent || len(env.submitted) != 0 {
			t.Fatalf("%q 应作为本地命令执行: %+v submitted=%v", tc.draft, out, env.submitted)
		}
		if len(calls) != 1 || calls[0] != tc.want {
			t.Fatalf("%q 调用 = %v, want [%s]", tc.draft, calls, tc.want)
		}
		if tc.want == "list" && (len(env.notices) != 1 || !strings.Contains(env.notices[0], "主仓库")) {
			t.Fatalf("%q 应输出列表通知: %v", tc.draft, env.notices)
		}
	}

	// 子命令大小写敏感且多余/缺失参数按用法错误回退给模型。
	invalid := []string{
		"/worktree ENTER feat-a",
		"/wt List",
		"/wt remove",
		"/wt remove a b",
		"/wt enter a b",
		"/wt exit extra",
		"/wt prune extra",
		"/wt unknown",
	}
	for _, draft := range invalid {
		calls = nil
		env := newEnv(r)
		out := Dispatch(r, env, draft)
		if out.Action || !out.Sent || len(calls) != 0 || len(env.submitted) != 1 || env.submitted[0] != draft {
			t.Fatalf("非法参数 %q 应回退且不执行: out=%+v calls=%v submitted=%v", draft, out, calls, env.submitted)
		}
		if len(env.notices) != 1 || !strings.Contains(env.notices[0], "/worktree") {
			t.Fatalf("非法参数 %q 应提示用法: %v", draft, env.notices)
		}
	}
}

