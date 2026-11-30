package main

import (
	"context"
	"strings"
	"sync"
	"testing"

	"eicode/internal/llm"
)

func TestRedactFiltersSecretLikeLines(t *testing.T) {
	in := "api_key = sk-abcdef12345\n普通一行\ntoken: ghp_xxx\nagain"
	out := redact(in)
	if strings.Contains(out, "sk-abcdef") || strings.Contains(out, "ghp_xxx") {
		t.Fatalf("凭证行应被过滤: %q", out)
	}
}
func TestRedactKeepsNormalLines(t *testing.T) {
	in := "用户:帮我重构\n助手:已完成"
	out := redact(in)
	if strings.Contains(out, "[redacted]") {
		t.Fatalf("普通行不应被过滤: %q", out)
	}
}

// 同一会话在途请求去重;关闭时不发请求。
func TestSummarizerInFlightDedup(t *testing.T) {
	var calls int
	var mu sync.Mutex
	p := &fakeSumProv{fn: func() {
		mu.Lock()
		calls++
		mu.Unlock()
	}}
	enabled := true
	z := newSummarizer(p, "m", func() bool { return enabled })
	z.Kick("/a.jsonl", 2, "u", "r")
	z.mu.Lock()
	inflight := z.inFlight["/a.jsonl"]
	z.mu.Unlock()
	if !inflight {
		t.Fatal("应标记在途")
	}
	// 等首个完成
	z.mu.Lock()
	for z.inFlight["/a.jsonl"] {
		z.mu.Unlock()
		z.mu.Lock()
	}
	z.mu.Unlock()
	if calls != 1 {
		t.Fatalf("应恰好一次: %d", calls)
	}
	enabled = false
	z.Kick("/a.jsonl", 12, "u", "r")
	if calls != 1 {
		t.Fatal("关闭时不应发请求")
	}
}

type fakeSumProv struct{ fn func() }

func (f *fakeSumProv) Name() string { return "f" }
func (f *fakeSumProv) Stream(ctx context.Context, req llm.Request) (<-chan llm.Event, error) {
	if f.fn != nil {
		f.fn()
	}
	ch := make(chan llm.Event, 1)
	ch <- llm.Event{Kind: llm.EventTextDelta, Text: "Title: T\n\nS"}
	close(ch)
	return ch, nil
}
