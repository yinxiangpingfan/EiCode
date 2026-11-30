// eval_scenarios_test.go 评估手册 docs/prompt-eval-scenarios.md 中
// B5（Plan 注入节奏）、B6（git 变更只追加、不改快照）、C2（重启保留快照）的端到端用例。
package tui

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tui "github.com/grindlemire/go-tui"

	"eicode/internal/agent"
	"eicode/internal/llm"
	"eicode/internal/prompts"
	"eicode/internal/store"
	"eicode/internal/tool"
)

// scriptProvider 每轮返回固定助手文本并记录请求(不触网)。
type scriptProvider struct {
	reply    string
	requests []llm.Request
}

func (p *scriptProvider) Name() string { return "script" }

func (p *scriptProvider) Stream(_ context.Context, req llm.Request) (<-chan llm.Event, error) {
	p.requests = append(p.requests, req)
	ch := make(chan llm.Event, 2)
	ch <- llm.Event{Kind: llm.EventTextDelta, Text: p.reply}
	m := llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: p.reply}}}
	ch <- llm.Event{Kind: llm.EventDone, Message: &m}
	close(ch)
	return ch, nil
}

// submit 提交一条消息并消费该轮事件直到 TurnDone(测试里没有 Run 循环)。
func (c *ChatApp) submit(t *testing.T, text string) {
	t.Helper()
	c.editor.InsertText(text)
	c.editor.HandleEvent(tui.KeyEvent{Key: tui.KeyEnter})
	deadline := time.After(5 * time.Second)
	for {
		select {
		case prep := <-c.preparing:
			c.onTurnPrepared(prep)
		case ev, ok := <-c.turn:
			if !ok {
				t.Fatal("事件流在 TurnDone 前关闭")
			}
			c.onEvent(ev)
			if ev.Kind == agent.EventTurnDone {
				return
			}
		case <-deadline:
			t.Fatal("等待 TurnDone 超时")
		}
	}
}

// reminderAfterUser 返回请求历史末尾、本轮用户输入之后注入的补充消息文本(无则空串)。
func reminderAfterUser(hist []llm.Message) string {
	for i := len(hist) - 1; i >= 0; i-- {
		if hist[i].Origin == llm.OriginReminder {
			return hist[i].Text()
		}
		if hist[i].Origin == "" && hist[i].Role == llm.RoleUser {
			return ""
		}
	}
	return ""
}

// sessionFile 返回当前项目目录下唯一的会话文件内容。
func sessionFile(t *testing.T) string {
	t.Helper()
	root, err := store.Root()
	if err != nil {
		t.Fatal(err)
	}
	var found string
	filepath.Walk(filepath.Join(root, "projects"), func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.HasSuffix(path, ".jsonl") {
			b, rerr := os.ReadFile(path)
			if rerr == nil {
				found += string(b)
			}
		}
		return nil
	})
	return found
}

// B5:/plan 后连续 6 轮 —— 第 1 轮完整、2-5 轮精简、第 6 轮重复完整;
// 两种文本都持久入会话 JSONL;补充消息不渲染为气泡。
func TestEvalB5PlanCadenceSixTurns(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cwd := t.TempDir()
	session, err := store.Open(cwd, "script", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	envMsg := llm.Message{Role: llm.RoleUser, Origin: llm.OriginEnv,
		Blocks: []llm.Block{{Kind: llm.BlockText, Text: "<env>\nWorking directory: " + cwd + "\n</env>"}}}
	if err := session.AppendEnv(envMsg); err != nil {
		t.Fatal(err)
	}

	p := &scriptProvider{reply: "计划如下"}
	c := New(agent.New(p, builtinRegistry(t, cwd), nil), session, nil, 0)
	c.command("/plan")

	for turn := 1; turn <= 6; turn++ {
		c.submit(t, "第"+string(rune('0'+turn))+"轮:继续探索")
	}

	if len(p.requests) != 6 {
		t.Fatalf("应 6 次请求: %d", len(p.requests))
	}
	for i, req := range p.requests {
		turn := i + 1
		got := reminderAfterUser(req.History)
		if !strings.Contains(got, "<system-reminder>") {
			t.Fatalf("第 %d 轮缺提醒注入: %q", turn, got)
		}
		isFull := strings.Contains(got, "Plan mode is active")
		isMinimal := strings.Contains(got, "Plan mode is still active")
		if wantFull := turn == 1 || turn == 6; wantFull != isFull || isFull == isMinimal {
			t.Fatalf("第 %d 轮节奏不符(完整=%v): %q", turn, isFull, got)
		}
		// 系统提示词与工具表全程不变(缓存通道恒定)
		if req.System != prompts.System() {
			t.Fatalf("第 %d 轮系统提示词被改动", turn)
		}
		if len(req.Tools) != 6 {
			t.Fatalf("第 %d 轮工具表被裁剪: %d", turn, len(req.Tools))
		}
	}

	raw := sessionFile(t)
	if !strings.Contains(raw, "Plan mode is active") || !strings.Contains(raw, "Plan mode is still active") {
		t.Fatal("会话文件应同时记录完整与精简提醒")
	}
	if !strings.Contains(raw, `"origin":"reminder"`) {
		t.Fatal("补充消息应带 origin=reminder 落盘")
	}

	// 界面:6 个用户气泡 + 6 个助手气泡,注入消息不渲染
	if len(c.chat.entries) != 12 {
		t.Fatalf("视口条目应 12: %d", len(c.chat.entries))
	}
	for _, e := range c.chat.entries {
		if strings.Contains(e.Text, "system-reminder") {
			t.Fatal("补充消息不应渲染为对话气泡")
		}
	}
}

// B6:跨轮 git 变更 —— 只在末尾追加提醒,首条 env 快照字节不变,提醒带新 HEAD。
func TestEvalB6GitChangeKeepsSnapshot(t *testing.T) {
	cwd := initGitRepoForEval(t)
	tools, _ := tool.Builtin(cwd)
	head0 := gitOutEval(t, cwd, "rev-parse", "--short", "HEAD")

	p := &scriptProvider{reply: "看到变更"}
	ag := agent.New(p, tools, nil)
	envText := "<env>\nGit: branch main @ " + head0 + ", clean\n</env>"
	hist := []llm.Message{
		{Role: llm.RoleUser, Origin: llm.OriginEnv, Blocks: []llm.Block{{Kind: llm.BlockText, Text: envText}}},
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "第一问"}}},
	}
	drainAgent(t, ag.Run(context.Background(), hist, agent.RunOpts{GitWatch: true, CacheKey: "k"}))

	mustRunEval(t, cwd, "sh", "-c", "echo x >> a.txt && git add a.txt && git commit -qm second")
	head1 := gitOutEval(t, cwd, "rev-parse", "--short", "HEAD")
	if head1 == head0 {
		t.Fatal("测试自身:HEAD 应已变化")
	}

	hist = append(hist[:len(hist):len(hist)],
		llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "看到变更"}}},
		llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "现在的 git 状态?"}}})
	done := drainAgent(t, ag.Run(context.Background(), hist, agent.RunOpts{GitWatch: true, CacheKey: "k"}))

	if done.History[0].Text() != envText {
		t.Fatalf("首条 env 快照不得被改写:\n%q", done.History[0].Text())
	}
	last := p.requests[len(p.requests)-1]
	rem := reminderAfterUser(last.History)
	if !strings.Contains(rem, head1) {
		t.Fatalf("提醒应带新 HEAD %s: %q", head1, rem)
	}
	if strings.Contains(rem, head0) {
		t.Fatalf("提醒不应停留在旧 HEAD: %q", rem)
	}
	if strings.Contains(last.System, "git state") {
		t.Fatal("git 变更不应污染稳定系统提示词")
	}
}

// C2:退出重启 —— 历史首条仍是原快照(不重写),界面只恢复真实对话。
func TestEvalC2RestartKeepsSnapshot(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cwd := t.TempDir()

	s1, err := store.Open(cwd, "script", "m")
	if err != nil {
		t.Fatal(err)
	}
	envMsg := llm.Message{Role: llm.RoleUser, Origin: llm.OriginEnv,
		Blocks: []llm.Block{{Kind: llm.BlockText, Text: "<env>\nWorking directory: " + cwd + "\n</env>"}}}
	if err := s1.AppendEnv(envMsg); err != nil {
		t.Fatal(err)
	}
	p := &scriptProvider{reply: "回答一"}
	c1 := New(agent.New(p, builtinRegistry(t, cwd), nil), s1, nil, 0)
	c1.submit(t, "问题一")
	if len(c1.chat.entries) != 2 {
		t.Fatalf("首轮视口应 2 条: %d", len(c1.chat.entries))
	}
	s1.Close()

	s2, err := store.Open(cwd, "script", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if len(s2.History) < 3 {
		t.Fatalf("历史应至少 env+user+assistant: %d", len(s2.History))
	}
	if s2.History[0].Origin != llm.OriginEnv {
		t.Fatalf("首条应为 env 快照: %+v", s2.History[0])
	}
	if s2.History[0].Text() != envMsg.Text() {
		t.Fatal("重启后快照内容应逐字不变")
	}
	c2 := New(nil, s2, nil, 0)
	c2.LoadHistory()
	if len(c2.chat.entries) != 2 {
		t.Fatalf("恢复后视口应只有真实对话 2 条: %d", len(c2.chat.entries))
	}
	for _, e := range c2.chat.entries {
		if strings.Contains(e.Text, "<env>") || strings.Contains(e.Text, "system-reminder") {
			t.Fatal("注入消息不应渲染")
		}
	}
}

// ── 脚手架 ──

func initGitRepoForEval(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	mustRunEval(t, dir, "git", "init", "-q")
	mustRunEval(t, dir, "git", "config", "user.email", "t@t")
	mustRunEval(t, dir, "git", "config", "user.name", "t")
	mustRunEval(t, dir, "sh", "-c", "echo hi > a.txt && git add a.txt && git commit -qm init")
	return dir
}

func gitOutEval(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

func mustRunEval(t *testing.T, dir string, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
}

func drainAgent(t *testing.T, ch <-chan agent.Event) agent.Event {
	t.Helper()
	var last agent.Event
	deadline := time.After(10 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return last
			}
			if ev.Kind == agent.EventTurnDone {
				last = ev
			}
		case <-deadline:
			t.Fatal("agent 事件流超时")
		}
	}
}

func builtinRegistry(t *testing.T, cwd string) *tool.Registry {
	t.Helper()
	r, err := tool.Builtin(cwd)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
