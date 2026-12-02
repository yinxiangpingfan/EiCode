package hook

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeHooks(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestParseHooksValid(t *testing.T) {
	src := `
hooks:
  - id: no-rm-rf
    event: pre_tool_use
    if: tool_name == "bash" && tool_input.command =~ /rm\s+-rf\s+\//
    reject: true
    reason: "禁止 rm -rf /"
    timeout: 20
    action:
      - { type: command, command: "osascript -e 'display notification \"拦截\"'", timeout: 5 }
  - id: turn-webhook
    event: stop
    once: false
    action:
      - type: http
        url: http://127.0.0.1:7777/done
        method: post
        headers: { X-Event: "{{event}}" }
        body: '{"end_reason": "{{end_reason}}", "calls": {{model_calls}}}'
        async: true
      - { type: inject, text: "本轮结束:{{end_reason}}" }
  - id: single-mapping-action
    event: post_tool_use
    action:
      type: command
      command: ruff check {{tool_input.path}}
      inject: true
`
	rules, errs := parseHooks([]byte(src), "hooks.yaml", "user", map[string]string{})
	if len(errs) > 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
	if len(rules) != 3 {
		t.Fatalf("got %d rules", len(rules))
	}
	r := rules[0]
	if r.ID != "no-rm-rf" || r.Event != PreToolUse || !r.Reject || r.Reason != "禁止 rm -rf /" || r.Timeout != 20*time.Second {
		t.Errorf("rule 0 parsed wrong: %+v", r)
	}
	if r.If == nil || !r.If.eval(Context{"tool_name": "bash", "tool_input": map[string]any{"command": "rm -rf /"}}) {
		t.Error("rule 0 if should match")
	}
	if len(r.Actions) != 1 || r.Actions[0].Type != actCommand || r.Actions[0].Timeout != 5*time.Second {
		t.Errorf("rule 0 action wrong: %+v", r.Actions)
	}
	r = rules[1]
	if r.Once || len(r.Actions) != 2 || r.Actions[0].Method != "POST" || !r.Actions[0].Async || r.Actions[0].Headers["X-Event"] != "{{event}}" {
		t.Errorf("rule 1 parsed wrong: %+v", r.Actions)
	}
	if r.Actions[1].Type != actInject || r.Actions[1].Text != "本轮结束:{{end_reason}}" {
		t.Errorf("rule 1 inject wrong: %+v", r.Actions[1])
	}
	r = rules[2]
	if len(r.Actions) != 1 || !r.Actions[0].Inject || r.Actions[0].Command != "ruff check {{tool_input.path}}" {
		t.Errorf("single mapping action should be accepted: %+v", r.Actions)
	}
	if r.Line == 0 {
		t.Error("line should be recorded")
	}
}

func TestParseHooksErrors(t *testing.T) {
	cases := map[string]string{
		"missing id": `
hooks:
  - event: stop
    action: [{ type: inject, text: "x" }]`,
		"unknown event": `
hooks:
  - { id: a, event: stopp }`,
		"reject outside pre_tool_use": `
hooks:
  - { id: a, event: post_tool_use, reject: true, reason: "x" }`,
		"reject without reason": `
hooks:
  - { id: a, event: pre_tool_use, reject: true }`,
		"reason without reject": `
hooks:
  - { id: a, event: pre_tool_use, reason: "x" }`,
		"once on pre_tool_use": `
hooks:
  - { id: a, event: pre_tool_use, once: true, action: [{ type: inject, text: "x" }] }`,
		"async on pre_tool_use": `
hooks:
  - { id: a, event: pre_tool_use, action: [{ type: command, command: "echo", async: true }] }`,
		"command without command": `
hooks:
  - { id: a, event: stop, action: [{ type: command }] }`,
		"http without url": `
hooks:
  - { id: a, event: stop, action: [{ type: http, body: "{}" }] }`,
		"inject without text": `
hooks:
  - { id: a, event: stop, action: [{ type: inject }] }`,
		"inject true on inject action": `
hooks:
  - { id: a, event: stop, action: [{ type: inject, text: "x", inject: true }] }`,
		"unknown action type": `
hooks:
  - { id: a, event: stop, action: [{ type: subagent }] }`,
		"bad if": `
hooks:
  - { id: a, event: stop, if: "end_reason =" }`,
		"if field missing": `
hooks:
  - { id: a, event: session_start, if: "tool_name == \"bash\"" }`,
		"timeout range": `
hooks:
  - { id: a, event: stop, timeout: 601 }`,
		"action timeout range": `
hooks:
  - { id: a, event: stop, action: [{ type: command, command: "x", timeout: 0 }] }`,
		"placeholder quote adjacency": `
hooks:
  - { id: a, event: post_tool_use, action: [{ type: command, command: "echo '{{tool_input.path}}'" }] }`,
		"placeholder unknown field": `
hooks:
  - { id: a, event: stop, action: [{ type: inject, text: "{{tool_nam}}" }] }`,
		"explicit empty if": `
hooks:
  - { id: a, event: stop, if: "" }`,
		"blank if": `
hooks:
  - { id: a, event: stop, if: "   " }`,
		"empty subpath placeholder": `
hooks:
  - { id: a, event: stop, action: [{ type: inject, text: "{{event.}}" }] }`,
		"unknown rule field": `
hooks:
  - { id: a, event: stop, enabled: false }`,
		"unknown top-level": `
hookz: []`,
		"hooks not list": `
hooks: {}`,
		"duplicate field": `
hooks:
  - { id: a, event: stop, event: stop }`,
		"yaml syntax": `
hooks:
  - id: a
    event: [unclosed`,
	}
	for name, src := range cases {
		_, errs := parseHooks([]byte(src), "hooks.yaml", "user", map[string]string{})
		if len(errs) == 0 {
			t.Errorf("%s: 应报错", name)
			continue
		}
		if !strings.Contains(errs[0].Error(), "hooks.yaml:") {
			t.Errorf("%s: 错误应带文件与行号: %v", name, errs[0])
		}
	}
	// 规则 id 出现在错误里
	_, errs := parseHooks([]byte("hooks:\n  - { id: my-rule, event: stopp }"), "hooks.yaml", "user", map[string]string{})
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "my-rule") || !strings.Contains(errs[0].Error(), "hooks.yaml:2") {
		t.Errorf("错误应带规则 id 与行号: %v", errs)
	}
	// 多处错误一起报
	_, errs = parseHooks([]byte("hooks:\n  - { id: a, event: stopp }\n  - { id: b, event: stop, reject: true }"), "hooks.yaml", "user", map[string]string{})
	if len(errs) != 2 {
		t.Errorf("应报两处错误: %v", errs)
	}
	// 显式空 if 的错误文案要告诉作者怎么改成无条件
	_, errs = parseHooks([]byte("hooks:\n  - { id: a, event: stop, if: \"\" }"), "hooks.yaml", "user", map[string]string{})
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "if 不能为空") {
		t.Errorf("显式空 if 应报「不能为空」: %v", errs)
	}
}

func TestParseHooksIDUniqueAcrossLayers(t *testing.T) {
	ids := map[string]string{}
	if _, errs := parseHooks([]byte("hooks:\n  - { id: dup, event: stop }"), "user.yaml", "user", ids); len(errs) > 0 {
		t.Fatal(errs)
	}
	_, errs := parseHooks([]byte("hooks:\n  - { id: dup, event: stop }\n  - { id: other, event: stop }"), "project.yaml", "project", ids)
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "user.yaml:2") {
		t.Errorf("跨层重复 id 应报出首次位置: %v", errs)
	}
	if ids["other"] == "" {
		t.Error("没重复的规则应登记")
	}
}

func TestLoadLayer(t *testing.T) {
	dir := t.TempDir()
	missing := loadLayer(filepath.Join(dir, "none.yaml"), "user", map[string]string{})
	if missing.loaded || missing.err != nil || len(missing.rules) != 0 {
		t.Errorf("不存在的文件不是错误: %+v", missing)
	}
	empty := loadLayer(writeHooks(t, dir, "empty.yaml", "# 只有注释\n"), "user", map[string]string{})
	if empty.err != nil || len(empty.rules) != 0 {
		t.Errorf("空文件应无规则无错误: %+v", empty)
	}
	bad := loadLayer(writeHooks(t, dir, "bad.yaml", "hooks:\n  - { id: a, event: nope }\n"), "user", map[string]string{})
	if bad.err == nil || bad.loaded || len(bad.rules) != 0 {
		t.Errorf("坏文件应整层不生效: %+v", bad)
	}
	if !strings.Contains(bad.err.Error(), "bad.yaml:2") {
		t.Errorf("错误应带行号: %v", bad.err)
	}
	good := loadLayer(writeHooks(t, dir, "good.yaml", "hooks:\n  - { id: a, event: stop, action: [{ type: inject, text: \"x\" }] }\n"), "user", map[string]string{})
	if !good.loaded || len(good.rules) != 1 {
		t.Errorf("好文件应加载: %+v", good)
	}
}

func TestCheckPlaceholders(t *testing.T) {
	if err := checkPlaceholders("echo {{tool_input.path}}", PostToolUse, "f", 1, "r", true); err != nil {
		t.Errorf("合法占位符: %v", err)
	}
	if err := checkPlaceholders("echo {{ usage.input_tokens }} ok", Stop, "f", 1, "r", true); err != nil {
		t.Errorf("对象子字段与空格: %v", err)
	}
	if err := checkPlaceholders("echo {{ tool_calls }}", Stop, "f", 1, "r", true); err == nil {
		t.Error("stop 没有 tool_calls")
	}
	for _, s := range []string{"echo '{{x}}'", `echo "{{ duration_ms }}"`, "echo {{duration_ms}}'"} {
		if err := checkPlaceholders(s, PostToolUse, "f", 1, "r", true); err == nil {
			t.Errorf("%q: 占位符紧邻引号应报错", s)
		}
	}
	// 非 shell 模式允许引号(JSON body 里需要)
	if err := checkPlaceholders(`{"a": "{{end_reason}}"}`, Stop, "f", 1, "r", false); err != nil {
		t.Errorf("http body 里占位符旁的引号是合法的: %v", err)
	}
}
