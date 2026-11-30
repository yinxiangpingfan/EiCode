package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"eicode/internal/llm"
	"eicode/internal/logx"
	"eicode/internal/prompts"
	"eicode/internal/store"
)

// sessionController 用 store 适配 TUI 的 SessionController。
type sessionController struct {
	cwd      string
	provider string
	model    string
}

func (s sessionController) Sessions() []store.ListItem {
	items, err := store.List(s.cwd)
	if err != nil {
		logx.Dev().Info("会话列表失败", "err", err.Error())
		return nil
	}
	return items
}

func (s sessionController) Resume(id string) (*store.Session, string, error) {
	sess, err := store.OpenByID(s.cwd, id, s.provider, s.model)
	if err != nil {
		return nil, "", err
	}
	msg := fmt.Sprintf("已恢复会话 %s", id[:min(6, len(id))])
	return sess, msg, nil
}

func (s sessionController) Delete(id string) error { return store.Delete(s.cwd, id) }

// summarizer 后台会话摘要:有界正文 → 一次无工具请求 → 标题/语义摘要写入 sidecar。
// 可单独关闭;与自动记忆开关无关。失败保留原值,不重试风暴。
type summarizer struct {
	prov     llm.Provider
	model    string
	enabled  func() bool
	mu       sync.Mutex
	inFlight map[string]bool // 会话归档 → 在途
}

func newSummarizer(prov llm.Provider, model string, enabled func() bool) *summarizer {
	return &summarizer{prov: prov, model: model, enabled: enabled, inFlight: map[string]bool{}}
}

// Kick 异步生成/更新一次摘要;同一会话最多一个在途请求。
func (z *summarizer) Kick(archive string, turns int, firstUser, recent string) {
	if z == nil || z.prov == nil || archive == "" || (z.enabled != nil && !z.enabled()) {
		return
	}
	z.mu.Lock()
	if z.inFlight[archive] {
		z.mu.Unlock()
		return
	}
	z.inFlight[archive] = true
	z.mu.Unlock()
	go func() {
		defer func() {
			z.mu.Lock()
			delete(z.inFlight, archive)
			z.mu.Unlock()
		}()
		title, summary, err := z.generate(archive, firstUser, recent)
		if err != nil {
			logx.Dev().Info("会话摘要失败", "err", err.Error())
			return
		}
		if err := store.UpdateSummary(archive, title, summary, turns); err != nil {
			logx.Dev().Info("会话摘要写入失败", "err", err.Error())
		}
	}()
}

// generate 一次独立请求:只发有界的用户与助手正文,过滤已识别凭证。
func (z *summarizer) generate(archive, firstUser, recent string) (title, summary string, err error) {
	text := redact(firstUser + "\n…\n" + recent)
	if r := []rune(text); len(r) > 6000 {
		text = string(r[:6000])
	}
	req := llm.Request{
		Model:  z.model,
		System: prompts.SessionSummarySystem,
		History: []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText,
			Text: prompts.SessionSummaryUser(text)}}}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	stream, err := z.prov.Stream(ctx, req)
	if err != nil {
		return "", "", err
	}
	agg := llm.NewAggregator()
	var streamErr error
	for ev := range stream {
		switch ev.Kind {
		case llm.EventTextDelta:
			agg.AddText(ev.Text)
		case llm.EventError:
			streamErr = ev.Err
		}
	}
	if streamErr != nil {
		return "", "", streamErr
	}
	title, summary = prompts.ParseSessionSummary(agg.Message().Text())
	return title, summary, nil
}

// redact 过滤已识别的凭证形态(保守;无法保证识别全部秘密)。
var secretPatterns = []string{"sk-", "xoxb-", "ghp_", "AKIA", "-----BEGIN", "password=", "token="}

func redact(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		low := strings.ToLower(l)
		for _, p := range secretPatterns {
			if strings.Contains(low, strings.ToLower(p)) {
				lines[i] = "[redacted]"
				break
			}
		}
	}
	return strings.Join(lines, "\n")
}
