package tool

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

const coffeeSchema = `{
  "type": "object",
  "properties": {
    "drink": {"type": "string", "description": "what to order"},
    "size": {"type": "string", "enum": ["small", "medium", "large"], "description": "cup size"},
    "ice": {"type": "boolean"},
    "qty": {"type": "integer"},
    "notes": {"type": ["string", "null"], "description": "extra\ninstructions"},
    "shots": {"type": "array", "items": {"type": "number"}}
  },
  "required": ["drink", "size", "ice"],
  "additionalProperties": false
}`

func TestCheckArgsAcceptsValidAndRejectsProblems(t *testing.T) {
	ok := `{"drink":"latte","size":"large","ice":true,"qty":2,"notes":null,"shots":[1,2.5]}`
	if err := CheckArgs("mcp__coffee__order_coffee", "Order a coffee.", json.RawMessage(coffeeSchema), json.RawMessage(ok)); err != nil {
		t.Fatalf("合法参数不应报错: %v", err)
	}

	err := CheckArgs("mcp__coffee__order_coffee", "Order a coffee.", json.RawMessage(coffeeSchema),
		json.RawMessage(`{"drink":"latte","qty":"two","size":"grande","syrup":true}`))
	if err == nil {
		t.Fatal("应报错")
	}
	msg := err.Error()
	for _, want := range []string{
		`missing required argument "ice"`,
		`argument "qty" must be integer, got string`,
		`argument "size" must be one of "small" | "medium" | "large"`,
		`unknown argument "syrup"`,
		"declare function mcp__coffee__order_coffee(args: {",
		"drink: string,",
		"size: \"small\" | \"medium\" | \"large\",",
		"ice: boolean,",
		"notes?: string | null,",
		"shots?: number[],",
		"}): Promise<string>",
		"Description: Order a coffee.",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("错误说明应含 %q:\n%s", want, msg)
		}
	}
	// 必填在前、注释逐行
	if !strings.Contains(msg, "/** what to order */\n  drink: string,") || !strings.Contains(msg, "/** extra */\n  /** instructions */") {
		t.Fatalf("签名渲染不符:\n%s", msg)
	}

	if err := CheckArgs("x", "", json.RawMessage(coffeeSchema), json.RawMessage(`"latte"`)); err == nil || !strings.Contains(err.Error(), "must be a JSON object") {
		t.Fatalf("非对象参数: %v", err)
	}
	// 没有 schema:只检查是对象
	if err := CheckArgs("x", "", nil, json.RawMessage(`{"a":1}`)); err != nil {
		t.Fatalf("无 schema 时只检查对象: %v", err)
	}
	if err := CheckArgs("x", "", json.RawMessage(`{`), json.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), "schema") {
		t.Fatalf("坏 schema: %v", err)
	}
}

func TestNestedCallerContext(t *testing.T) {
	if NestedCallerFrom(context.Background()) != nil {
		t.Fatal("未注入应为 nil")
	}
	caller := &fakeCaller{}
	ctx := WithNestedCaller(context.Background(), caller)
	if NestedCallerFrom(ctx) != caller {
		t.Fatal("应取回注入的调用器")
	}
}

type fakeCaller struct {
	calls []string
	fail  map[string]string // name → 拒绝原因
}

func (f *fakeCaller) CallNested(_ context.Context, name string, args json.RawMessage) NestedResult {
	f.calls = append(f.calls, name+" "+string(args))
	if why, ok := f.fail[name]; ok {
		return NestedResult{Result: Result{Output: Output{Content: why}, IsError: true}, Rejected: true, RuleID: "rule.deny.local", Reason: why}
	}
	return NestedResult{Result: Result{Output: Output{Content: "ok:" + string(args)}}, RuleID: "approval.once"}
}
