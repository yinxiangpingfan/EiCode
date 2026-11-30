package store

import (
	"strings"
	"testing"

	"eicode/internal/llm"
)

// env 记录:写入、恢复、位于历史首条;turn 消息的 Origin 往返保留。
func TestEnvRecordRoundtrip(t *testing.T) {
	root := t.TempDir()
	rootOverride = root
	t.Cleanup(func() { rootOverride = "" })

	s1, err := Open(t.TempDir(), "fixture", "m")
	if err != nil {
		t.Fatal(err)
	}
	env := llm.Message{Role: llm.RoleUser, Origin: llm.OriginEnv,
		Blocks: []llm.Block{{Kind: llm.BlockText, Text: "<env>\nWorking directory: /demo\n</env>"}}}
	if err := s1.AppendEnv(env); err != nil {
		t.Fatal(err)
	}
	if err := s1.AppendTurn(Turn{Messages: []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "问题"}}},
		{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "回答"}}},
	}, Usage: llm.Usage{InputTokens: 10, CachedTokens: 4, CacheWriteTokens: 6}}); err != nil {
		t.Fatal(err)
	}
	if err := s1.AppendTurn(Turn{Messages: []llm.Message{
		{Role: llm.RoleUser, Origin: llm.OriginReminder, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "<system-reminder>x</system-reminder>"}}},
		{Role: llm.RoleAssistant, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "继续"}}},
	}}); err != nil {
		t.Fatal(err)
	}
	cwd := s1.Cwd
	s1.Close()

	s2, err := Open(cwd, "fixture", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if len(s2.History) != 5 {
		t.Fatalf("历史应 5 条: %d", len(s2.History))
	}
	if s2.History[0].Origin != llm.OriginEnv || !strings.Contains(s2.History[0].Text(), "Working directory: /demo") {
		t.Fatalf("env 快照应位于首位: %+v", s2.History[0])
	}
	if s2.History[3].Origin != llm.OriginReminder {
		t.Fatalf("reminder Origin 应往返保留: %+v", s2.History[3])
	}
	if s2.History[1].Origin != "" || s2.History[1].Text() != "问题" {
		t.Fatalf("真实用户输入应无 Origin: %+v", s2.History[1])
	}
}

func TestRecoveredEnvironmentSnapshotIsNotDuplicatedAtStartup(t *testing.T) {
	setup(t)
	cwd := t.TempDir()
	p := writeArchive(t, archiveDir(t, cwd), cwd, "empty-prefix", turnLine(t, toolCall("dangling")))
	s := openFixture(t, cwd, "")
	assertModelTexts(t, s)
	env := userText("recovered env")
	env.Origin = llm.OriginEnv
	if err := s.AppendEnv(env); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendTurn(Turn{User: "resumed"}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = openFixture(t, cwd, "")
	// The startup check sees the first raw message, which is still quarantined.
	if s.History[0].Origin == llm.OriginEnv {
		t.Fatal("recovery replaced a raw transcript message")
	}
	before := archiveText(t, p)
	if err := s.AppendEnv(env); err != nil {
		t.Fatal(err)
	}
	assertModelTexts(t, s, "recovered env", "resumed")
	if archiveText(t, p) != before {
		t.Fatal("startup appended an extra snapshot")
	}
}
