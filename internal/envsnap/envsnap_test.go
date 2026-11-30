package envsnap

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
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

func TestFailedGitProbeIsUnknown(t *testing.T) {
	dir := initRepo(t)
	bin := t.TempDir()
	// Git uses exit 128 for both a non-worktree and other fatal errors.
	wrapper := "#!/bin/sh\nprintf '# branch.oid (initial)\\n# branch.head main\\n'\nprintf 'fatal: unable to read index\\n' >&2\nexit 128\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	snap := Gather(dir)
	if text := snap.Message().Text(); !snap.GitUnknown || !strings.Contains(text, "Git state: unknown") {
		t.Fatalf("failed probe supplied a status: %s", text)
	}
}

// git 探测:仓库识别、HEAD、脏计数。
func TestProbeGit(t *testing.T) {
	dir := initRepo(t)

	g, known := ProbeGit(dir)
	if !known || !g.Repo || g.Branch == "" {
		t.Fatal("应为 git 仓库")
	}
	if g.Head != "" {
		t.Fatalf("空仓库不应有 HEAD: %q", g.Head)
	}

	if err := exec.Command("sh", "-c", "cd "+dir+" && echo hi > a.txt && git add a.txt && git commit -qm init").Run(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	g, known = ProbeGit(dir)
	if !known || g.Head == "" || g.Branch == "" {
		t.Fatalf("HEAD/分支缺失: %+v", g)
	}

	if err := exec.Command("sh", "-c", "cd "+dir+" && echo x >> a.txt && echo y > b.txt").Run(); err != nil {
		t.Fatal(err)
	}
	g2, known := ProbeGit(dir)
	if !known || g2.Dirty != 2 || g2 == g {
		t.Fatalf("脏状态/变化检测不符: %+v vs %+v", g2, g)
	}
	if g3, known := ProbeGit(dir); !known || g3 != g2 {
		t.Fatal("同状态两次探测应一致")
	}

	if nonRepo, known := ProbeGit(t.TempDir()); !known || nonRepo.Repo {
		t.Fatal("临时目录应明确识别为非仓库")
	}
	git(t, dir, "checkout", "--detach", "-q")
	if detached, known := ProbeGit(dir); !known || detached.Branch != "HEAD" || detached.Head != g.Head {
		t.Fatalf("分离 HEAD 探测不符: %+v", detached)
	}
}
