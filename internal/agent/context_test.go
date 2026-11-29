package agent

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"eicode/internal/llm"
	"eicode/internal/tool"
)

// fakeContext 可变的会话级上下文来源:模拟 /trust 后内容变化、关闭后清空。
type fakeContext struct {
	msgs atomic.Pointer[[]llm.Message]
}

func (f *fakeContext) set(texts ...string) {
	var ms []llm.Message
	for _, t := range texts {
		ms = append(ms, llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: t}}})
	}
	f.msgs.Store(&ms)
}

func (f *fakeContext) Context() []llm.Message {
	if p := f.msgs.Load(); p != nil {
		return *p
	}
	return nil
}

func ctxText(ev Event) string {
	var sb strings.Builder
	for _, m := range ev.History {
		sb.WriteString(m.Text())
	}
	return sb.String()
}

// 上下文来源的内容进入每个请求的 Prefix、紧跟 <env> 之后;不进入 Turn/History(不落盘)。
func TestContextSourcePrefixPerRequest(t *testing.T) {
	tools, _ := tool.Builtin(t.TempDir())
	fp := &scriptedProvider{rounds: [][]llm.Event{{doneMsg(llm.Block{Kind: llm.BlockText, Text: "ok"})}}}
	a := New(fp, tools, nil)
	src := &fakeContext{}
	src.set("AGENTS rules")
	a.SetContextSource(src)

	hist := []llm.Message{
		{Role: llm.RoleUser, Origin: llm.OriginEnv, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "<env>"}}},
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "hi"}}},
	}
	var done Event
	for ev := range a.Run(context.Background(), hist, RunOpts{}) {
		if ev.Kind == EventTurnDone {
			done = ev
		}
	}
	req := fp.reqs[len(fp.reqs)-1]
	if len(req.Prefix) != 1 || req.Prefix[0].Text() != "AGENTS rules" {
		t.Fatalf("请求应带 1 条前缀: %+v", req.Prefix)
	}
	if req.Prefix[0].Origin != llm.OriginContext {
		t.Fatalf("前缀消息应标 origin=context: %q", req.Prefix[0].Origin)
	}
	if strings.Contains(ctxText(done), "AGENTS rules") {
		t.Fatal("上下文不应进入持久化历史/Turn")
	}
	for _, m := range done.Turn {
		if m.Origin == llm.OriginContext {
			t.Fatal("Turn 不应包含 context 消息")
		}
	}
}

// 来源内容变化(如 /trust 后加载项目指令)在下一请求即生效,不需要新会话。
func TestContextSourcePicksUpChangesNextRequest(t *testing.T) {
	tools, _ := tool.Builtin(t.TempDir())
	fp := &scriptedProvider{rounds: [][]llm.Event{
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "a"})},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "b"})},
	}}
	a := New(fp, tools, nil)
	src := &fakeContext{}
	src.set("user rules")
	a.SetContextSource(src)

	run := func(text string) {
		hist := []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: text}}}}
		for range a.Run(context.Background(), hist, RunOpts{}) {
		}
	}
	run("one")
	src.set("user rules", "project rules")
	run("two")
	if len(fp.reqs) != 2 {
		t.Fatalf("应有 2 个请求,got %d", len(fp.reqs))
	}
	if n := len(fp.reqs[0].Prefix); n != 1 {
		t.Fatalf("第一请求前缀应为 1 条,got %d", n)
	}
	if n := len(fp.reqs[1].Prefix); n != 2 || fp.reqs[1].Prefix[1].Text() != "project rules" {
		t.Fatalf("第二请求应看到新增的项目指令,got %+v", fp.reqs[1].Prefix)
	}
}

// 无上下文来源或来源返回空时,请求前缀为空(行为与从前完全一致)。
func TestContextSourceEmptyIsNoop(t *testing.T) {
	tools, _ := tool.Builtin(t.TempDir())
	fp := &scriptedProvider{rounds: [][]llm.Event{
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "a"})},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "b"})},
	}}
	a := New(fp, tools, nil)
	src := &fakeContext{}
	a.SetContextSource(src)

	run := func() {
		hist := []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "x"}}}}
		for range a.Run(context.Background(), hist, RunOpts{}) {
		}
	}
	run()
	src.set()
	run()
	for i, r := range fp.reqs {
		if len(r.Prefix) != 0 {
			t.Fatalf("req %d 不应有前缀: %+v", i, r.Prefix)
		}
	}
}
