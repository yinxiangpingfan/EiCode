package prompts

import (
	"strings"
	"testing"
)

// System() 模块按优先级升序拼接,章节标题齐全,顺序恒定。
func TestSystemModuleOrder(t *testing.T) {
	s := System()
	wantOrder := []string{"# Identity", "# Behavior", "# Tool Use", "# Code Style", "# Safety", "# Output Style"}
	pos := 0
	for _, h := range wantOrder {
		i := strings.Index(s, h)
		if i < 0 {
			t.Fatalf("缺章节 %s", h)
		}
		if i < pos {
			t.Fatalf("章节乱序: %s 出现在 %d, 前一个止于 %d", h, i, pos)
		}
		pos = i
	}
	if !strings.HasPrefix(s, "# Identity") {
		t.Fatal("应以 Identity 开头")
	}
}

// 模块表暴露优先级,间隔 100,便于插位。
func TestModulePriorities(t *testing.T) {
	mods := Modules()
	if len(mods) != 6 {
		t.Fatalf("应有 6 个模块: %d", len(mods))
	}
	for i := 1; i < len(mods); i++ {
		if mods[i].Priority <= mods[i-1].Priority {
			t.Fatalf("优先级应严格递增: %d !< %d", mods[i-1].Priority, mods[i].Priority)
		}
		if mods[i].Priority-mods[i-1].Priority < 100 {
			t.Fatalf("优先级间隔应 >=100 便于插位: %d→%d", mods[i-1].Priority, mods[i].Priority)
		}
	}
}

// 双重强化:关键规则同时出现在系统提示词与工具描述。
func TestDoubleReinforcement(t *testing.T) {
	s := System()
	for _, want := range []string{"ALWAYS use the dedicated tool instead of an equivalent shell command", "Before editing a file, read it first", "read before edit is mandatory"} {
		if !strings.Contains(s, want) {
			t.Fatalf("系统提示词应含双重强化规则 %q", want)
		}
	}
	if !strings.Contains(ReadDescription, "ALWAYS use this instead of cat/head/tail") {
		t.Fatal("read 描述应写明替代 bash 读命令")
	}
	if !strings.Contains(EditDescription, "must read the file in this conversation") {
		t.Fatal("edit 描述应写明先读后改")
	}
	if !strings.Contains(BashDescription, "read/glob/grep instead") {
		t.Fatal("bash 描述应写明专用工具优先")
	}
}

// EnvBlock 渲染 <env> 快照。
func TestEnvBlock(t *testing.T) {
	s := EnvBlock("/tmp/demo", "darwin/arm64", "2026-02-14 10:00", true, "main", "a1b2c3d", 3, false)
	for _, want := range []string{"<env>", "</env>", "Working directory: /tmp/demo", "branch main @ a1b2c3d", "3 file(s) changed", "Platform: darwin/arm64", "2026-02-14 10:00"} {
		if !strings.Contains(s, want) {
			t.Fatalf("env 块缺 %q:\n%s", want, s)
		}
	}
	s2 := EnvBlock("/tmp/x", "linux/amd64", "2026-02-14 10:00", false, "", "", 0, false)
	if !strings.Contains(s2, "Is directory a git repo: no") {
		t.Fatalf("非 git 目录: %s", s2)
	}
}

// Reminder 包裹:固定抬头 + 标签。
func TestReminderWrapper(t *testing.T) {
	s := Reminder("do the thing")
	if !strings.HasPrefix(s, "<system-reminder>") || !strings.HasSuffix(s, "</system-reminder>") {
		t.Fatalf("标签不符: %s", s)
	}
	if !strings.Contains(s, "NOT input from the user") {
		t.Fatal("应声明非用户输入")
	}
}

// Plan 注入节奏:第 1 轮完整,2-5 精简,第 6/11 轮重复完整。
func TestPlanReminderCadence(t *testing.T) {
	full := func(s string) bool {
		return strings.Contains(s, "Plan mode is active") && strings.Contains(s, "Read-only exploration")
	}
	minimal := func(s string) bool { return strings.Contains(s, "Plan mode is still active") }
	cases := []struct {
		turn int
		full bool
	}{{1, true}, {2, false}, {3, false}, {4, false}, {5, false}, {6, true}, {7, false}, {11, true}}
	for _, c := range cases {
		s := PlanReminder(c.turn)
		if c.full && !full(s) {
			t.Fatalf("第 %d 轮应为完整指令:\n%s", c.turn, s)
		}
		if !c.full && !minimal(s) {
			t.Fatalf("第 %d 轮应为精简提醒:\n%s", c.turn, s)
		}
	}
}
