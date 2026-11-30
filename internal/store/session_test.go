package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"eicode/internal/llm"
	"eicode/internal/logx"
)

func setup(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	rootOverride = root
	logx.Init(root, "off")
	t.Cleanup(func() { rootOverride = "" })
	return root
}

func TestCreateAppendRestore(t *testing.T) {
	root := setup(t)
	cwd := t.TempDir()

	s1, err := Open(cwd, "anthropic", "claude-sonnet-4")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s1.Close()
	if !s1.IsDraft() || s1.file != nil {
		t.Fatal("opening without history must not allocate a file handle")
	}

	err = s1.AppendTurn(Turn{
		TS:   time.Now(),
		User: "你好",
		Blocks: []llm.Block{
			{Kind: llm.BlockThinking, Text: "思考"},
			{Kind: llm.BlockText, Text: "你好!"},
		},
		Usage: llm.Usage{InputTokens: 10, OutputTokens: 5, ElapsedMS: 120},
	})
	if err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}
	if len(s1.History) != 2 || s1.IsDraft() || s1.file == nil {
		t.Fatalf("first turn must be stored; history=%d, draft=%v", len(s1.History), s1.IsDraft())
	}

	// 重新打开:应恢复同一会话
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(cwd, "anthropic", "claude-sonnet-4")
	if err != nil {
		t.Fatalf("重开: %v", err)
	}
	defer s2.Close()
	if s2.ID != s1.ID {
		t.Fatalf("应恢复同一会话: %s vs %s", s2.ID, s1.ID)
	}
	if len(s2.History) != 2 {
		t.Fatalf("恢复历史应 2 条: %d", len(s2.History))
	}
	if s2.History[1].Blocks[0].Kind != llm.BlockThinking || s2.History[1].Blocks[0].Text != "思考" {
		t.Errorf("思考块应保留在会话记录: %+v", s2.History[1].Blocks)
	}

	// 文件落在按项目分组的目录:JSONL、派生的 meta sidecar 和元数据锁。
	wantDir := filepath.Join(root, "projects", encodeCwd(cwd))
	ents, err := os.ReadDir(wantDir)
	if err != nil {
		t.Fatal(err)
	}
	var sawJSONL, sawMeta, sawLock bool
	for _, e := range ents {
		switch {
		case strings.HasPrefix(e.Name(), "session-") && strings.HasSuffix(e.Name(), ".jsonl"):
			sawJSONL = true
		case strings.HasSuffix(e.Name(), metaName):
			sawMeta = true
		case e.Name() == metaLockName && e.Type().IsRegular():
			sawLock = true
		}
	}
	if len(ents) != 3 || !sawJSONL || !sawMeta || !sawLock {
		t.Fatalf("应有 JSONL、meta sidecar 与锁文件: %v", ents)
	}
}

func TestPerProjectIsolation(t *testing.T) {
	setup(t)
	a := openFixture(t, t.TempDir(), "")
	b := openFixture(t, t.TempDir(), "")
	if err := a.AppendTurn(Turn{TS: time.Now(), User: "A 项目问题",
		Blocks: []llm.Block{{Kind: llm.BlockText, Text: "A 回答"}}}); err != nil {
		t.Fatal(err)
	}
	b.Close()
	b2 := openFixture(t, b.Cwd, "")
	if b2.ID == b.ID || len(b2.History) != 0 || !b2.IsDraft() {
		t.Fatalf("B must open an unrelated draft without a saved turn: %s, %d", b2.ID, len(b2.History))
	}
}

func TestNewDraft(t *testing.T) {
	setup(t)
	s := openFixture(t, t.TempDir(), "")
	if err := s.AppendTurn(Turn{TS: time.Now(), User: "q",
		Blocks: []llm.Block{{Kind: llm.BlockText, Text: "a"}}}); err != nil {
		t.Fatal(err)
	}
	oldID, oldPath := s.ID, s.Archive()
	if err := s.NewDraft(s.Provider, s.Model); err != nil {
		t.Fatal(err)
	}
	if s.ID == oldID || len(s.History) != 0 || !s.IsDraft() || s.Archive() != "" {
		t.Fatalf("expected a clean draft: %q, history=%d, archive=%q", s.ID, len(s.History), s.Archive())
	}
	if got := openFixture(t, s.Cwd, oldID); got.Archive() != oldPath {
		t.Fatalf("old archive was not preserved: %q", got.Archive())
	}
}

func TestEncodeCwd(t *testing.T) {
	if got := encodeCwd("/Users/x/work/foo"); got != "-Users-x-work-foo" {
		t.Errorf("encodeCwd: %s", got)
	}
}

func TestCorruptFallsBackToNew(t *testing.T) {
	root := setup(t)
	cwd := t.TempDir()
	dir := filepath.Join(root, "projects", encodeCwd(cwd))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "session-20250101-000000-abc.jsonl")
	if err := os.WriteFile(p, []byte("not-json\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := Open(cwd, "anthropic", "m")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	if len(s.History) != 0 || !s.IsDraft() || s.file != nil {
		t.Fatalf("unverifiable history should fall back to an unpersisted draft: %d", len(s.History))
	}
	if s.ID == "abc" || s.Archive() == p || archiveText(t, p) != "not-json\n" {
		t.Fatal("archive without identity must be preserved intact")
	}
}

// TestTurnMessagesRoundTrip 工具轮落盘与恢复:tool_use/tool_result/签名思考块往返。
func TestTurnMessagesRoundTrip(t *testing.T) {
	dir := t.TempDir()
	rootOverride = dir
	logx.Init(dir, "off")
	defer func() { rootOverride = "" }()

	cwd := t.TempDir()
	s, err := Open(cwd, "anthropic", "claude")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	const diff = "--- a.go\n+++ a.go\n@@ -1 +1 @@\n-before\n+after\n"
	turn := []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "读文件"}}},
		{Role: llm.RoleAssistant, Blocks: []llm.Block{
			{Kind: llm.BlockThinking, Text: "想", Signature: "sig-1"},
			{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{ID: "t1", Name: "read", Input: json.RawMessage(`{"path":"a.go"}`)}},
			{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{ID: "t2", Name: "edit", Input: json.RawMessage(`{"path":"a.go","old_text":"before","new_text":"after"}`)}},
		}},
		{Role: llm.RoleUser, Blocks: []llm.Block{
			{Kind: llm.BlockToolResult, ToolResult: &llm.ToolResult{ToolID: "t1", Name: "read", Content: "内容", IsError: false}},
			{Kind: llm.BlockToolResult, ToolResult: &llm.ToolResult{ToolID: "t2", Name: "edit", Content: "Replaced text", Diff: diff}},
		}},
		{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "完成"}}},
	}
	if err := s.AppendTurn(Turn{TS: time.Now(), User: "读文件", Messages: turn, Usage: llm.Usage{InputTokens: 3, OutputTokens: 4}}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// 重新打开:历史应含全部 4 条消息,块字段完整
	s2, err := Open(cwd, "anthropic", "claude")
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if len(s2.History) != 4 {
		t.Fatalf("历史应 4 条: %d", len(s2.History))
	}
	assistant := s2.History[1]
	if assistant.Blocks[0].Kind != llm.BlockThinking || assistant.Blocks[0].Signature != "sig-1" {
		t.Fatalf("思考块签名: %+v", assistant.Blocks[0])
	}
	tu := assistant.Blocks[1].ToolUse
	if tu == nil || tu.ID != "t1" || tu.Name != "read" || string(tu.Input) != `{"path":"a.go"}` {
		t.Fatalf("tool_use 往返: %+v", tu)
	}
	tr := s2.History[2].Blocks[0].ToolResult
	if tr == nil || tr.ToolID != "t1" || tr.Content != "内容" || tr.IsError || tr.Diff != "" {
		t.Fatalf("tool_result 往返: %+v", tr)
	}
	edit := s2.History[2].Blocks[1].ToolResult
	if edit == nil || edit.ToolID != "t2" || edit.Content != "Replaced text" || edit.Diff != diff {
		t.Fatalf("edit diff did not survive session reload: %+v", edit)
	}
	if s2.History[3].Text() != "完成" {
		t.Fatalf("最终消息: %+v", s2.History[3])
	}
}

// TestLegacyTurnCompat 旧格式 turn 行(无 messages)照常加载。
func TestLegacyTurnCompat(t *testing.T) {
	dir := t.TempDir()
	rootOverride = dir
	logx.Init(dir, "off")
	defer func() { rootOverride = "" }()

	// 手工构造一个旧格式会话文件
	cwd := t.TempDir()
	writeArchive(t, archiveDir(t, cwd), cwd, "abc123",
		`{"type":"turn","ts":"2025-01-01T00:00:01Z","user":"旧问题","blocks":[{"kind":"thinking","text":"旧思考"},{"kind":"text","text":"旧回答"}],"usage":{"input_tokens":1,"output_tokens":2,"cached_tokens":0,"elapsed_ms":10}}`)
	s, err := Open(cwd, "anthropic", "claude")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if len(s.History) != 2 {
		t.Fatalf("旧格式应重建 2 条: %d", len(s.History))
	}
	if s.History[0].Role != llm.RoleUser || s.History[0].Text() != "旧问题" {
		t.Fatalf("user: %+v", s.History[0])
	}
	if s.History[1].Blocks[0].Kind != llm.BlockThinking || s.History[1].Blocks[1].Text != "旧回答" {
		t.Fatalf("assistant: %+v", s.History[1].Blocks)
	}

	// 新旧混写:旧会话继续追加新格式轮
	if err := s.AppendTurn(Turn{TS: time.Now(), User: "新问题", Messages: []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "新问题"}}},
		{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "新回答"}}},
	}}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s2 := openFixture(t, cwd, "abc123")
	if len(s2.History) != 4 {
		t.Fatalf("混写应 4 条: %d", len(s2.History))
	}
}

// TestPermEvidenceRoundTrip 决策证据(perm_rule/perm_reason)随工具结果落盘与恢复。
func TestPermEvidenceRoundTrip(t *testing.T) {
	dir := t.TempDir()
	rootOverride = dir
	t.Cleanup(func() { rootOverride = "" })
	cwd := t.TempDir()
	s, err := Open(cwd, "test", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	turn := Turn{
		TS: time.Now(), User: "跑个命令",
		Messages: []llm.Message{
			{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockToolUse,
				ToolUse: &llm.ToolUse{ID: "t1", Name: "bash", Input: []byte(`{"command":"ls"}`)}}}},
			{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockToolResult,
				ToolResult: &llm.ToolResult{ToolID: "t1", Name: "bash", Content: "[exit 0]",
					PermRuleID: "approval.once", PermReason: ""}}}},
		},
	}
	if err := s.AppendTurn(turn); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2, err := Open(cwd, "test", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	var got *llm.ToolResult
	for _, m := range s2.History {
		for _, b := range m.Blocks {
			if b.Kind == llm.BlockToolResult && b.ToolResult != nil && b.ToolResult.ToolID == "t1" {
				got = b.ToolResult
			}
		}
	}
	if got == nil || got.PermRuleID != "approval.once" {
		t.Fatalf("决策证据应往返保留: %+v", got)
	}
}

func TestToolResultSpillRoundTrip(t *testing.T) {
	setup(t)
	cwd := t.TempDir()
	s := openFixture(t, cwd, "")
	tr := &llm.ToolResult{ToolID: "1", Name: "bash", Content: "head…tail", Spill: "/x/tool-results/bash-1.txt"}
	if err := s.AppendTurn(Turn{TS: time.Now(), User: "u", Messages: []llm.Message{
		{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{ID: "1", Name: "bash", Input: json.RawMessage(`{}`)}}}},
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockToolResult, ToolResult: tr}}},
	}}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	loaded := openFixture(t, cwd, s.ID)
	var got string
	for _, m := range loaded.History {
		for _, b := range m.Blocks {
			if b.ToolResult != nil {
				got = b.ToolResult.Spill
			}
		}
	}
	if got != tr.Spill {
		t.Fatalf("落盘路径应随会话往返: %q", got)
	}
}

func TestToolResultImagesRoundTrip(t *testing.T) {
	setup(t)
	cwd := t.TempDir()
	s := openFixture(t, cwd, "")
	imgs := []llm.Image{{MIMEType: "image/png", Data: []byte("png-bytes"), Path: "/tmp/eicode/images/1.png"}}
	if err := s.AppendTurn(Turn{TS: time.Now(), User: "u", Messages: []llm.Message{
		{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{ID: "1", Name: "codemode", Input: json.RawMessage(`{"code":"image(x)"}`)}}}},
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockToolResult, ToolResult: &llm.ToolResult{ToolID: "1", Name: "codemode", Content: "[image 1: image/png, saved to /tmp/eicode/images/1.png]", Images: imgs}}}},
	}}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	loaded := openFixture(t, cwd, s.ID)
	var got []llm.Image
	for _, m := range loaded.History {
		for _, b := range m.Blocks {
			if b.ToolResult != nil {
				got = b.ToolResult.Images
			}
		}
	}
	if len(got) != 1 || got[0].MIMEType != "image/png" || string(got[0].Data) != "png-bytes" || got[0].Path != imgs[0].Path {
		t.Fatalf("图片应随会话往返: %+v", got)
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"images":[{"mime":"image/png","data":"cG5nLWJ5dGVz","path":"/tmp/eicode/images/1.png"}]`) {
		t.Fatalf("会话文件应内联 base64: %s", raw)
	}
}
