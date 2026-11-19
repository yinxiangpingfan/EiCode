package store

import (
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
