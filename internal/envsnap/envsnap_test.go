package envsnap

import (
	"context"
	"os/exec"
	"strings"
	"testing"
)

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	full := append([]string{"-C", dir}, args...)
	if out, err := exec.Command("git", full...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func initRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	git(t, dir, "config", "user.email", "t@t")
	git(t, dir, "config", "user.name", "t")
	return dir
}

// 快照消息:Origin=env,<env> 块含 cwd 与平台。
func TestSnapshotMessage(t *testing.T) {
	s := Snapshot{Cwd: "/tmp/demo", OS: "darwin/arm64", Date: "2026-02-14 10:00"}
	m := s.Message()
	if m.Role != "user" || m.Origin != "env" {
		t.Fatalf("角色/来源不符: %s/%s", m.Role, m.Origin)
	}
	txt := m.Text()
	for _, want := range []string{"<env>", "Working directory: /tmp/demo", "Is directory a git repo: no", "darwin/arm64"} {
		if !strings.Contains(txt, want) {
			t.Fatalf("缺 %q:\n%s", want, txt)
		}
	}
}

func TestCanceledSnapshotLeavesGitUnknown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	snap := GatherContext(ctx, initRepo(t))
	if text := snap.Message().Text(); !snap.GitUnknown || !strings.Contains(text, "Git state: unknown") || strings.Contains(text, "git repo: no") {
		t.Fatalf("canceled probe asserted a Git status: %q", text)
	}
}

// git 探测:仓库识别、HEAD、脏计数。
func TestProbeGit(t *testing.T) {
	dir := initRepo(t)

	g := ProbeGit(dir)
	if !g.Repo {
		t.Fatal("应为 git 仓库")
	}
	if g.Head != "" {
		t.Fatalf("空仓库不应有 HEAD: %q", g.Head)
	}

	if err := exec.Command("sh", "-c", "cd "+dir+" && echo hi > a.txt && git add a.txt && git commit -qm init").Run(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	g = ProbeGit(dir)
	if g.Head == "" || g.Branch == "" {
		t.Fatalf("HEAD/分支缺失: %+v", g)
	}

	if err := exec.Command("sh", "-c", "cd "+dir+" && echo x >> a.txt && echo y > b.txt").Run(); err != nil {
		t.Fatal(err)
	}
	g2 := ProbeGit(dir)
	if g2.Dirty != 2 || g2.Same(g) {
		t.Fatalf("脏状态/变化检测不符: %+v vs %+v", g2, g)
	}
	if !g2.Same(ProbeGit(dir)) {
		t.Fatal("同状态两次探测应一致")
	}

	// 非 git 目录
	if ProbeGit(t.TempDir()).Repo {
		t.Fatal("临时目录不应是仓库")
	}
}
