// session_end_test.go 终止原因落盘与旧记录兼容。
package store

import (
	"bufio"
	"os"
	"strings"
	"testing"
	"time"

	"eicode/internal/llm"
	"eicode/internal/logx"
)

// TestTurnEndPersisted 终止原因写入 JSONL,旧记录缺字段可继续解析。
func TestTurnEndPersisted(t *testing.T) {
	dir := t.TempDir()
	rootOverride = dir
	logx.Init(dir, "off")
	defer func() { rootOverride = "" }()

	cwd := t.TempDir()
	s, err := Open(cwd, "anthropic", "claude")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AppendTurn(Turn{
		TS:   time.Now(),
		User: "取消的轮",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "取消的轮"}}},
			{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "半段"}}},
		},
		End: "canceled",
	}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// 文件里应带 end 字段
	f, err := os.Open(s.Archive())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var hasEnd bool
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if strings.Contains(sc.Text(), `"end":"canceled"`) {
			hasEnd = true
		}
	}
	if !hasEnd {
		t.Fatal("终止原因未落盘")
	}

	// 恢复:历史照常重建,旧记录无 end 也不报错
	s2, err := Open(cwd, "anthropic", "claude")
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if len(s2.History) != 2 || s2.History[1].Text() != "半段" {
		t.Fatalf("恢复历史: %+v", s2.History)
	}
	if err := s2.AppendTurn(Turn{TS: time.Now(), User: "旧式", Messages: []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "旧式"}}},
	}}); err != nil {
		t.Fatalf("无 End 的旧式 Turn 应兼容: %v", err)
	}
}
