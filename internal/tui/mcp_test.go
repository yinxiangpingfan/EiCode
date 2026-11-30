package tui

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tui "github.com/grindlemire/go-tui"

	"eicode/internal/agent"
	"eicode/internal/llm"
	"eicode/internal/perm"
	"eicode/internal/store"
	"eicode/internal/tool"
)

// fakeMCP 记录调用的 MCPController 替身。
type fakeMCP struct {
	statuses []MCPStatus
	updates  chan struct{}
	ready    func(ctx context.Context) error
	login    func(name string, showURL func(string)) error
	logouts  []string
	pending  bool // 存在未信任的项目级声明
	trusted  bool // TrustProject 被调用
	trustN   int
	trustErr error
}

func (f *fakeMCP) Statuses() []MCPStatus    { return f.statuses }
func (f *fakeMCP) Updates() <-chan struct{} { return f.updates }
func (f *fakeMCP) Ready() func(context.Context) error {
	return func(ctx context.Context) error {
		if f.ready != nil {
			return f.ready(ctx)
		}
		return nil
	}
}
func (f *fakeMCP) Login(_ context.Context, name string, showURL func(string)) error {
	return f.login(name, showURL)
}
func (f *fakeMCP) Logout(name string) error {
	f.logouts = append(f.logouts, name)
	return nil
}
func (f *fakeMCP) ProjectPending() bool { return f.pending }
func (f *fakeMCP) TrustProject(context.Context) (int, error) {
	f.trusted = true
	return f.trustN, f.trustErr
}

func lastNotice(c *ChatApp) string {
	for i := len(c.chat.entries) - 1; i >= 0; i-- {
		if c.chat.entries[i].Notice != "" {
			return c.chat.entries[i].Notice
		}
	}
	return ""
}

func statusText(c *ChatApp) string { return c.status.Get() }

func TestMcpCommandListsServers(t *testing.T) {
	c := New(nil, &store.Session{}, nil, 0)
	c.command("/mcp")
	if !strings.Contains(lastNotice(c), "MCP 未启用") {
		t.Fatalf("未装配: %q", lastNotice(c))
	}

	c.SetMCP(&fakeMCP{statuses: []MCPStatus{
		{Name: "grafana", State: MCPReady, Exposure: "codemode", Tools: 3},
		{Name: "ctx7", State: MCPNeedLogin, Exposure: "direct", Err: "MCP server 需要 OAuth 登录"},
		{Name: "bad", State: MCPFailed, Exposure: "codemode", Err: "command not found: nope"},
	}})
	c.command("/mcp")
	report := lastNotice(c)
	for _, want := range []string{
		"grafana · 正常 · codemode · 3 个工具",
		"ctx7 · 需要登录 · direct", "输入 /mcp login ctx7 登录",
		"bad · 失败 · codemode", "command not found: nope",
	} {
		if !strings.Contains(report, want) {
			t.Fatalf("/mcp 输出缺少 %q:\n%s", want, report)
		}
	}
	if frame := drawTranscript(&c.chat, 100, 20); !strings.Contains(frame, "3 个工具") {
		t.Fatalf("通知应渲染在转录区:\n%s", frame)
	}
	// 参数语法错误:界面提示用法,草稿原样作为普通对话发送;不触发任何 MCP 操作。
	c2, p2 := chatFixture(t)
	c2.SetMCP(c.mcp)
	c2.command("/mcp foo")
	if !strings.Contains(lastNotice(c2), "用法: /mcp [login|logout <server>]") {
		t.Fatalf("参数错误应提示用法: %q", lastNotice(c2))
	}
	awaitTurnPreparation(t, c2)
	select {
	case req := <-p2.requests:
		if last := req.History[len(req.History)-1]; last.Text() != "/mcp foo" {
			t.Fatalf("参数错误应原样发送, got %q", last.Text())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("参数错误应作为普通对话发送")
	}
	if f, ok := c2.mcp.(*fakeMCP); ok && (len(f.logouts) > 0 || f.trusted) {
		t.Fatal("参数错误不应触发 MCP 操作")
	}
	drainTurn(t, c2)

	empty := New(nil, &store.Session{}, nil, 0)
	empty.SetMCP(&fakeMCP{})
	empty.command("/mcp")
	if !strings.Contains(lastNotice(empty), "未配置 MCP server") {
		t.Fatalf("空配置: %q", lastNotice(empty))
	}
}

func TestMcpUpdateHintsOncePerOutage(t *testing.T) {
	f := &fakeMCP{statuses: []MCPStatus{{Name: "grafana", State: MCPFailed, Err: "boom"}}}
	c := New(nil, &store.Session{}, nil, 0)
	c.SetMCP(f)
	c.onMcpUpdate()
	if got := statusText(c); !strings.Contains(got, "MCP: grafana 连接失败(/mcp 查看)") {
		t.Fatalf("失败应提示一次: %q", got)
	}
	c.onMcpUpdate()
	if strings.Count(statusText(c), "grafana") != 1 {
		t.Fatalf("同一故障不应重复提示: %q", statusText(c))
	}
	f.statuses[0].State = MCPReady
	c.onMcpUpdate()
	f.statuses[0].State, f.statuses[0].Err = MCPNeedLogin, "需要登录"
	c.onMcpUpdate()
	if got := statusText(c); !strings.Contains(got, "/mcp login grafana") {
		t.Fatalf("恢复后再次出问题应重新提示: %q", got)
	}

	// 生成期间收到提示:留到本轮结束再显示
	c = New(nil, &store.Session{}, nil, 0)
	c.SetMCP(&fakeMCP{statuses: []MCPStatus{{Name: "a", State: MCPFailed}, {Name: "b", State: MCPNeedLogin}}})
	c.turn = make(chan agent.Event)
	defer c.finishStream()
	c.setStatus("回复中…")
	c.onMcpUpdate()
	if got := statusText(c); got != "回复中…" {
		t.Fatalf("生成期间不应改写状态行: %q", got)
	}
	c.onEvent(agent.Event{Kind: agent.EventTurnDone})
	if got := statusText(c); !strings.Contains(got, "MCP: a 连接失败") || !strings.Contains(got, "MCP: b 需要登录") {
		t.Fatalf("本轮结束应补上提示: %q", got)
	}
}

func TestFirstTurnWaitsForMcpReady(t *testing.T) {
	p := &captureProvider{requests: make(chan llm.Request, 1), events: make(chan llm.Event)}
	readyStarted := make(chan struct{})
	release := make(chan struct{})
	f := &fakeMCP{ready: func(ctx context.Context) error {
		close(readyStarted)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	c := New(agent.New(p, tool.NewRegistry(t.TempDir()), nil), &store.Session{}, nil, 0)
	c.SetMCP(f)
	defer c.finishStream()

	c.editor.InsertText("hi")
	c.editor.HandleEvent(tui.KeyEvent{Key: tui.KeyEnter})
	if got := statusText(c); got != "等待 MCP 连接…" {
		t.Fatalf("首个请求应先等待连接: %q", got)
	}
	select {
	case <-readyStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("首个请求未开始等待 MCP")
	}
	select {
	case <-p.requests:
		t.Fatal("等待期间不应发出模型请求")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	awaitTurnPreparation(t, c)
	select {
	case req := <-p.requests:
		if len(req.History) != 1 || req.History[0].Text() != "hi" {
			t.Fatalf("释放后应发出带用户输入的请求: %+v", req.History)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("释放后未发出模型请求")
	}

	// 事件经转发通道原样到达,终止事件后通道关闭
	p.events <- llm.Event{Kind: llm.EventDone, Stop: llm.StopEndTurn,
		Message: &llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "ok"}}}}
	close(p.events) // agent 消费到流关闭才判定本轮结束
	deadline := time.After(2 * time.Second)
	for done := false; !done; {
		var ev agent.Event
		var ok bool
		select {
		case ev, ok = <-c.turn:
			if !ok {
				t.Fatal("通道在终止事件之前关闭")
			}
			if ev.Kind == agent.EventTurnDone {
				if _, open := <-c.turn; open {
					t.Fatal("终止事件后通道应关闭")
				}
				done = true
			}
		case <-deadline:
			t.Fatal("未收到终止事件")
		}
	}

	// 之后的请求不再等待
	c.finishStream()
	p.events = make(chan llm.Event)
	defer close(p.events)
	f.ready = func(context.Context) error {
		t.Error("非首个请求不应等待 MCP")
		return nil
	}
	c.editor.InsertText("again")
	c.editor.HandleEvent(tui.KeyEvent{Key: tui.KeyEnter})
	select {
	case <-p.requests:
	case <-time.After(2 * time.Second):
		t.Fatal("第二个请求未发出")
	}
}

func TestMcpLoginAndLogoutFlow(t *testing.T) {
	f := &fakeMCP{login: func(name string, showURL func(string)) error {
		showURL("https://auth.example/authorize?x=1")
		return nil
	}}
	c := New(nil, &store.Session{}, nil, 0)
	c.SetMCP(f)
	c.command("/mcp login ctx7")
	if !strings.Contains(statusText(c), "登录中:ctx7") {
		t.Fatalf("状态行: %q", statusText(c))
	}
	var r loginResult
	select {
	case r = <-c.loginDone:
	case <-time.After(2 * time.Second):
		t.Fatal("登录未完成")
	}
	if r.name != "ctx7" || r.err != nil {
		t.Fatalf("登录结果: %+v", r)
	}
	c.drainNotices()
	c.onLoginDone(r.name, r.err)
	if got := lastNotice(c); !strings.Contains(got, "登录 ctx7 完成") {
		t.Fatalf("完成通知: %q", got)
	}
	if !strings.Contains(statusText(c), "已登录:ctx7") {
		t.Fatalf("状态行: %q", statusText(c))
	}

	// 登录进行中不接受第二个;授权链接通知显示在转录区
	block := make(chan struct{})
	f.login = func(name string, showURL func(string)) error {
		showURL("https://auth.example/authorize?y=2")
		<-block
		return errors.New("user denied")
	}
	c.command("/mcp login other")
	if !strings.Contains(statusText(c), "登录中:other") {
		t.Fatalf("上一次登录已结束,应能发起新的登录: %q", statusText(c))
	}
	c.command("/mcp login third")
	if !strings.Contains(statusText(c), "登录进行中:other") {
		t.Fatalf("登录进行中应拒绝新的登录: %q", statusText(c))
	}
	close(block)
	r = <-c.loginDone
	c.drainNotices()
	c.onLoginDone(r.name, r.err)
	if got := lastNotice(c); !strings.Contains(got, "失败:user denied") || !strings.Contains(statusText(c), "登录失败") {
		t.Fatalf("失败应报告: 通知=%q 状态=%q", got, statusText(c))
	}
	found := false
	for _, e := range c.chat.entries {
		if strings.Contains(e.Notice, "https://auth.example/authorize?y=2") {
			found = true
		}
	}
	if !found {
		t.Fatal("授权链接应显示在转录区")
	}

	c.command("/mcp logout ctx7")
	if len(f.logouts) != 1 || f.logouts[0] != "ctx7" || !strings.Contains(statusText(c), "已退出登录:ctx7") {
		t.Fatalf("退出登录: %v %q", f.logouts, statusText(c))
	}
}

func TestTrustLoadsProjectMCP(t *testing.T) {
	cwd := t.TempDir()
	engine, err := perm.New(cwd, perm.Paths{
		User: filepath.Join(t.TempDir(), "permissions.yaml"), Project: filepath.Join(cwd, ".eicode", "permissions.yaml"),
		Local: filepath.Join(cwd, ".eicode", "permissions.local.yaml"), Trust: filepath.Join(t.TempDir(), "trusted"),
	})
	if err != nil {
		t.Fatal(err)
	}
	c := New(nil, &store.Session{}, engine, 0)
	f := &fakeMCP{pending: true, trustN: 2}
	c.SetMCP(f)
	if h := c.startupHint(); !strings.Contains(h, "MCP server 声明") || !strings.Contains(h, "/trust") {
		t.Fatalf("启动提示: %q", h)
	}
	c.command("/trust")
	if !f.trusted || !strings.Contains(statusText(c), "项目内规则已生效") || !strings.Contains(statusText(c), "项目级 MCP server 2 个连接中") {
		t.Fatalf("/trust 后应加载项目级声明: trusted=%v status=%q", f.trusted, statusText(c))
	}

	c2 := New(nil, &store.Session{}, engine, 0)
	c2.SetMCP(&fakeMCP{pending: true, trustErr: errors.New("boom")})
	c2.command("/trust")
	if !strings.Contains(statusText(c2), "加载失败: boom") {
		t.Fatalf("加载失败应报告: %q", statusText(c2))
	}

	f3 := &fakeMCP{}
	c3 := New(nil, &store.Session{}, engine, 0)
	c3.SetMCP(f3)
	if c3.startupHint() != "" {
		t.Fatalf("没有待处理声明时不应提示: %q", c3.startupHint())
	}
	c3.command("/trust")
	if !f3.trusted || !strings.Contains(statusText(c3), "项目内规则已生效") || strings.Contains(statusText(c3), "项目级") {
		t.Fatalf("没有项目级声明(返回 0)时状态行不应提到它: %q", statusText(c3))
	}
}
