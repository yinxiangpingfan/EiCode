package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/dop251/goja"
)

const skillScriptTimeout = 30 * time.Second
const skillScriptMaxCalls = 16

// RunSkillScript executes a previously approved script snapshot. Source is a
// function body with args and callTool(name, args) in scope.
func RunSkillScript(ctx context.Context, source string, args json.RawMessage) (Output, error) {
	ctx, cancel := context.WithTimeout(ctx, skillScriptTimeout)
	defer cancel()
	vm := goja.New()
	vm.SetMaxCallStackSize(256)
	stop := context.AfterFunc(ctx, func() { vm.Interrupt(ctx.Err()) })
	defer stop()
	caller := NestedCallerFrom(ctx)
	calls := 0
	bridge := vm.ToValue(func(name, input string) string {
		if ctx.Err() != nil {
			panic(vm.NewGoError(ctx.Err()))
		}
		if caller == nil {
			panic(vm.NewGoError(errors.New("skill script tool caller is unavailable")))
		}
		calls++
		if calls > skillScriptMaxCalls {
			panic(vm.NewGoError(errors.New("skill script tool call limit reached")))
		}
		if len(input) > MaxResultBytes || !json.Valid([]byte(input)) {
			panic(vm.NewTypeError("tool input must be bounded JSON"))
		}
		var obj map[string]json.RawMessage
		if json.Unmarshal([]byte(input), &obj) != nil || obj == nil {
			panic(vm.NewTypeError("tool input must be a JSON object"))
		}
		res := caller.CallNested(ctx, name, json.RawMessage(input))
		payload, err := json.Marshal(map[string]any{
			"content": res.Content, "isError": res.IsError, "rejected": res.Rejected,
			"ruleId": res.RuleID, "reason": res.Reason,
		})
		if err != nil {
			panic(vm.NewGoError(err))
		}
		return string(payload)
	})

	// Only JSON strings cross the Go/JavaScript boundary; the VM has no host loader.
	entry, err := vm.RunString(`(function(input, bridge, run) {
		const parse = JSON.parse, stringify = JSON.stringify;
		const result = run(parse(input), (name, args) => parse(bridge(name, stringify(args))));
		return result === undefined ? "" : (typeof result === "string" ? result : stringify(result));
	})`)
	if err != nil {
		return Output{}, err
	}
	fn, _ := goja.AssertFunction(entry)
	factory, err := vm.RunString(`(source => new Function("args", "callTool", '"use strict";\n' + source))`)
	if err != nil {
		return Output{}, err
	}
	compile, _ := goja.AssertFunction(factory)
	program, err := compile(goja.Undefined(), vm.ToValue(source))
	if err != nil {
		return Output{}, fmt.Errorf("skill script: %w", err)
	}
	value, err := fn(goja.Undefined(), vm.ToValue(string(args)), bridge, program)
	if ctx.Err() != nil {
		return Output{Interrupted: true, Content: ctx.Err().Error()}, nil
	}
	if err != nil {
		return Output{}, fmt.Errorf("skill script: %w", err)
	}
	return Output{Content: value.String()}, nil
}
