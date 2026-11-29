package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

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
