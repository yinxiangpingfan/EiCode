package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"eicode/internal/memory"
	"eicode/internal/perm"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func ctxTexts(src *contextSource) []string {
	var out []string
	for _, m := range src.Context() {
		out = append(out, m.Text())
	}
	return out
}

// 未信任:项目级 AGENTS.md 存在但不进入请求;用户级始终加载。
func TestContextSourceTrustGate(t *testing.T) {
	proj, user := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(proj, "AGENTS.md"), "project rules\n")
	writeFile(t, filepath.Join(user, "AGENTS.md"), "user rules\n")

	trusted := false
	src := &contextSource{projectKey: proj, userDir: user, trusted: func() bool { return trusted }}
	if !src.HasProjectInstructions() {
		t.Fatal("应报告项目级文件存在")
	}
	got := strings.Join(ctxTexts(src), "\n")
	if strings.Contains(got, "project rules") {
		t.Fatalf("未信任时项目指令不应进入请求:\n%s", got)
	}
	if !strings.Contains(got, "user rules") {
		t.Fatalf("用户级指令应始终加载:\n%s", got)
	}

	trusted = true
	got = strings.Join(ctxTexts(src), "\n")
	if !strings.Contains(got, "project rules") || !strings.Contains(got, "user rules") {
		t.Fatalf("信任后两级都应加载:\n%s", got)
	}
	if strings.Index(got, "project rules") > strings.Index(got, "user rules") {
		t.Fatalf("项目级应排在用户级之前:\n%s", got)
	}
}

// 没有任何指令文件时请求前缀为空,agent 行为与从前一致。
func TestContextSourceEmptyWhenNoFiles(t *testing.T) {
	src := &contextSource{projectKey: t.TempDir(), userDir: t.TempDir(), trusted: func() bool { return true }}
	if src.HasProjectInstructions() {
		t.Fatal("不应报告项目级文件")
	}
	if ms := src.Context(); len(ms) != 0 {
		t.Fatalf("应无前缀,got %+v", ms)
	}
}

// 引擎缺失时视为未信任:项目级不加载,用户级照常。
func TestContextSourceNilEngineIsUntrusted(t *testing.T) {
	proj, user := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(proj, "AGENTS.md"), "project rules\n")
	writeFile(t, filepath.Join(user, "AGENTS.md"), "user rules\n")
	src := &contextSource{projectKey: proj, userDir: user, engine: nil}
	got := strings.Join(ctxTexts(src), "\n")
	if strings.Contains(got, "project rules") || !strings.Contains(got, "user rules") {
		t.Fatalf("引擎缺失应按未信任处理:\n%s", got)
	}
}

// 用真实引擎:信任标记落盘后下一次 Context() 即包含项目指令。
func TestContextSourceEngineTrustFlips(t *testing.T) {
	proj, user := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(proj, "AGENTS.md"), "project rules\n")
	engine, err := perm.New(proj, perm.Paths{
		User:    filepath.Join(t.TempDir(), "permissions.yaml"),
		Project: filepath.Join(proj, ".eicode", "permissions.yaml"),
		Local:   filepath.Join(proj, ".eicode", "permissions.local.yaml"),
		Trust:   filepath.Join(t.TempDir(), "trusted"),
	})
	if err != nil {
		t.Fatal(err)
	}
	src := &contextSource{projectKey: proj, userDir: user, engine: engine}
	if strings.Contains(strings.Join(ctxTexts(src), "\n"), "project rules") {
		t.Fatal("未信任时不应加载")
	}
	if err := engine.Trust(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(ctxTexts(src), "\n"), "project rules") {
		t.Fatal("信任后应立即加载项目指令")
	}
}

func TestInstructionSnapshotRefreshesOnlyOnSessionOpen(t *testing.T) {
	project, user := t.TempDir(), t.TempDir()
	path := filepath.Join(user, "AGENTS.md")
	writeFile(t, path, "initial-user-rule")
	writeFile(t, filepath.Join(project, "AGENTS.md"), "project-rule")
	trusted := false
	src := &contextSource{projectKey: project, userDir: user, trusted: func() bool { return trusted }}
	src.NewSession()
	writeFile(t, path, "next-user-rule")
	trusted = true
	got := strings.Join(ctxTexts(src), "\n")
	if !strings.Contains(got, "initial-user-rule") || !strings.Contains(got, "project-rule") || strings.Contains(got, "next-user-rule") {
		t.Fatalf("trust should add just the project snapshot: %s", got)
	}
	src.NewSession()
	got = strings.Join(ctxTexts(src), "\n")
	if !strings.Contains(got, "next-user-rule") || strings.Contains(got, "initial-user-rule") {
		t.Fatalf("opening a session should reload the user snapshot: %s", got)
	}
}

func TestProjectMemoryTrustAppliesToClearAndTool(t *testing.T) {
	project, user := t.TempDir(), t.TempDir()
	ms := memory.New(user, project)
	notePath := filepath.Join(ms.Dir(memory.ScopeProject), "project-note.md")
	writeFile(t, notePath, string((memory.Note{Type: memory.TypeProject, Name: "project-note", Description: "fixture topic", Body: "project body"}).Render()))
	trusted := false
	src := &contextSource{projectKey: project, userDir: user, mem: ms, trusted: func() bool { return trusted }}
	tool := memory.NewTool(ms, src.canReadMemory)
	read := func(arg string) string {
		t.Helper()
		result, err := tool.Execute(context.Background(), []byte(arg))
		if err != nil {
			t.Fatal(err)
		}
		return result.Content
	}
	for _, scope := range []string{"project", "all"} {
		if _, err := src.MemoryClear(scope); err == nil {
			t.Fatalf("untrusted %s clear succeeded", scope)
		}
	}
	if _, err := os.Stat(notePath); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(ctxTexts(src), "\n"); strings.Contains(got, "project-note") {
		t.Fatalf("untrusted index exposed project note: %s", got)
	}
	for _, arg := range []string{`{"scope":"project","name":"project-note"}`, `{"name":"project-note"}`} {
		if strings.Contains(read(arg), "project body") {
			t.Fatal("untrusted note visible through the tool")
		}
	}
	trusted = true
	if got := strings.Join(ctxTexts(src), "\n"); !strings.Contains(got, "project-note") || strings.Contains(got, "project body") {
		t.Fatalf("trusted prefix should include only the index: %s", got)
	}
	if !strings.Contains(read(`{"scope":"project","name":"project-note"}`), "project body") {
		t.Fatal("trusted note was not readable")
	}
	writeFile(t, filepath.Join(ms.Dir(memory.ScopeProject), "late-note.md"), string((memory.Note{Type: memory.TypeProject, Name: "late-note", Description: "next topic", Body: "late body"}).Render()))
	if got := strings.Join(ctxTexts(src), "\n"); strings.Contains(got, "late-note") {
		t.Fatal("new note changed the active index snapshot")
	}
	if strings.Contains(read(`{"scope":"project","name":"late-note"}`), "late body") {
		t.Fatal("new note exposed outside active index")
	}
	if _, err := src.MemoryClear("project"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(ctxTexts(src), "\n"); strings.Contains(got, "project-note") {
		t.Fatal("cleared note remained in index snapshot")
	}
}
