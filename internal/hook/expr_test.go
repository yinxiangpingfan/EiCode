package hook

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func TestParseExprPrecedence(t *testing.T) {
	// a=true b=false c=false:a || b && c 为真(&& 优先,等价于 a || (b && c));若错解成 (a || b) && c 则为假。
	ctx := Context{"a": true, "b": false, "c": false}
	n, err := parseExpr(`a == true || b == true && c == true`)
	if err != nil {
		t.Fatal(err)
	}
	if !n.eval(ctx) {
		t.Error("a || b && c 在 a=true c=false 时应为真(&& 优先于 ||)")
	}
	// 显式括号改变分组:(a || b) && c 为假;忽略括号的解析器会得到真。
	n, _ = parseExpr(`(a == true || b == true) && c == true`)
	if n.eval(ctx) {
		t.Error("(a || b) && c 在 a=true c=false 时应为假")
	}
	// 再用 b || a && c(a=false b=true)区分:正确为真,错解成 (b || a) && c 为假。
	ctx["a"], ctx["b"], ctx["c"] = false, true, false
	n, _ = parseExpr(`b == true || a == true && c == true`)
	if !n.eval(ctx) {
		t.Error("b || a && c 在 a=false b=true c=false 时应为真")
	}
	ctx["c"] = true
	if !n.eval(ctx) {
		t.Error("b || a && c 在 c=true 时应为真")
	}
	// a=false b=false c=true:a || b && c 为假——这是唯一能抓住「&& 忽略左操作数」的输入
	// (若 && 只看右边就为真)。
	ctx["a"], ctx["b"], ctx["c"] = false, false, true
	n, _ = parseExpr(`a == true || b == true && c == true`)
	if n.eval(ctx) {
		t.Error("a || b && c 在 a=false b=false c=true 时应为假(&& 必须看左操作数)")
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
	// 不存在的字段:加载校验拒绝;只经 parseExpr 时 == 与 != 都为假(不对缺失值取反)
	for src, want := range map[string]bool{`missing_field == "x"`: false, `missing_field != "x"`: false} {
		if _, err := compileExpr(src, PreToolUse); err == nil {
			t.Errorf("%s: 不存在的字段应校验失败", src)
		}
		n, _ := parseExpr(src)
		if got := n.eval(ctx); got != want {
			t.Errorf("%s: got %v want %v", src, got, want)
		}
	}
	// 类型不符的 != 也不命中:tool_input.timeout_ms 是数字,与字符串比较无论 == 还是 != 都为假
	n, _ := parseExpr(`tool_input.timeout_ms != "5000"`)
	if n.eval(ctx) {
		t.Error("类型不符的 != 应为假")
	}
}

func TestCompileExprNumberPrecision(t *testing.T) {
	ctx := Context{"tool_input": map[string]any{
		"id": int64(9007199254740992), "f": 2.5, "big": uint64(1 << 63),
		"count": int32(2), "fl": float32(2), "u": uint(3), "jn": json.Number("9007199254740992"),
		"fl64": float64(9007199254740992), "nan": math.NaN(), "inf": math.Inf(1), "badnum": json.Number("abc"),
		"rate32": float32(0.1), "rate64": 0.1, "max": uint64(math.MaxUint64),
		"nearMax": json.Number("18446744073709551614.9"), "overflow": json.Number("1e309"),
		"tiny": json.Number("1e-999999999"), "exponent": json.Number("1e-1"),
	}}
	for src, want := range map[string]bool{
		`tool_input.id == 9007199254740993`:            false,
		`tool_input.id == 9007199254740992`:            true,
		`tool_input.id != 9007199254740993`:            true,
		`tool_input.id != 9007199254740992`:            false,
		`tool_input.f == 2.5`:                          true,
		`tool_input.f == 2`:                            false,
		`tool_input.big == 9223372036854775807`:        false, // uint64 全范围精确比较
		`tool_input.big != 9223372036854775807`:        true,
		`tool_input.big == 9223372036854775808.0`:      true,
		`tool_input.big == 9223372036854775808`:        true,
		`tool_input.big != 9223372036854775808.1`:      true,
		`tool_input.max == 18446744073709551615`:       true,
		`tool_input.max == 18446744073709551614.9`:     false,
		`tool_input.max != 18446744073709551614.9`:     true,
		`tool_input.nearMax == 18446744073709551614.9`: true,
		`tool_input.nearMax == 18446744073709551615`:   false,
		`tool_input.rate32 == 0.1`:                     true,
		`tool_input.rate64 == 0.1`:                     true,
		`tool_input.rate64 != 0.10000000000000001`:     true,
		`tool_input.exponent == 0.1`:                   true,
		`tool_input.count == 02`:                       true,
		`tool_input.overflow == 0`:                     false,
		`tool_input.overflow != 0`:                     false,
		`tool_input.tiny != 0`:                         false,
		`tool_input.id == 9007199254740993.0`:          false, // 小数字面量按十进制原文精确比较,不随 float64 舍入
		`tool_input.id == 9007199254740992.0`:          true,
		`tool_input.jn == 9007199254740993.0`:          false,
		`tool_input.jn == 9007199254740992`:            true,
		`tool_input.count == 2`:                        true, // int32 走整数路径
		`tool_input.count == 2.0`:                      true, // 也走小数路径
		`tool_input.fl == 2`:                           true,
		`tool_input.u == 3`:                            true,
		`tool_input.f == 2.50`:                         true,
		`tool_input.fl64 == 9007199254740993`:          false, // float64 值与整数字面量精确比较,不随 float64 舍入
		`tool_input.fl64 == 9007199254740992`:          true,
		`tool_input.fl64 == 9007199254740992.0`:        true,
		`tool_input.nan == 0`:                          false, // NaN/Inf/坏数字:类型不符,== 与 != 都为假
		`tool_input.nan != 0`:                          false,
		`tool_input.inf != 0`:                          false,
		`tool_input.badnum != 0`:                       false, // json.Number 不是合法数字
		`tool_input.badnum == 0`:                       false,
	} {
		n, err := compileExpr(src, PreToolUse)
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		if got := n.eval(ctx); got != want {
			t.Errorf("%s: got %v want %v", src, got, want)
		}
	}
	if _, err := compileExpr(`tool_name ~= 123`, PreToolUse); err == nil {
		t.Error("~= 的右值只能是字符串")
	}
	if _, err := compileExpr(`tool_input.id == 18446744073709551616`, PreToolUse); err == nil {
		t.Error("超出 uint64 的整数字面量应报错")
	}
}

func TestCompileExprNormalizesJSONExponents(t *testing.T) {
	for _, tt := range []struct {
		input, literal string
		match          bool
		valid          bool
	}{
		{"0", "0", true, true},
		{"0e-400", "0", true, true},
		{"-0.00E+99999999999999999999", "0", true, true},
		{"1" + strings.Repeat("0", 400) + "e-400", "1", true, true},
		{"0." + strings.Repeat("0", 400) + "1E+401", "1", true, true},
		{"-1200.00e-3", "-1.2", true, true},
		{"1.01e0", "1", false, true},
		{"1e-400", "0", false, false},
		{"1e309", "0", false, false},
		{"[0]", "0", false, false},
	} {
		ctx := Context{"tool_input": map[string]any{"n": json.Number(tt.input)}}
		for op, want := range map[string]bool{"==": tt.match, "!=": tt.valid && !tt.match} {
			n, err := compileExpr("tool_input.n "+op+" "+tt.literal, PreToolUse)
			if err != nil {
				t.Fatal(err)
			}
			if got := n.eval(ctx); got != want {
				t.Errorf("%s %s %s = %v, want %v", tt.input, op, tt.literal, got, want)
			}
		}
	}
}

func TestCompileExprUnicodeParam(t *testing.T) {
	n, err := compileExpr(`tool_input.שם == "x"`, PreToolUse)
	if err != nil {
		t.Fatal(err)
	}
	if !n.eval(Context{"tool_input": map[string]any{"שם": "x"}}) {
		t.Error("unicode 参数名应能取值")
	}
}

func TestFieldOfUsageSubfields(t *testing.T) {
	if _, ok := fieldOf(Stop, "usage.input_tokens"); !ok {
		t.Error("usage.input_tokens 应存在")
	}
	if _, ok := fieldOf(Stop, "usage.input_toknes"); ok {
		t.Error("拼错的 usage 子字段应被拒绝")
	}
	if _, ok := fieldOf(Stop, "usage.input_tokens.x"); ok {
		t.Error("usage 子字段没有更深层")
	}
	if _, ok := fieldOf(PreToolUse, "tool_input.x.y"); ok {
		t.Error("tool_input 只开放一层子路径")
	}
}

func TestCompileExprFieldCatalog(t *testing.T) {
	bad := map[Event][]string{
		PreToolUse:       {`tool_nam == "bash"`, `tool_calls == "x"`, `tool_input == "x"`},
		SessionStart:     {`tool_name == "bash"`},
		PostToolUse:      {`duration_ms =~ /1/`, `is_error == "true"`, `tool_input == 1`},
		PreModelRequest:  {`history_messages == "3"`},
		UserPromptSubmit: {`user_text == 3`, `nested == true`},
		Stop:             {`usage.input_toknes == 10`, `usage == 1`},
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
