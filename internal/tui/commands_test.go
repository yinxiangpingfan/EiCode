// commands_test.go 斜杠命令统一管理在 TUI 回车入口上的验收:兼容清单遍历、提交分流规则、
// /new 与 /clear 的启动档位、只读报告、记忆提示中输入 / 与 Tab 补全键位。
package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tui "github.com/grindlemire/go-tui"

	"eicode/internal/agent"
	"eicode/internal/command"
	"eicode/internal/llm"
	"eicode/internal/perm"
	"eicode/internal/store"
)

// 遍历兼容清单中的 12 个旧名字及两个 MCP 子操作:全部已注册且可分发(不落到未知命令回退)。
func TestLegacyCommandsAllRegistered(t *testing.T) {
	c, _ := chatFixture(t)
	r := c.cmds
	for _, key := range []string{"new", "resume", "rename", "compact", "plan", "build", "mode",
		"trust", "skip", "memory", "mcp", "exit"} {
		if _, ok := r.Lookup(key); !ok {
			t.Errorf("旧命令 /%s 应已注册", key)
		}
	}
	for _, draft := range []string{"/mcp login srv", "/mcp logout srv"} {
		if p := command.Parse(r, draft); p.Kind != command.DraftCommand {
			t.Errorf("%s 应解析为命令, got %v", draft, p.Kind)
		}
	}
	for _, key := range []string{"help", "clear", "permissions", "status", "quit"} {
		if _, ok := r.Lookup(key); !ok {
			t.Errorf("新增命令 /%s 应已注册", key)
		}
	}
	// /skip 隐藏:不进通用帮助与 Tab 候选,但显式输入可解析。
	if strings.Contains(command.HelpText(r), "/skip") {
		t.Error("/skip 不应出现在通用帮助")
	}
	for _, c := range func() []command.Candidate { cs, _ := command.Complete(r, "/s"); return cs }() {
		if c.Insert == "/skip" {
			t.Error("/skip 不应出现在 Tab 候选")
		}
	}
	if p := command.Parse(r, "/skip"); p.Kind != command.DraftCommand {
		t.Errorf("/skip 显式输入应可解析, got %v", p.Kind)
	}
}

// 提交分流规则:普通正文、// 转义、单独 /、未知命令、参数错误、合法命令(大小写不敏感)。
func TestSubmitRouting(t *testing.T) {
	c, p := chatFixture(t)
	defer c.finishStream()
	lastUser := func(req llm.Request) string { return req.History[len(req.History)-1].Text() }

	c.handleSubmit(" 多行\n文本 ") // 普通多行原文:原样发送
	if got := lastUser(waitReq(t, p)); got != " 多行\n文本 " {
		t.Fatalf("普通正文应原样: %q", got)
	}
	drainTurn(t, c)

	c.handleSubmit("//plan") // 转义:只去掉第一个 /
	if got := lastUser(waitReq(t, p)); got != "/plan" {
		t.Fatalf("转义应只去掉一个 /: %q", got)
	}
	drainTurn(t, c)

	c.handleSubmit("/") // 单独 /:只提示 /help,不发送
	if c.turn != nil || !strings.Contains(lastNotice(c), "/help") {
		t.Fatalf("单独 / 应只提示: turn=%v notice=%q", c.turn, lastNotice(c))
	}

	c.handleSubmit("/memroy") // 未知命令:提示 + 原样发送
	if n := lastNotice(c); !strings.Contains(n, "未知命令") || !strings.Contains(n, "/help") {
		t.Fatalf("未知命令应提示 /help: %q", n)
	}
	if got := lastUser(waitReq(t, p)); got != "/memroy" {
		t.Fatalf("未知命令应原样发送: %q", got)
	}
	drainTurn(t, c)

	c.handleSubmit("/mode typo") // 参数语法错误:提示用法 + 原样发送,不切档
	if n := lastNotice(c); !strings.Contains(n, "用法: /mode <plan|default|strict|yolo>") {
		t.Fatalf("参数错误应提示用法: %q", n)
	}
	if c.mode != perm.ModeDefault {
		t.Fatalf("参数错误不应切档: %v", c.mode)
	}
	if got := lastUser(waitReq(t, p)); got != "/mode typo" {
		t.Fatalf("参数错误应原样发送: %q", got)
	}
	drainTurn(t, c)

	c.handleSubmit("/MODE strict") // 合法命令:本地执行,不发送
	if c.mode != perm.ModeStrict || c.turn != nil {
		t.Fatalf("/MODE strict 应切档且不发送: mode=%v turn=%v", c.mode, c.turn)
	}
	c.handleSubmit("/Build")
	if c.mode != perm.ModeDefault || c.turn != nil {
		t.Fatalf("/Build 应回 default 且不发送: mode=%v", c.mode)
	}
	c.SetSessions(&fakeSessions{}) // 合法命令的业务失败只反馈状态,不产生用户轮
	c.handleSubmit("/resume zzz")
	if c.turn != nil || !strings.Contains(c.status.Get(), "没有匹配的会话") {
		t.Fatalf("业务失败应只反馈状态: turn=%v status=%q", c.turn, c.status.Get())
	}
	c.handleSubmit("   ") // 空白草稿:忽略
	if c.turn != nil {
		t.Fatal("空白草稿不应发送")
	}
}

// 用户级 permissions.yaml 配 mode: strict 时,/new 与别名 /clear 都回到 strict;旧归档保留且可 /resume。
func TestNewAndClearKeepConfiguredStartupMode(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	userRules := filepath.Join(home, ".eicode", "permissions.yaml")
	if err := os.MkdirAll(filepath.Dir(userRules), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(userRules, []byte("mode: strict\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	session, err := store.Open(cwd, "fixture", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	engine, err := perm.New(cwd, perm.Paths{User: userRules})
	if err != nil {
		t.Fatal(err)
	}
	if engine.Mode() != perm.ModeStrict {
		t.Fatalf("前提:用户级启动档应为 strict, got %v", engine.Mode())
	}
	c := New(nil, session, engine, 0)
	c.SetSessions(storeSessions{cwd: cwd, provider: "fixture", model: "fixture"})
	if c.mode != perm.ModeStrict {
		t.Fatalf("启动档应取用户级配置 strict, got %v", c.mode)
	}

	if err := session.AppendTurn(store.Turn{User: "saved conversation"}); err != nil {
		t.Fatal(err)
	}
	first := session.ID
	c.command("/mode plan") // 当次运行改成 plan,新会话应回到配置的 strict
	c.handleSubmit("/new")
	if c.session.ID == first || c.mode != perm.ModeStrict || c.turn != nil || c.session.Archive() != "" {
		t.Fatalf("/new must return to strict without archiving: idChanged=%v mode=%v archive=%q", c.session.ID != first, c.mode, c.session.Archive())
	}
	second := c.session.ID
	c.command("/mode yolo")
	c.handleSubmit("/clear")
	if c.session.ID == second || c.mode != perm.ModeStrict || c.session.Archive() != "" {
		t.Fatalf("/clear must return to strict without archiving: idChanged=%v mode=%v archive=%q", c.session.ID != second, c.mode, c.session.Archive())
	}
	if items := c.sessions.Sessions(); len(items) != 1 || items[0].ID != first {
		t.Fatalf("only the archived conversation should be listed: %+v", items)
	}
	c.handleSubmit("/resume " + first)
	t.Cleanup(func() { c.session.Close() })
	if c.session.ID != first {
		t.Fatalf("应能 /resume 回旧会话: %s", c.session.ID)
	}
}

// storeSessions 与 cmd 的 sessionController 同款:测试内联,避免 tui 测试依赖 cmd 包。
type storeSessions struct {
	cwd, provider, model string
}

func (s storeSessions) Sessions() []store.ListItem {
	items, _ := store.List(s.cwd)
	return items
}
func (s storeSessions) Resume(id string) (*store.Session, string, error) {
	sess, err := store.OpenByID(s.cwd, id, s.provider, s.model)
	if err != nil {
		return nil, "", err
	}
	return sess, "已恢复会话 " + id[:min(6, len(id))], nil
}
func (s storeSessions) Delete(id string) error { return store.Delete(s.cwd, id) }

// /help 与 /status 只写界面通知,不发送;可选控制器缺失时有明确文案。
func TestHelpAndStatusReports(t *testing.T) {
	c, _ := chatFixture(t)
	c.command("/help")
	help := lastNotice(c)
	for _, want := range []string{"/help [命令]", "/new", "(别名 /clear)", "/compact [压缩说明]", "/permissions", "/status"} {
		if !strings.Contains(help, want) {
			t.Errorf("帮助缺少 %q:\n%s", want, help)
		}
	}
	if strings.Contains(help, "/skip") {
		t.Error("隐藏命令不应进通用帮助")
	}
	c.command("/help compact")
	if h := lastNotice(c); !strings.Contains(h, "用法: /compact [压缩说明]") {
		t.Fatalf("单项帮助: %q", h)
	}
	c.command("/help /clear")
	if h := lastNotice(c); !strings.Contains(h, "别名: /clear") {
		t.Fatalf("单项帮助应支持别名与前缀 /: %q", h)
	}
	c.command("/help zzz")
	if h := lastNotice(c); !strings.Contains(h, "没有这条命令") {
		t.Fatalf("不存在的命令: %q", h)
	}

	c.command("/status") // 未装配控制器
	st := lastNotice(c)
	for _, want := range []string{"会话:", "权限档位:", "压缩未启用", "用量(本次打开累计)", "MCP: 未启用", "记忆: 未装配"} {
		if !strings.Contains(st, want) {
			t.Errorf("/status 缺少 %q:\n%s", want, st)
		}
	}
	c.SetMCP(&fakeMCP{statuses: []MCPStatus{ // 装上 MCP 与记忆后的概览
		{Name: "a", State: MCPReady}, {Name: "b", State: MCPFailed}, {Name: "c", State: MCPFailed}}})
	c.SetContext(&fakeContext{enabled: true})
	c.command("/status")
	if st := lastNotice(c); !strings.Contains(st, "3 个 server") || !strings.Contains(st, "正常 1") || !strings.Contains(st, "失败 2") || !strings.Contains(st, "自动记忆开启") {
		t.Fatalf("/status MCP/记忆概览: %q", st)
	}
	if c.turn != nil {
		t.Fatal("只读报告不应发送对话")
	}
}

// /permissions:档位、信任与三层来源;项目层未信任时标为被忽略,/trust 后变为已加载。
func TestPermissionsReport(t *testing.T) {
	c, _ := newTrustTestApp(t, false, true)
	c.command("/mode strict")
	c.command("/permissions")
	rep := lastNotice(c)
	if !strings.Contains(rep, "权限档位: strict") || !strings.Contains(rep, "未信任") || !strings.Contains(rep, "未载入(文件不存在)") {
		t.Fatalf("档位/信任/未载入: %q", rep)
	}

	// 写入项目级规则:未信任 → 被忽略;/trust → 已加载。
	proj := t.TempDir()
	c2, _ := newTrustTestAppAt(t, proj, false)
	if err := os.MkdirAll(filepath.Join(proj, ".eicode"), 0o755); err != nil {
		t.Fatal(err)
	}
	rules := "rules:\n  - tool: bash\n    pattern: \"git status *\"\n    effect: allow\n"
	if err := os.WriteFile(filepath.Join(proj, ".eicode", "permissions.yaml"), []byte(rules), 0o644); err != nil {
		t.Fatal(err)
	}
	c2.command("/permissions")
	if r := lastNotice(c2); !strings.Contains(r, "未载入(文件存在,项目未信任而被忽略)") {
		t.Fatalf("未信任时项目层应标被忽略: %q", r)
	}
	c2.command("/trust")
	c2.command("/permissions")
	if r := lastNotice(c2); !strings.Contains(r, "已信任") || !strings.Contains(r, "project  1 条规则 · 已加载") {
		t.Fatalf("信任后项目层应已加载: %q", r)
	}
}

// 记忆提示等待单键时直接输入 /:先退出提示并保留斜杠,随后 /help 能正常进入分流。
func TestMemoryPromptLetsSlashThrough(t *testing.T) {
	c, _ := newTrustTestApp(t, false, true)
	c.command("/memory")
	if !c.pendingMemory {
		t.Fatal("/memory 后应等待单键")
	}
	if r, insert := inputRune(tui.KeyEvent{Key: tui.KeyRune, Rune: '/'}); !insert || r != '/' {
		t.Fatal("前提: / 应是可插入字符")
	}
	if c.handleMemoryKey('/') || c.pendingMemory {
		t.Fatal("输入 / 后应退出记忆提示并让输入框接收斜杠")
	}
	c.handleSubmit("/help")
	if c.turn != nil || !strings.Contains(lastNotice(c), "可用命令") {
		t.Fatalf("/help 应正常执行: turn=%v notice=%q", c.turn, lastNotice(c))
	}
	c.command("/memory") // 其它单键仍被记忆提示消费
	c.editor.SetText("")
	if !c.handleMemoryKey('o') {
		t.Fatal("记忆提示应消费 o")
	}
}

// Tab 补全键位:零/单/多匹配;候选打开时 ↑↓ 移动、Enter 只填入、Esc 关闭保留草稿。
func TestCompletionKeys(t *testing.T) {
	c, _ := chatFixture(t)
	c.editor.SetText("/zz") // 零匹配:保留草稿
	if !c.openCompletion("/zz") || c.completing != nil || c.editor.Text() != "/zz" || !strings.Contains(c.status.Get(), "没有匹配") {
		t.Fatalf("零匹配: completing=%v text=%q status=%q", c.completing, c.editor.Text(), c.status.Get())
	}
	c.editor.SetText("/per") // 单匹配:直接替换命令名,不提交
	c.editor.SetCursorPos(2)
	if c.openCompletion(c.editor.Text()) || c.editor.Text() != "/per" {
		t.Fatal("光标未到命令名末尾时不得补全")
	}
	c.editor.SetText("/per")
	if !c.openCompletion("/per") || c.completing != nil || c.editor.Text() != "/permissions" || c.turn != nil {
		t.Fatalf("单匹配: text=%q completing=%v turn=%v", c.editor.Text(), c.completing, c.turn)
	}
	if c.openCompletion("/ne x") { // 已进入参数位置:不补全
		t.Fatal("已有参数的草稿不应补全")
	}
	c.editor.SetText("/c") // 多匹配:弹列表,不改草稿
	if !c.openCompletion("/c") || c.completing == nil || c.editor.Text() != "/c" {
		t.Fatalf("多匹配应弹列表且不改草稿: %v %q", c.completing, c.editor.Text())
	}
	var inserts []string
	for _, it := range c.completing.items {
		inserts = append(inserts, it.Insert)
	}
	if strings.Join(inserts, " ") != "/clear /compact" {
		t.Fatalf("/c 候选应为 clear、compact(隐藏项 skip 不参与): %v", inserts)
	}
	rows := c.completionRows(9)
	if len(rows) < 2 || !strings.Contains(rows[len(rows)-1], "Enter 填入") {
		t.Fatalf("候选行应含操作提示: %v", rows)
	}
	if c.handleCompletionKey(tui.KeyEvent{Key: tui.KeyPageUp}) || c.completing == nil {
		t.Fatal("翻页键应交给转录区且不关闭候选")
	}
	if c.handleCompletionKey(tui.KeyEvent{Key: tui.KeyEnter, Mod: tui.ModShift}) || c.editor.Text() != "/c" {
		t.Fatal("Shift+Enter 不应选择候选")
	}
	sel0 := c.completing.sel
	if !c.handleCompletionKey(tui.KeyEvent{Key: tui.KeyDown}) || c.completing.sel != sel0+1 {
		t.Fatal("↓ 应移动选择")
	}
	c.handleCompletionKey(tui.KeyEvent{Key: tui.KeyUp})
	if c.completing.sel != sel0 {
		t.Fatal("↑ 应回到原选择")
	}
	if !c.handleCompletionKey(tui.KeyEvent{Key: tui.KeyEscape}) || c.completing != nil || c.editor.Text() != "/c" {
		t.Fatalf("Esc 应关闭候选并保留草稿: %v %q", c.completing, c.editor.Text())
	}
	c.openCompletion("/c")
	c.completing.sel = 1 // /compact
	if !c.handleCompletionKey(tui.KeyEvent{Key: tui.KeyEnter}) || c.completing != nil || c.editor.Text() != "/compact" || c.turn != nil {
		t.Fatalf("Enter 应只填入: text=%q turn=%v", c.editor.Text(), c.turn)
	}
	for _, d := range []string{"//x", "/new ", "abc"} { // 非补全位置
		if c.openCompletion(d) {
			t.Errorf("%q 不应补全", d)
		}
	}
}

// ────────────────────────────── 测试辅助 ──────────────────────────────

// drainTurn consumes a real terminal event and waits for the stream to close.
func drainTurn(t *testing.T, c *ChatApp) {
	t.Helper()
	if c.turn == nil {
		t.Fatal("no event stream to drain")
	}
	ch := c.turn
	done := false
	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				if !done || c.turn != nil {
					t.Fatal("stream closed without finishing the turn")
				}
				return
			}
			c.onEvent(ev)
			if ev.Kind == agent.EventTurnDone {
				done = true
				if ev.End != agent.EndDone || ev.Err != nil {
					t.Fatalf("turn did not succeed: %v, %v", ev.End, ev.Err)
				}
			}
		case <-deadline:
			c.finishStream()
			t.Fatal("timed out waiting for turn completion")
		}
	}
}

func waitReq(t *testing.T, p *captureProvider) llm.Request {
	t.Helper()
	select {
	case r := <-p.requests:
		return r
	case <-time.After(2 * time.Second):
		t.Fatal("应发送一次请求")
		return llm.Request{}
	}
}

// newTrustTestAppAt 在指定项目目录构造权限引擎(可预置信任)。
func newTrustTestAppAt(t *testing.T, proj string, trusted bool) (*ChatApp, *perm.Engine) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	engine, err := perm.New(proj, perm.Paths{
		User:    filepath.Join(t.TempDir(), "permissions.yaml"),
		Project: filepath.Join(proj, ".eicode", "permissions.yaml"),
		Local:   filepath.Join(proj, ".eicode", "permissions.local.yaml"),
		Trust:   filepath.Join(proj, ".eicode", "trusted"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if trusted {
		if err := engine.Trust(); err != nil {
			t.Fatal(err)
		}
	}
	session, err := store.Open(t.TempDir(), "fixture", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return New(nil, session, engine, 0), engine
}
