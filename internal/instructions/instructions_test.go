package instructions

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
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

func TestLoadProjectRequiresTrust(t *testing.T) {
	proj, user := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(proj, FileName), "project rule\n")
	writeFile(t, filepath.Join(user, FileName), "user rule\n")

	b := LoadDirs(proj, user, false)
	if !b.HasProjectFile() {
		t.Fatal("应记录项目级文件存在")
	}
	if b.Project != nil {
		t.Fatalf("未信任时不应加载项目级: %+v", b.Project)
	}
	if b.User == nil || len(b.User.Lines) != 1 {
		t.Fatalf("用户级应始终加载: %+v", b.User)
	}

	b = LoadDirs(proj, user, true)
	if b.Project == nil || len(b.Project.Lines) != 1 {
		t.Fatalf("信任后应加载项目级: %+v", b.Project)
	}
}

func TestRenderOrdersProjectBeforeUser(t *testing.T) {
	proj, user := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(proj, FileName), "project rule\n")
	writeFile(t, filepath.Join(user, FileName), "user rule\n")

	out := LoadDirs(proj, user, true).Render()
	pi, ui := strings.Index(out, "project rule"), strings.Index(out, "user rule")
	if pi < 0 || ui < 0 || pi > ui {
		t.Fatalf("项目级应排在用户级之前:\n%s", out)
	}
	if !strings.Contains(out, `source="project" priority=1`) {
		t.Fatalf("项目级应标 priority=1:\n%s", out)
	}
}

func TestIncludeExpandsAndReportsProblems(t *testing.T) {
	proj := t.TempDir()
	writeFile(t, filepath.Join(proj, FileName), "top\n@docs/style.md\n@/etc/passwd\n@https://x.example/a.md\n@../outside.md\n@missing.md\nend\n")
	writeFile(t, filepath.Join(proj, "docs", "style.md"), "style rule\n")

	b := LoadDirs(proj, "", true)
	var texts []string
	for _, l := range b.Project.Lines {
		texts = append(texts, l.Text)
	}
	joined := strings.Join(texts, "\n")
	for _, want := range []string{"top", "style rule", "end"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("应包含 %q:\n%s", want, joined)
		}
	}
	wantProblems := map[string]string{
		"/etc/passwd":            "绝对路径",
		"https://x.example/a.md": "URL",
		"../outside.md":          "允许目录",
		"missing.md":             "不可读",
	}
	if len(b.Problems) != len(wantProblems) {
		t.Fatalf("问题数 = %d, 期望 %d: %+v", len(b.Problems), len(wantProblems), b.Problems)
	}
	for _, p := range b.Problems {
		want, ok := wantProblems[p.Ref]
		if !ok {
			t.Fatalf("意外的问题: %+v", p)
		}
		if !strings.Contains(p.Reason, want) {
			t.Fatalf("@%s 原因 = %q, 应包含 %q", p.Ref, p.Reason, want)
		}
		delete(wantProblems, p.Ref)
	}
}

func TestIncludeDepthLimitAndCycle(t *testing.T) {
	proj := t.TempDir()
	// a → b → c → d → e → f:第 5 次跳转应被拒绝;同时 a 自引用构成环。
	writeFile(t, filepath.Join(proj, FileName), "@a.md\n")
	writeFile(t, filepath.Join(proj, "a.md"), "@b.md\n@a.md\n")
	writeFile(t, filepath.Join(proj, "b.md"), "@c.md\n")
	writeFile(t, filepath.Join(proj, "c.md"), "@d.md\n")
	writeFile(t, filepath.Join(proj, "d.md"), "@e.md\n")
	writeFile(t, filepath.Join(proj, "e.md"), "deep\n")

	b := LoadDirs(proj, "", true)
	if len(b.Problems) != 1 || !strings.Contains(b.Problems[0].Reason, "嵌套超过") {
		t.Fatalf("应恰好报告一次深度超限(环应静默跳过): %+v", b.Problems)
	}
	var texts []string
	for _, l := range b.Project.Lines {
		texts = append(texts, l.Text)
	}
	// a,b,c,d 被展开(depth 0..3),e 在 depth 4 被拒。
	if strings.Contains(strings.Join(texts, "\n"), "deep") {
		t.Fatalf("超过深度的引用不应展开: %v", texts)
	}
}

func TestSymlinkEscapeRejected(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("符号链接在 Windows 需要特权")
	}
	proj, outside := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(outside, "secret.md"), "secret\n")
	if err := os.Symlink(filepath.Join(outside, "secret.md"), filepath.Join(proj, "link.md")); err != nil {
		t.Skip("无法创建符号链接:", err)
	}
	writeFile(t, filepath.Join(proj, FileName), "@link.md\n")

	b := LoadDirs(proj, "", true)
	if len(b.Problems) != 1 || !strings.Contains(b.Problems[0].Reason, "符号链接") {
		t.Fatalf("越界符号链接应被拒绝: %+v", b.Problems)
	}
	if b.Project != nil {
		for _, l := range b.Project.Lines {
			if strings.Contains(l.Text, "secret") {
				t.Fatal("不应读到越界内容")
			}
		}
	}
}

func TestBudgetTruncatesUserBeforeProject(t *testing.T) {
	proj, user := t.TempDir(), t.TempDir()
	big := strings.Repeat("x", 200) + "\n"
	var projBody, userBody strings.Builder
	for i := 0; i < 100; i++ { // 项目级约 20KB
		projBody.WriteString(big)
	}
	for i := 0; i < 200; i++ { // 用户级约 40KB
		userBody.WriteString(big)
	}
	writeFile(t, filepath.Join(proj, FileName), projBody.String())
	writeFile(t, filepath.Join(user, FileName), userBody.String())

	b := LoadDirs(proj, user, true)
	if !b.Truncated {
		t.Fatal("合计超限应标记截断")
	}
	if got := sourceBytes(b.Project); got != 100*201 {
		t.Fatalf("项目级应完整保留,got %d", got)
	}
	if got := sourceBytes(b.Project) + sourceBytes(b.User); got > MaxBytes {
		t.Fatalf("截断后应不超预算,got %d", got)
	}
	if !strings.Contains(b.Render(), "instructions_truncated") {
		t.Fatal("渲染应提示截断")
	}
}

func TestInstructionEntryCannotEscapeRoot(t *testing.T) {
	proj, outside := t.TempDir(), t.TempDir()
	target := filepath.Join(outside, "outside.md")
	writeFile(t, target, "outside-fixture")
	if err := os.Symlink(target, filepath.Join(proj, FileName)); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	bundle := LoadDirs(proj, "", true)
	if strings.Contains(bundle.Render(), "outside-fixture") || len(bundle.Problems) == 0 {
		t.Fatal("escaped entry should be ignored and reported")
	}
}

func TestEmptyWhenNoFiles(t *testing.T) {
	b := LoadDirs(t.TempDir(), t.TempDir(), true)
	if !b.IsEmpty() || b.Render() != "" || b.HasProjectFile() {
		t.Fatal("无文件时应为空")
	}
}
