package tool

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

type skillScriptCaller func(context.Context, string, json.RawMessage) NestedResult

func (f skillScriptCaller) CallNested(ctx context.Context, name string, args json.RawMessage) NestedResult {
	return f(ctx, name, args)
}

func TestSkillScriptHostAccessAndToolBridge(t *testing.T) {
	var calls int
	ctx := WithNestedCaller(context.Background(), skillScriptCaller(func(_ context.Context, name string, args json.RawMessage) NestedResult {
		calls++
		if name != "read" || string(args) != `{"path":"notes.txt"}` {
			t.Fatalf("unexpected tool request: %s %s", name, args)
		}
		return NestedResult{Result: Result{IsError: true}, Rejected: true, RuleID: "skill.allowlist"}
	}))
	res, err := RunSkillScript(ctx, `return {
		require: typeof require, process: typeof process, fetch: typeof fetch,
		result: callTool("read", {path: args.file})
	};`, json.RawMessage(`{"file":"notes.txt"}`))
	if err != nil || calls != 1 || !strings.Contains(res.Content, `"ruleId":"skill.allowlist"`) {
		t.Fatalf("got %+v, calls=%d, err=%v", res, calls, err)
	}
	var got struct{ Require, Process, Fetch string }
	if err := json.Unmarshal([]byte(res.Content), &got); err != nil || got.Require != "undefined" || got.Process != "undefined" || got.Fetch != "undefined" {
		t.Fatalf("host globals unexpectedly present: %+v (%v)", got, err)
	}
}

func TestSkillScriptCancellationAndCallLimit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	res, err := RunSkillScript(ctx, `while (true) {}`, json.RawMessage(`{}`))
	if err != nil || !res.Interrupted {
		t.Fatalf("script did not report interruption: %+v, %v", res, err)
	}
	var calls int
	ctx = WithNestedCaller(context.Background(), skillScriptCaller(func(context.Context, string, json.RawMessage) NestedResult {
		calls++
		return NestedResult{}
	}))
	_, err = RunSkillScript(ctx, `for (let i = 0; i < 100; i++) callTool("read", {});`, json.RawMessage(`{}`))
	if err == nil || calls != skillScriptMaxCalls {
		t.Fatalf("call budget not enforced: %d calls, %v", calls, err)
	}
}
