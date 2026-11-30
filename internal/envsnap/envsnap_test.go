package envsnap

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

func TestProbeGitPreservesDetachedBranchName(t *testing.T) {
	dir := initRepo(t)
	git(t, dir, "checkout", "-qb", "(detached)")
	if state, known := ProbeGit(dir); !known || state.Branch != "(detached)" || state.Head != "" {
		t.Fatalf("unborn named branch: %+v, known=%v", state, known)
	}
	git(t, dir, "commit", "--allow-empty", "-qm", "named branch")
	onBranch, known := ProbeGit(dir)
	if !known || !onBranch.Repo || onBranch.Branch != "(detached)" || onBranch.Head == "" {
		t.Fatalf("attached named branch: %+v, known=%v", onBranch, known)
	}
	git(t, dir, "checkout", "--detach", "-q")
	if detached, known := ProbeGit(dir); !known || !detached.Repo || detached.Branch != "HEAD" || detached.Head != onBranch.Head {
		t.Fatalf("detached at the same commit: %+v, known=%v", detached, known)
	}
}

func TestProbeGitDoesNotTreatBrokenAncestorAsMissing(t *testing.T) {
	dir := initRepo(t)
	cwd := filepath.Join(dir, "nested")
	if err := os.Mkdir(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("broken HEAD\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if state, known := ProbeGit(cwd); known {
		t.Fatalf("unusable repository reported as a known state: %+v", state)
	}
}

func TestProbeGitAtMountBoundary(t *testing.T) {
	parent := t.TempDir() // The filesystem boundary excludes this directory.
	if err := os.Mkdir(filepath.Join(parent, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	parent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		t.Fatal(err)
	}
	mount := filepath.Join(parent, "mount")
	cwd := filepath.Join(mount, "nested")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	diagnostic := "fatal: not a git repository (or any parent up to mount point " + parent + ")\n" +
		"Stopping at filesystem boundary (GIT_DISCOVERY_ACROSS_FILESYSTEM not set).\n"
	if !knownOutsideWorktree(context.Background(), cwd, diagnostic) {
		t.Fatal("marker beyond the boundary affected discovery")
	}
	if err := os.Symlink("missing git metadata", filepath.Join(mount, ".git")); err != nil {
		t.Fatal(err)
	}
	if knownOutsideWorktree(context.Background(), cwd, diagnostic) {
		t.Fatal("unusable marker inside the searched filesystem was ignored")
	}
}

func TestProbeGitOnMountedNonRepo(t *testing.T) {
	t.Setenv("GIT_CEILING_DIRECTORIES", "")
	t.Setenv("GIT_DISCOVERY_ACROSS_FILESYSTEM", "false")
	for _, cwd := range []string{"/dev", "/dev/shm"} {
		_, err := runGitProbe(context.Background(), cwd, "status", "--porcelain=v2", "--branch")
		exit, ok := err.(*exec.ExitError)
		if !ok || !strings.Contains(string(exit.Stderr), "Stopping at filesystem boundary") {
			continue
		}
		if state, known := ProbeGit(cwd); !known || state.Repo {
			t.Fatalf("mounted non-repo %s: %+v, known=%v", cwd, state, known)
		}
		return
	}
	t.Skip("no Git discovery boundary in the system mount fixtures")
}

func TestProbeGitAtDiscoveryCeiling(t *testing.T) {
	parent := initRepo(t)
	cwd := filepath.Join(parent, "nested")
	if err := os.Mkdir(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CEILING_DIRECTORIES", parent)
	if state, known := ProbeGit(cwd); !known || state.Repo {
		t.Fatalf("marker at the excluded Git discovery ceiling: %+v, known=%v", state, known)
	}
}

func TestProbeGitAtDiscoveryCeilingWithCaseAlias(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("exercises macOS physical working-directory spelling")
	}
	root := t.TempDir()
	project := filepath.Join(root, "project")
	cwd := filepath.Join(project, "nested")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	git(t, project, "init", "-q")
	aliasedCwd := filepath.Join(root, "PROJECT", "nested")
	if _, err := os.Stat(aliasedCwd); os.IsNotExist(err) {
		t.Skip("requires a case-insensitive test filesystem")
	} else if err != nil {
		t.Fatal(err)
	}

	t.Run("physical ceiling excludes marker", func(t *testing.T) {
		t.Setenv("GIT_CEILING_DIRECTORIES", project)
		if state, known := ProbeGit(aliasedCwd); !known || state.Repo {
			t.Fatalf("cwd alias must not bypass the discovery ceiling: %+v, known=%v", state, known)
		}
	})
	t.Run("noncanonical ceiling does not hide broken metadata", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(project, ".git", "HEAD"), []byte("broken HEAD\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// An empty entry tells Git that the following path is already canonical.
		t.Setenv("GIT_CEILING_DIRECTORIES", string(os.PathListSeparator)+filepath.Join(root, "PROJECT"))
		if state, known := ProbeGit(cwd); known {
			t.Fatalf("ceiling alias must not exclude metadata Git inspected: %+v", state)
		}
	})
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
