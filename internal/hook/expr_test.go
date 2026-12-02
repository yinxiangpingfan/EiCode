package hook

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestParseExprPrecedence(t *testing.T) {
	// a || b && c 等价于 a || (b && c):a 为假、b 为假、c 为真时整体为假;b 为真时为真。
	ctx := Context{"a": false, "b": false, "c": true}
	n, err := parseExpr(`a == true || b == true && c == true`)
	if err != nil {
		t.Fatal(err)
	}
	if n.eval(ctx) {
		t.Fatal("a || b && c 在 a=false b=false 时应为假(&& 优先于 ||)")
	}
	ctx["b"] = true
	if !n.eval(ctx) {
		t.Fatal("b=true 时 a || b && c 应为真")
	}
	// 括号改变优先级:(a || b) && c
	n, _ = parseExpr(`(a == true || b == true) && c == true`)
	ctx["a"], ctx["b"] = false, false
	if n.eval(ctx) {
		t.Fatal("(a || b) && c 在 a=b=false 时应为假")
	}
}

func TestCompileExprOperators(t *testing.T) {
	ctx := Context{
		"tool_name":  "bash",
		"tool_input": map[string]any{"command": "rm -rf /tmp/x && make", "timeout_ms": 5000},
		"nested":     true,
	}
	cases := []struct {
		src  string
		want bool
	}{
		{`tool_name == "bash"`, true},
		{`tool_name != "bash"`, false},
		{`tool_name == "read"`, false},
		{`tool_name != "read"`, true},
		{`tool_name =~ /(?i)BASH/`, true},
		{`tool_name ~= "ba??"`, true},
		{`tool_name ~= "read*"`, false},
		{`tool_input.command =~ /rm\s+-rf\s+\/tmp/`, true},
		{`nested == true`, true},
		{`nested == false`, false},
		{`tool_input.timeout_ms == 5000`, true},
		{`tool_input.timeout_ms == 5001`, false},
		{`tool_input.timeout_ms != 5001`, true},
		{`tool_input.command == "rm -rf /tmp/x && make"`, true},
		{`tool_input.command == 'rm -rf /tmp/x && make'`, true},
	}
	for _, c := range cases {
		n, err := compileExpr(c.src, PreToolUse)
		if err != nil {
			t.Fatalf("%s: %v", c.src, err)
		}
		if got := n.eval(ctx); got != c.want {
			t.Errorf("%s: got %v want %v", c.src, got, c.want)
		}
	}
	if _, err := compileExpr(`tool_name contains "rm"`, PreToolUse); err == nil {
		t.Error("未知操作符应解析失败")
	}
	// 不存在的字段:加载校验拒绝;只经 parseExpr 时求值为不相等
	for src, want := range map[string]bool{`missing_field == "x"`: false, `missing_field != "x"`: true} {
		if _, err := compileExpr(src, PreToolUse); err == nil {
			t.Errorf("%s: 不存在的字段应校验失败", src)
		}
		n, _ := parseExpr(src)
		if got := n.eval(ctx); got != want {
			t.Errorf("%s: got %v want %v", src, got, want)
		}
	}
}

func TestCompileExprFieldCatalog(t *testing.T) {
	bad := map[Event][]string{
		PreToolUse:       {`tool_nam == "bash"`, `tool_calls == "x"`, `tool_input == "x"`},
		SessionStart:     {`tool_name == "bash"`},
		PostToolUse:      {`duration_ms =~ /1/`, `is_error == "true"`, `tool_input == 1`},
		PreModelRequest:  {`history_messages == "3"`},
		UserPromptSubmit: {`user_text == 3`, `nested == true`},
	}
	for ev, srcs := range bad {
		for _, src := range srcs {
			if _, err := compileExpr(src, ev); err == nil {
				t.Errorf("%s: %q 应校验失败", ev, src)
			}
		}
	}
	good := map[Event][]string{
		PreToolUse:       {`tool_input.anything == "x"`, `tool_input.n == 1`, `tool_input.n == true`},
		PostToolUse:      {`duration_ms == 1000`, `is_error == true`, `result_preview =~ /err/`},
		SessionStart:     {`source == "resume"`, `cwd ~= "/Users/*/proj"`, `project_trusted == true`, `cwd =~ /x/ && source == "new"`},
		PreModelRequest:  {`history_messages == 3`, `request_kind != "retry"`, `request_kind ~= "n*"`},
		UserPromptSubmit: {`user_text == "hi"`, `user_text =~ /hi/`},
		Stop:             {`end_reason == "done"`, `model_calls == 2`, `usage.input_tokens == 10`},
		PostModelRequest: {`assistant_text ~= "*"`},
		PostCompact:      {`trigger == "auto"`, `before_tokens == 1`},
		AppExit:          {`mode == "yolo"`},
	}
	for ev, srcs := range good {
		for _, src := range srcs {
			if _, err := compileExpr(src, ev); err != nil {
				t.Errorf("%s: %q 应通过: %v", ev, src, err)
			}
		}
	}
}

func TestParseExprErrors(t *testing.T) {
	for _, src := range []string{
		`tool_name = "bash"`, `tool_name ==`, `&& tool_name == "x"`, `(tool_name == "x"`, `tool_name == "x")`,
		`tool_name =~ "rm\s+-rf\q"`, `tool_name =~ /rm/i`, `tool_name == "x" extra`, `"bash" == tool_name`, `!tool_name == "x"`,
		`tool_name. == "x"`, `tool_name == 1.`, `"unterminated`, `/unterminated`,
	} {
		if _, err := parseExpr(src); err == nil {
			t.Errorf("%q 应解析失败", src)
		}
	}
	n, err := parseExpr("")
	if err != nil || n != nil {
		t.Error("空表达式应返回 nil 且无错误")
	}
}

func TestParseExprUnicode(t *testing.T) {
	n, err := compileExpr(`user_text =~ /你好/ && user_text ~= "*世界*"`, UserPromptSubmit)
	if err != nil {
		t.Fatal(err)
	}
	if !n.eval(Context{"user_text": "你好,世界"}) {
		t.Error("unicode 正则与 glob 应匹配")
	}
}

func TestLookup(t *testing.T) {
	c := Context{"a": map[string]any{"b": map[string]any{"c": 1}}, "s": "x", "n": nil}
	if got := lookup(c, "a.b.c"); got != 1 {
		t.Errorf("a.b.c = %v", got)
	}
	for _, p := range []string{"a.x", "s.c", "n", "", "a.b.c.d"} {
		if got := lookup(c, p); got != nil {
			t.Errorf("%s 应为 nil,得到 %v", p, got)
		}
	}
}

func TestToFloat(t *testing.T) {
	for _, v := range []any{float64(2), int(2), int64(2), uint64(2), json.Number("2"), float32(2)} {
		if f, ok := toFloat(v); !ok || f != 2 {
			t.Errorf("%T: %v %v", v, f, ok)
		}
	}
	if _, ok := toFloat("2"); ok {
		t.Error("字符串不是数字")
	}
	var err error = errors.New("x")
	if _, ok := toFloat(err); ok {
		t.Error("error 不是数字")
	}
}
