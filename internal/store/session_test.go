package store

import (
	"encoding/json"
	"io"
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
	cwd := "/Users/x/work/demo"

	s1, err := Open(cwd, "anthropic", "claude-sonnet-4")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s1.Close()
	if s1.file == nil {
		t.Fatal("应有文件句柄")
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
	if len(s1.History) != 2 {
		t.Fatalf("历史应有 2 条: %d", len(s1.History))
	}

	// 重新打开:应恢复同一会话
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

	// 文件落在按项目分组的目录
	wantDir := filepath.Join(root, "projects", "-Users-x-work-demo")
	ents, _ := os.ReadDir(wantDir)
	if len(ents) != 1 || !strings.HasPrefix(ents[0].Name(), "session-") {
		t.Fatalf("会话文件应按项目分组: %v", ents)
	}
}

func TestPerProjectIsolation(t *testing.T) {
	setup(t)
	a, _ := Open("/p/alpha", "openai", "gpt-4o")
	b, _ := Open("/p/beta", "openai", "gpt-4o")
	defer a.Close()
	defer b.Close()
	a.AppendTurn(Turn{TS: time.Now(), User: "A 项目问题",
		Blocks: []llm.Block{{Kind: llm.BlockText, Text: "A 回答"}}})

	b2, _ := Open("/p/beta", "openai", "gpt-4o")
	defer b2.Close()
	if len(b2.History) != 0 {
		t.Fatalf("B 项目不应看到 A 项目历史: %d", len(b2.History))
	}
}

func TestNewFile(t *testing.T) {
	setup(t)
	s, _ := Open("/p/x", "anthropic", "m")
	defer s.Close()
	s.AppendTurn(Turn{TS: time.Now(), User: "q",
		Blocks: []llm.Block{{Kind: llm.BlockText, Text: "a"}}})
	oldID := s.ID
	if err := s.NewFile(); err != nil {
		t.Fatalf("NewFile: %v", err)
	}
	if s.ID == oldID || len(s.History) != 0 {
		t.Fatalf("新会话应换 id 清历史: %s %d", s.ID, len(s.History))
	}
}

func TestEncodeCwd(t *testing.T) {
	if got := encodeCwd("/Users/x/work/foo"); got != "-Users-x-work-foo" {
		t.Errorf("encodeCwd: %s", got)
	}
}

func TestCorruptFallsBackToNew(t *testing.T) {
	root := setup(t)
	cwd := "/p/bad"
	dir := filepath.Join(root, "projects", encodeCwd(cwd))
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "session-20250101-000000-abc.jsonl"),
		[]byte("not-json\n"), 0o600)

	s, err := Open(cwd, "anthropic", "m")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	if len(s.History) != 0 || s.file == nil {
		t.Fatalf("损坏会话应回退新会话: %d", len(s.History))
	}
	if s.ID == "abc" {
		t.Fatalf("不应复用损坏会话 id")
	}
}

// TestTurnMessagesRoundTrip 工具轮落盘与恢复:tool_use/tool_result/签名思考块往返。
func TestTurnMessagesRoundTrip(t *testing.T) {
	dir := t.TempDir()
	rootOverride = dir
	logx.Init(dir, "off")
	defer func() { rootOverride = "" }()

	s, err := Open("/proj/x", "anthropic", "claude")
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
	s2, err := Open("/proj/x", "anthropic", "claude")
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
	projDir := filepath.Join(dir, "projects", encodeCwd("/proj/legacy"))
	os.MkdirAll(projDir, 0o755)
	f, _ := os.Create(filepath.Join(projDir, "session-20250101-000000-abc123.jsonl"))
	io.WriteString(f, `{"type":"meta","id":"abc123","started_at":"2025-01-01T00:00:00Z","cwd":"/proj/legacy","provider":"anthropic","model":"claude","version":"0.1.0"}`+"\n")
	io.WriteString(f, `{"type":"turn","ts":"2025-01-01T00:00:01Z","user":"旧问题","blocks":[{"kind":"thinking","text":"旧思考"},{"kind":"text","text":"旧回答"}],"usage":{"input_tokens":1,"output_tokens":2,"cached_tokens":0,"elapsed_ms":10}}`+"\n")
	f.Close()

	s, err := Open("/proj/legacy", "anthropic", "claude")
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
	s2, _ := Open("/proj/legacy", "anthropic", "claude")
	defer s2.Close()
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
	dir := t.TempDir()
	s, err := create(dir, dir, "p", "m")
	if err != nil {
		t.Fatal(err)
	}
	tr := &llm.ToolResult{ToolID: "1", Name: "bash", Content: "head…tail", Spill: "/x/tool-results/bash-1.txt"}
	if err := s.AppendTurn(Turn{TS: time.Now(), User: "u", Messages: []llm.Message{
		{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{ID: "1", Name: "bash", Input: json.RawMessage(`{}`)}}}},
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockToolResult, ToolResult: tr}}},
	}}); err != nil {
		t.Fatal(err)
	}
	loaded := loadLatest(dir, dir, "p", "m")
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
	dir := t.TempDir()
	s, err := create(dir, dir, "p", "m")
	if err != nil {
		t.Fatal(err)
	}
	imgs := []llm.Image{{MIMEType: "image/png", Data: []byte("png-bytes"), Path: "/tmp/eicode/images/1.png"}}
	if err := s.AppendTurn(Turn{TS: time.Now(), User: "u", Messages: []llm.Message{
		{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{ID: "1", Name: "codemode", Input: json.RawMessage(`{"code":"image(x)"}`)}}}},
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockToolResult, ToolResult: &llm.ToolResult{ToolID: "1", Name: "codemode", Content: "[image 1: image/png, saved to /tmp/eicode/images/1.png]", Images: imgs}}}},
	}}); err != nil {
		t.Fatal(err)
	}
	loaded := loadLatest(dir, dir, "p", "m")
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
