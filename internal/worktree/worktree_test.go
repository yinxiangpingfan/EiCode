package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func initTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "-b", "main")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "user.name", "Test User")
	writeFile(t, filepath.Join(dir, "README.md"), "hello\n", 0o644)
	runGit(t, dir, "add", "README.md")
	runGit(t, dir, "commit", "-m", "init")
	return canonicalPath(dir)
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func writeFile(t *testing.T, path, content string, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), perm); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestValidateNameAndManagedPath(t *testing.T) {
	valid := []string{"a", "feat-a", "v1.2_3", strings.Repeat("a", 64)}
	for _, name := range valid {
		if err := ValidateName(name); err != nil {
			t.Errorf("ValidateName(%q) unexpected err: %v", name, err)
		}
	}
	invalid := []string{
		"", ".", "..", ".meta", "-rf", "_lead", ".lead",
		"../a", "a/b", `a\b`, "/tmp/x", "a..b",
		"bad\nname", "bad\x00name", strings.Repeat("a", 65),
	}
	for _, name := range invalid {
		if err := ValidateName(name); !errors.Is(err, ErrInvalidName) {
			t.Errorf("ValidateName(%q) = %v, want ErrInvalidName", name, err)
		}
	}

	// 验证 .eicode/worktrees 被符号链接指向仓库外部时被拒绝
	repo := t.TempDir()
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".eicode"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, ".eicode", "worktrees")); err != nil {
		t.Fatal(err)
	}
	if _, err := ManagedPath(repo, "feat-escape"); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("ManagedPath with external symlink = %v, want ErrInvalidName", err)
	}
}

func TestLoadConfigTwoLayerAndFailClosed(t *testing.T) {
	dir := t.TempDir()
	userCfg := filepath.Join(dir, "user.yaml")
	projCfg := filepath.Join(dir, "project.yaml")

	// 文件不存在时返回默认值
	cfg, warns := LoadConfig(userCfg, projCfg, false)
	if cfg.StaleDays != DefaultStaleDays || len(warns) != 0 {
		t.Fatalf("default config = %+v, warns=%v", cfg, warns)
	}

	writeFile(t, userCfg, `
copy:
  - .env
  - .env.local
symlink:
  - node_modules
post_create:
  - cmd: "echo user"
    timeout: 15s
cleanup:
  stale_days: 10
`, 0o644)
	writeFile(t, projCfg, `
copy:
  - .env
  - config/local.yaml
symlink:
  - node_modules
  - .venv
post_create:
  - cmd: "echo proj"
    timeout: 30
cleanup:
  stale_days: 0
`, 0o644)

	// 未信任项目：跳过项目级 post_create 并提示，但保留 copy/symlink/stale_days
	cfg, warns = LoadConfig(userCfg, projCfg, false)
	if cfg.StaleDays != 0 {
		t.Fatalf("StaleDays = %d, want 0", cfg.StaleDays)
	}
	if strings.Join(cfg.Copy, ",") != ".env,.env.local,config/local.yaml" {
		t.Fatalf("Copy = %v", cfg.Copy)
	}
	if strings.Join(cfg.Symlink, ",") != "node_modules,.venv" {
		t.Fatalf("Symlink = %v", cfg.Symlink)
	}
	if len(cfg.PostCreate) != 1 || cfg.PostCreate[0].Cmd != "echo user" || cfg.PostCreate[0].Timeout != 15*time.Second {
		t.Fatalf("untrusted PostCreate = %+v", cfg.PostCreate)
	}
	if len(warns) != 1 || !strings.Contains(warns[0], "/trust") {
		t.Fatalf("untrusted warns = %v", warns)
	}

	// 已信任项目：两层 post_create 均保留
	cfg, warns = LoadConfig(userCfg, projCfg, true)
	if len(warns) != 0 {
		t.Fatalf("trusted warns = %v", warns)
	}
	if len(cfg.PostCreate) != 2 || cfg.PostCreate[1].Cmd != "echo proj" || cfg.PostCreate[1].Timeout != 30*time.Second {
		t.Fatalf("trusted PostCreate = %+v", cfg.PostCreate)
	}

	// 失败闭环：项目级配置出错（未知字段 / 越界路径 / .git）时仅跳过项目层，保留用户层
	badCases := []string{
		"unknown_field: 1\n",
		"copy:\n  - ../secret\n",
		"copy:\n  - .git/config\n",
		"symlink:\n  - .eicode/worktrees\n",
		"cleanup:\n  stale_days: -1\n",
		"post_create:\n  - cmd: echo hi\n    timeout: 9999s\n",
	}
	for _, body := range badCases {
		writeFile(t, projCfg, body, 0o644)
		cfg, warns = LoadConfig(userCfg, projCfg, true)
		if len(warns) == 0 {
			t.Errorf("expected warning for bad config:\n%s", body)
		}
		if cfg.StaleDays != 10 || len(cfg.Copy) != 2 {
			t.Errorf("valid user layer should be preserved for bad proj config:\n%s got=%+v", body, cfg)
		}
	}
}

func TestEnsureInfoExcludeIdempotent(t *testing.T) {
	commonDir := t.TempDir()
	excludePath := filepath.Join(commonDir, "info", "exclude")
	writeFile(t, excludePath, "# no trailing newline", 0o644)

	if err := EnsureInfoExclude(commonDir); err != nil {
		t.Fatalf("EnsureInfoExclude #1: %v", err)
	}
	if err := EnsureInfoExclude(commonDir); err != nil {
		t.Fatalf("EnsureInfoExclude #2: %v", err)
	}
	data, err := os.ReadFile(excludePath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if strings.Count(text, ".eicode/worktrees/") != 1 {
		t.Fatalf("expected exactly one exclude entry, got:\n%s", text)
	}
	if !strings.Contains(text, "# no trailing newline\n.eicode/worktrees/\n") {
		t.Fatalf("unexpected exclude format:\n%q", text)
	}
}

func TestManagerNonGitRepo(t *testing.T) {
	nonGit := t.TempDir()
	if _, err := NewManager(context.Background(), nonGit, "", nil); !errors.Is(err, ErrNotGitRepo) {
		t.Fatalf("NewManager(nonGit) = %v, want ErrNotGitRepo", err)
	}
}

func TestManagerEnterExitReuseAndZeroPollution(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr, err := NewManager(ctx, repo, "", func() bool { return false })
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// 1. 自动命名进入
	res, err := mgr.Enter(ctx, "", "cli")
	if err != nil {
		t.Fatalf("Enter(auto): %v", err)
	}
	if res.Reused || !strings.HasPrefix(res.Active.Name, "wt-") {
		t.Fatalf("unexpected auto enter result: %+v", res)
	}
	if res.Active.Branch != BranchName(res.Active.Name) {
		t.Fatalf("branch = %q", res.Active.Branch)
	}
	// 验证零污染：不改 .gitignore，且主仓库 git status 干净
	if _, err := os.Stat(filepath.Join(repo, ".gitignore")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf(".gitignore should not be created")
	}
	if st := runGit(t, repo, "status", "--porcelain"); st != "" {
		t.Fatalf("main repo should be clean, got: %q", st)
	}
	// 禁止嵌套
	if _, err := mgr.Enter(ctx, "nested", "cli"); !errors.Is(err, ErrNestedWorktree) {
		t.Fatalf("nested Enter = %v, want ErrNestedWorktree", err)
	}
	// 干净退出并彻底删除
	exitRes, err := mgr.Exit(ctx, CleanupRemoved, false)
	if err != nil {
		t.Fatalf("Exit(removed): %v", err)
	}
	if exitRes.Cleanup != CleanupRemoved || mgr.Active() != nil {
		t.Fatalf("unexpected exit result: %+v active=%+v", exitRes, mgr.Active())
	}
	if _, err := os.Stat(res.Active.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree dir should be removed")
	}
	if branchExists(ctx, repo, res.Active.Branch) {
		t.Fatalf("branch %s should be deleted", res.Active.Branch)
	}

	// 2. 具名进入 → 修改文件 → keep 退出 → 复用进入 → branch_kept 退出 → 复用已有分支重新进入
	res, err = mgr.Enter(ctx, "feat-auth", "slash")
	if err != nil {
		t.Fatalf("Enter(feat-auth): %v", err)
	}
	writeFile(t, filepath.Join(res.Active.Path, "draft.txt"), "wip\n", 0o644)
	st, err := mgr.InspectActive(ctx)
	if err != nil || !st.Dirty || st.UntrackedFiles != 1 || st.Ahead != 0 {
		t.Fatalf("InspectActive = %+v, err=%v", st, err)
	}
	if _, err := mgr.Exit(ctx, CleanupKept, false); err != nil {
		t.Fatalf("Exit(kept): %v", err)
	}
	// 再次进入应复用已有目录
	reused, err := mgr.Enter(ctx, "feat-auth", "slash")
	if err != nil || !reused.Reused {
		t.Fatalf("reused Enter = %+v, err=%v", reused, err)
	}
	// 提交一个新 commit，验证 Ahead == 1
	runGit(t, reused.Active.Path, "add", "draft.txt")
	runGit(t, reused.Active.Path, "commit", "-m", "wip commit")
	st, err = mgr.InspectActive(ctx)
	if err != nil || st.Dirty || st.Ahead != 1 {
		t.Fatalf("InspectActive after commit = %+v, err=%v", st, err)
	}
	// 仅删目录保留分支
	if _, err := mgr.Exit(ctx, CleanupBranchKept, false); err != nil {
		t.Fatalf("Exit(branch_kept): %v", err)
	}
	if _, err := os.Stat(reused.Active.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dir should be removed on branch_kept")
	}
	if !branchExists(ctx, repo, "eicode/feat-auth") {
		t.Fatalf("branch eicode/feat-auth should be kept")
	}
	// 再次以同名进入应复用尚未检出的 eicode/feat-auth 分支（包含 draft.txt）
	recreate, err := mgr.Enter(ctx, "feat-auth", "slash")
	if err != nil {
		t.Fatalf("Enter reusing branch: %v", err)
	}
	if _, err := os.Stat(filepath.Join(recreate.Active.Path, "draft.txt")); err != nil {
		t.Fatalf("expected draft.txt from reused branch: %v", err)
	}
	// List 应能看到活跃项
	items, err := mgr.List(ctx)
	if err != nil || len(items) != 1 || !items[0].Active || items[0].Name != "feat-auth" {
		t.Fatalf("List = %+v, err=%v", items, err)
	}
	if _, err := mgr.Exit(ctx, CleanupRemoved, true); err != nil {
		t.Fatalf("Exit(removed, force): %v", err)
	}
}

func TestManagerInitWorkspaceAndRelativeGitHooks(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)

	// 准备主仓库本地文件与目录
	writeFile(t, filepath.Join(repo, ".env"), "SECRET=1\n", 0o600)
	writeFile(t, filepath.Join(repo, "localdir", "a.txt"), "alpha\n", 0o644)
	writeFile(t, filepath.Join(repo, "cache", "item.bin"), "bin\n", 0o644)
	// 构造指向仓库外部的符号链接，应被拒绝复制
	outsideFile := filepath.Join(t.TempDir(), "outside.txt")
	writeFile(t, outsideFile, "nope\n", 0o644)
	if err := os.Symlink(outsideFile, filepath.Join(repo, "badlink.txt")); err != nil {
		t.Fatal(err)
	}
	// 相对路径 core.hooksPath（未追踪目录）
	writeFile(t, filepath.Join(repo, ".myhooks", "pre-commit"), "#!/bin/sh\nexit 0\n", 0o755)
	runGit(t, repo, "config", "core.hooksPath", ".myhooks")

	// 项目 worktree.yaml
	writeFile(t, filepath.Join(repo, ".eicode", "worktree.yaml"), `
copy:
  - .env
  - localdir
  - README.md
  - missing.env
  - badlink.txt
symlink:
  - cache
  - missing-cache
post_create:
  - cmd: 'printf "%s|%s|%s" "$EICODE_WORKTREE_NAME" "$EICODE_WORKTREE_PATH" "$EICODE_MAIN_REPO" > .post_out'
    timeout: 10s
`, 0o644)

	// 1. 未信任时：copy/symlink 生效，项目 post_create 被跳过
	mgrUntrusted, err := NewManager(ctx, repo, "", func() bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	res1, err := mgrUntrusted.Enter(ctx, "untrusted-wt", "cli")
	if err != nil {
		t.Fatalf("Enter untrusted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(res1.Active.Path, ".post_out")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("project post_create should not run when untrusted")
	}
	envData, err := os.ReadFile(filepath.Join(res1.Active.Path, ".env"))
	if err != nil || string(envData) != "SECRET=1\n" {
		t.Fatalf("copied .env = %q, err=%v", string(envData), err)
	}
	if info, err := os.Lstat(filepath.Join(res1.Active.Path, "cache")); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("cache should be symlink, err=%v", err)
	}
	if _, err := os.Lstat(filepath.Join(res1.Active.Path, "badlink.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("external symlink should not be copied")
	}
	// 检查 worktree 级别的 core.hooksPath 指向主仓库绝对路径
	gotHooks := runGit(t, res1.Active.Path, "config", "--get", "core.hooksPath")
	wantHooks := canonicalPath(filepath.Join(repo, ".myhooks"))
	if gotHooks != wantHooks {
		t.Fatalf("worktree core.hooksPath = %q, want %q", gotHooks, wantHooks)
	}
	if _, err := mgrUntrusted.Exit(ctx, CleanupRemoved, true); err != nil {
		t.Fatal(err)
	}

	// 2. 已信任时：项目 post_create 执行并拿到环境变量
	mgrTrusted, err := NewManager(ctx, repo, "", func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	res2, err := mgrTrusted.Enter(ctx, "trusted-wt", "cli")
	if err != nil {
		t.Fatalf("Enter trusted: %v", err)
	}
	outData, err := os.ReadFile(filepath.Join(res2.Active.Path, ".post_out"))
	if err != nil {
		t.Fatalf("read .post_out: %v", err)
	}
	wantOut := "trusted-wt|" + res2.Active.Path + "|" + repo
	if string(outData) != wantOut {
		t.Fatalf(".post_out = %q, want %q", string(outData), wantOut)
	}
	if _, err := mgrTrusted.Exit(ctx, CleanupRemoved, true); err != nil {
		t.Fatal(err)
	}
}

func TestManagerStartedInExternalWorktree(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	extDir := filepath.Join(t.TempDir(), "ext-wt")
	runGit(t, repo, "worktree", "add", "-b", "ext-branch", extDir)

	mgr, err := NewManager(ctx, extDir, "", nil)
	if err != nil {
		t.Fatalf("NewManager(extDir): %v", err)
	}
	if !mgr.StartedInWorktree() {
		t.Fatalf("expected StartedInWorktree() == true")
	}
	if mgr.MainRoot() != repo {
		t.Fatalf("MainRoot() = %q, want %q", mgr.MainRoot(), repo)
	}
	if _, err := mgr.Enter(ctx, "nested", "cli"); !errors.Is(err, ErrNestedWorktree) {
		t.Fatalf("Enter in external worktree = %v, want ErrNestedWorktree", err)
	}
}

func TestManagerRestoreTripleVerificationAndLocking(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr1, err := NewManager(ctx, repo, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	mgr2, err := NewManager(ctx, repo, "", nil)
	if err != nil {
		t.Fatal(err)
	}

	// 1. 不存在
	if _, err := mgr1.Restore(ctx, "ghost", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Restore(ghost) = %v, want ErrNotFound", err)
	}

	// 2. 仅普通目录、未登记在 git worktree list
	fakeDir := filepath.Join(WorktreesRoot(repo), "fake-dir")
	if err := os.MkdirAll(fakeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr1.Restore(ctx, "fake-dir", fakeDir); err == nil {
		t.Fatalf("Restore(unregistered plain dir) should fail")
	}

	// 3. 合法创建并保留后校验 recordedPath、锁互斥、恢复成功
	entered, err := mgr1.Enter(ctx, "keep-me", "cli")
	if err != nil {
		t.Fatal(err)
	}
	// mgr1 仍持锁时，mgr2 尝试 Restore / Remove 均返回 ErrLocked
	if _, err := mgr2.Restore(ctx, "keep-me", entered.Active.Path); !errors.Is(err, ErrLocked) {
		t.Fatalf("Restore while locked = %v, want ErrLocked", err)
	}
	if err := mgr2.Remove(ctx, "keep-me", CleanupRemoved, true); !errors.Is(err, ErrLocked) {
		t.Fatalf("Remove while locked = %v, want ErrLocked", err)
	}
	// 释放锁（静默保留）
	mgr1.ReleaseActive()

	// 错误 recordedPath 被拒
	if _, err := mgr2.Restore(ctx, "keep-me", "/tmp/evil-path"); err == nil {
		t.Fatalf("Restore with mismatched recordedPath should fail")
	}
	// 正确路径恢复成功
	restored, err := mgr2.Restore(ctx, "keep-me", entered.Active.Path)
	if err != nil || !restored.Reused || restored.Active.Name != "keep-me" {
		t.Fatalf("Restore valid = %+v, err=%v", restored, err)
	}
	// 幂等 Restore 同一个活跃 worktree
	same, err := mgr2.Restore(ctx, "keep-me", entered.Active.Path)
	if err != nil || same.Active.Name != "keep-me" {
		t.Fatalf("idempotent Restore = %+v, err=%v", same, err)
	}
	// 活跃时 Remove 拒绝
	if err := mgr2.Remove(ctx, "keep-me", CleanupRemoved, true); err == nil {
		t.Fatalf("Remove active worktree should fail")
	}
	mgr2.ReleaseActive()
	// 空闲时 Remove 成功
	if err := mgr2.Remove(ctx, "keep-me", CleanupRemoved, false); err != nil {
		t.Fatalf("Remove idle worktree: %v", err)
	}
}

func TestManagerPruneFourHardConditions(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	baseNow := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)

	mgr, err := NewManager(ctx, repo, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	mgr.now = func() time.Time { return baseNow }

	createAndKeep := func(name string, ageDays int, setup func(wtPath string)) string {
		t.Helper()
		res, err := mgr.Enter(ctx, name, "cli")
		if err != nil {
			t.Fatalf("Enter(%s): %v", name, err)
		}
		if setup != nil {
			setup(res.Active.Path)
		}
		if _, err := mgr.Exit(ctx, CleanupKept, false); err != nil {
			t.Fatalf("Exit(%s): %v", name, err)
		}
		meta, err := readMetadata(repo, name)
		if err != nil {
			t.Fatalf("readMetadata(%s): %v", name, err)
		}
		meta.LastActiveAt = baseNow.Add(-time.Duration(ageDays) * 24 * time.Hour)
		if err := writeMetadata(repo, meta); err != nil {
			t.Fatalf("writeMetadata(%s): %v", name, err)
		}
		return res.Active.Path
	}

	// 1. 未超期（2 天）
	createAndKeep("wt-fresh", 2, nil)
	// 2. 超期但被另一进程持锁（10 天）
	createAndKeep("wt-locked", 10, nil)
	otherLock, err := tryAcquireLock(repo, "wt-locked")
	if err != nil {
		t.Fatalf("acquire other lock: %v", err)
	}
	defer otherLock.Release()
	// 3. 超期但有未追踪文件（脏）
	createAndKeep("wt-dirty", 10, func(wtPath string) {
		writeFile(t, filepath.Join(wtPath, "untracked.txt"), "dirty\n", 0o644)
	})
	// 4. 超期但领先 1 个提交
	createAndKeep("wt-ahead", 10, func(wtPath string) {
		writeFile(t, filepath.Join(wtPath, "committed.txt"), "new\n", 0o644)
		runGit(t, wtPath, "add", "committed.txt")
		runGit(t, wtPath, "commit", "-m", "ahead commit")
	})
	// 5. 超期 + 无锁 + 干净 + 0 新提交 → 必须被清理
	staleCleanPath := createAndKeep("wt-stale-clean", 10, nil)
	// 6. 超期 + 目录已被外部删除 → 仅清理失效元数据，分支保留
	missingPath := createAndKeep("wt-missing", 10, nil)
	if err := os.RemoveAll(missingPath); err != nil {
		t.Fatal(err)
	}

	rep := mgr.Prune(ctx)
	if rep.StaleDays != DefaultStaleDays {
		t.Fatalf("StaleDays = %d, want %d", rep.StaleDays, DefaultStaleDays)
	}
	removed := strings.Join(rep.Removed, ",")
	if removed != "wt-missing,wt-stale-clean" {
		t.Fatalf("Removed = %v, Skipped = %v", rep.Removed, rep.Skipped)
	}
	for _, kept := range []string{"wt-fresh", "wt-locked", "wt-dirty", "wt-ahead"} {
		if _, ok := rep.Skipped[kept]; !ok {
			t.Errorf("expected %s to be skipped, got Skipped=%v", kept, rep.Skipped)
		}
	}
	if _, err := os.Stat(staleCleanPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("wt-stale-clean dir should be removed")
	}
	if branchExists(ctx, repo, "eicode/wt-stale-clean") {
		t.Fatalf("eicode/wt-stale-clean branch should be deleted")
	}
	if !branchExists(ctx, repo, "eicode/wt-missing") {
		t.Fatalf("eicode/wt-missing branch should be preserved when dir was externally deleted")
	}

	// stale_days: 0 应完全禁用清理
	writeFile(t, filepath.Join(repo, ".eicode", "worktree.yaml"), "cleanup:\n  stale_days: 0\n", 0o644)
	createAndKeep("wt-disabled", 30, nil)
	rep2 := mgr.Prune(ctx)
	if rep2.StaleDays != 0 || len(rep2.Removed) != 0 {
		t.Fatalf("stale_days=0 should disable prune, got %+v", rep2)
	}
}

func TestManagerReenterKeptBranchPreservesBaseAndBlocksAutoDelete(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr, err := NewManager(ctx, repo, "", nil)
	if err != nil {
		t.Fatal(err)
	}

	// 1. 创建 Worktree、提交新代码后选 b 保留分支退出
	res1, err := mgr.Enter(ctx, "kept-br", "cli")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(res1.Active.Path, "feature.txt"), "important work\n", 0o644)
	runGit(t, res1.Active.Path, "add", "feature.txt")
	runGit(t, res1.Active.Path, "commit", "-m", "feat: keep me")
	savedCommit := strings.TrimSpace(runGit(t, res1.Active.Path, "rev-parse", "HEAD"))

	if _, err := mgr.Exit(ctx, CleanupBranchKept, false); err != nil {
		t.Fatalf("Exit(CleanupBranchKept): %v", err)
	}
	if !branchExists(ctx, repo, "eicode/kept-br") {
		t.Fatal("branch eicode/kept-br should remain after CleanupBranchKept")
	}

	// 2. 同名重入：严禁把保留分支的 HEAD 设为新基线，必须能识别 ahead=1 并拒绝非强制自动清理
	res2, err := mgr.Enter(ctx, "kept-br", "cli")
	if err != nil {
		t.Fatalf("re-enter kept-br: %v", err)
	}
	if res2.Active.BaseCommit == savedCommit {
		t.Fatalf("reused branch BaseCommit must not equal branch HEAD %s", savedCommit)
	}
	st, err := mgr.InspectActive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Ahead != 1 || !st.HasChanges() {
		t.Fatalf("expected Ahead=1 and HasChanges=true after re-entering kept branch, got %+v", st)
	}
	if _, err := mgr.Exit(ctx, CleanupRemoved, false); err == nil {
		t.Fatal("non-force CleanupRemoved must refuse to delete reused branch with unmerged commit")
	}
	if !branchExists(ctx, repo, "eicode/kept-br") {
		t.Fatal("branch eicode/kept-br must still exist after refused CleanupRemoved")
	}
	mgr.ReleaseActive()

	// 3. 无法验证基线的孤立分支：BaseCommit 留空，AheadUnknown=true，禁止自动清理
	runGit(t, repo, "checkout", "--orphan", "eicode/orphan-br")
	runGit(t, repo, "rm", "-rf", ".")
	writeFile(t, filepath.Join(repo, "orphan.txt"), "orphan\n", 0o644)
	runGit(t, repo, "add", "orphan.txt")
	runGit(t, repo, "commit", "-m", "orphan commit")
	runGit(t, repo, "checkout", "main")

	resOrphan, err := mgr.Enter(ctx, "orphan-br", "cli")
	if err != nil {
		t.Fatalf("enter orphan-br: %v", err)
	}
	if resOrphan.Active.BaseCommit != "" {
		t.Fatalf("unverifiable merge-base should leave BaseCommit empty, got %q", resOrphan.Active.BaseCommit)
	}
	stOrphan, err := mgr.InspectActive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !stOrphan.AheadUnknown || !stOrphan.HasChanges() {
		t.Fatalf("expected AheadUnknown=true for orphan branch, got %+v", stOrphan)
	}
	if _, err := mgr.Exit(ctx, CleanupRemoved, false); err == nil {
		t.Fatal("non-force CleanupRemoved must refuse when BaseCommit is unverifiable")
	}
	mgr.ReleaseActive()
}

func TestManagerPruneRereadsMetadataUnderLock(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	baseNow := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)

	mgr, err := NewManager(ctx, repo, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	mgr.now = func() time.Time { return baseNow }

	res, err := mgr.Enter(ctx, "race-wt", "cli")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Exit(ctx, CleanupKept, false); err != nil {
		t.Fatal(err)
	}
	// 先把元数据写为 10 天前（过期）
	meta, err := readMetadata(repo, "race-wt")
	if err != nil {
		t.Fatal(err)
	}
	meta.LastActiveAt = baseNow.Add(-10 * 24 * time.Hour)
	if err := writeMetadata(repo, meta); err != nil {
		t.Fatal(err)
	}

	// 模拟另一进程在 Prune 扫描后、加锁前的间隙恢复该 Worktree、刷新心跳并退出保留
	mgr.onPruneBeforeLock = func(name string) {
		if name != "race-wt" {
			return
		}
		fresh, rerr := readMetadata(repo, name)
		if rerr != nil {
			t.Errorf("readMetadata in hook: %v", rerr)
			return
		}
		fresh.LastActiveAt = baseNow.Add(-5 * time.Minute)
		if werr := writeMetadata(repo, fresh); werr != nil {
			t.Errorf("writeMetadata in hook: %v", werr)
		}
	}

	rep := mgr.Prune(ctx)
	if len(rep.Removed) != 0 {
		t.Fatalf("Prune must not remove worktree whose heartbeat refreshed before lock, removed=%v", rep.Removed)
	}
	if rep.Skipped["race-wt"] != "未超期" {
		t.Fatalf("expected race-wt skipped as 未超期, got %+v", rep.Skipped)
	}
	if _, err := os.Stat(res.Active.Path); err != nil {
		t.Fatalf("race-wt directory should still exist: %v", err)
	}
}

func TestManagerExitPartialFailureReturnsBranchKeptResult(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr, err := NewManager(ctx, repo, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := mgr.Enter(ctx, "partial-wt", "cli")
	if err != nil {
		t.Fatal(err)
	}
	managedBranch := res.Active.Branch
	// Git 不允许多处检出同一分支，因此在目录删除完成后（onExitAfterRemoveDir 钩子）让主仓库检出托管分支，
	// 制造 git worktree remove 成功但 git branch -D 必然失败的真实场景。
	mgr.onExitAfterRemoveDir = func(string) {
		runGit(t, repo, "checkout", managedBranch)
	}
	exitRes, exitErr := mgr.Exit(ctx, CleanupRemoved, false)
	mgr.onExitAfterRemoveDir = nil
	if exitErr == nil {
		t.Fatal("expected deleteBranch error when branch is checked out in main repo")
	}
	if exitRes == nil {
		t.Fatal("expected partial ExitResult when directory was removed but branch deletion failed")
	}
	if exitRes.Cleanup != CleanupBranchKept || exitRes.RestoredCwd != mgr.MainRoot() {
		t.Fatalf("unexpected partial ExitResult: %+v", exitRes)
	}
	if mgr.Active() != nil {
		t.Fatalf("mgr.Active() should be cleared after directory removal, got %+v", mgr.Active())
	}
	if _, err := os.Stat(res.Active.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree directory should already be removed: %v", err)
	}
	if exitRes.Branch != managedBranch {
		t.Fatalf("部分清理结果应报告实际保留的托管分支 %s，实际 %q", managedBranch, exitRes.Branch)
	}
	if !branchExists(ctx, repo, managedBranch) {
		t.Fatal("branch should remain intact when deleteBranch fails")
	}
}

// 托管分支提交后切到 detached HEAD 再提交：d+y（force）确认卡展示的是 detached HEAD（不删分支），
// 后端必须以实际检出为删除目标、跳过分支删除，绝不能按过期的 act.Branch 强删托管分支。
func TestManagerExitForceDetachedHeadNeverDeletesManagedBranch(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr, err := NewManager(ctx, repo, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := mgr.Enter(ctx, "detach-force", "slash")
	if err != nil {
		t.Fatal(err)
	}
	managedBranch := res.Active.Branch
	// 在托管分支上提交一个独有提交（此时分支有未合并内容，若误走 -D 会直接丢失）
	writeFile(t, res.Active.Path+"/on-branch.txt", "on-branch\n", 0o644)
	runGit(t, res.Active.Path, "add", "on-branch.txt")
	runGit(t, res.Active.Path, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-m", "on branch")
	branchTip, _ := gitOutput(ctx, res.Active.Path, "rev-parse", "HEAD")
	// 切 detached HEAD 并再提交一个独有提交：确认卡展示 detached HEAD
	runGit(t, res.Active.Path, "checkout", "--detach")
	writeFile(t, res.Active.Path+"/orphan.txt", "orphan\n", 0o644)
	runGit(t, res.Active.Path, "add", "orphan.txt")
	runGit(t, res.Active.Path, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-m", "orphan")

	exitRes, err := mgr.Exit(ctx, CleanupRemoved, true)
	if err != nil {
		t.Fatalf("d+y 强制删除应成功: %v", err)
	}
	if exitRes.Branch != "" {
		t.Fatalf("退出结果应报告 detached HEAD（Branch 为空），实际 %q", exitRes.Branch)
	}
	if _, err := os.Stat(res.Active.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("强制删除后目录应消失: %v", err)
	}
	if !branchExists(ctx, repo, managedBranch) {
		t.Fatal("detached HEAD 下 d+y 只删目录，绝不能连带删除托管分支")
	}
	tip, _ := gitOutput(ctx, repo, "rev-parse", "refs/heads/"+managedBranch)
	if strings.TrimSpace(tip) != strings.TrimSpace(branchTip) {
		t.Fatalf("托管分支 tip 不应被改动: got %s want %s", tip, branchTip)
	}
}

// /wt remove 核验 (branch, head) 并删除目录后、删分支前，另一 Git 进程推进了该分支：
// 删分支必须以核验时的 head 为原子前置条件（CAS），不匹配时保留分支并报告目录已删。
func TestRemoveVerifiedBranchMovedAfterDirRemovalIsKept(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr, err := NewManager(ctx, repo, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := mgr.Enter(ctx, "moved-wt", "slash")
	if err != nil {
		t.Fatal(err)
	}
	managedBranch := res.Active.Branch
	if _, err := mgr.Exit(ctx, CleanupKept, false); err != nil {
		t.Fatal(err)
	}

	info, err := mgr.InspectTarget(ctx, "moved-wt")
	if err != nil {
		t.Fatal(err)
	}
	if info.Branch != managedBranch || info.Head == "" {
		t.Fatalf("InspectTarget 应给出实际分支与 HEAD: %+v", info)
	}

	// 目录删除后、删分支前：另一进程（此处借主仓库）向同一分支推进一个新提交
	mgr.onRemoveAfterDir = func(string) {
		runGit(t, repo, "checkout", "-q", managedBranch)
		writeFile(t, repo+"/concurrent.txt", "concurrent\n", 0o644)
		runGit(t, repo, "add", "concurrent.txt")
		runGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-m", "concurrent")
		runGit(t, repo, "checkout", "-q", "main") // 释放分支，避免主仓库悬在待删分支上
	}
	err = mgr.RemoveVerified(ctx, "moved-wt", info.Branch, info.Head, CleanupRemoved, true)
	mgr.onRemoveAfterDir = nil
	if !errors.Is(err, ErrBranchMoved) {
		t.Fatalf("分支在核验后被推进时删分支必须以 CAS 拒绝并返回 ErrBranchMoved，实际: %v", err)
	}
	wtPath, _ := ManagedPath(repo, "moved-wt")
	if _, statErr := os.Stat(wtPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("目录应已删除: %v", statErr)
	}
	if !branchExists(ctx, repo, managedBranch) {
		t.Fatal("分支已被推进，必须保留而不是删除未经确认的新提交所依赖的引用")
	}
	out, _ := gitOutput(ctx, repo, "log", "-1", "--format=%s", managedBranch)
	if strings.TrimSpace(out) != "concurrent" {
		t.Fatalf("保留的分支应指向并发推进后的提交，实际: %q", out)
	}
	// 元数据已清理，目录已删：后续 list/prune 不应再把它当作有效项
	if _, metaErr := readMetadata(repo, "moved-wt"); !errors.Is(metaErr, os.ErrNotExist) {
		t.Fatalf("部分清理后元数据应已移除: %v", metaErr)
	}
}

// 分支正被另一个 Worktree 以 detached bisect 占用时，update-ref -d 会直接删掉分支并留下 HEAD 不可解析的坏 Worktree；
// 删除必须走 git branch -D 以保留 Git 自身的占用保护，并返回 ErrBranchMoved 保留分支。
func TestDeleteBranchRefusesBranchUsedByDetachedBisect(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	for i := 1; i <= 3; i++ {
		writeFile(t, repo+fmt.Sprintf("/f%d.txt", i), "x\n", 0o644)
		runGit(t, repo, "add", fmt.Sprintf("f%d.txt", i))
		runGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-m", fmt.Sprintf("c%d", i))
	}
	mgr, err := NewManager(ctx, repo, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := mgr.Enter(ctx, "bisect-wt", "slash")
	if err != nil {
		t.Fatal(err)
	}
	branch := res.Active.Branch
	// 分支上需要多个独有提交，bisect 才有中点可切（推进后 Worktree 变为 detached）
	for i := 1; i <= 4; i++ {
		writeFile(t, res.Active.Path+fmt.Sprintf("/bis%d.txt", i), "b\n", 0o644)
		runGit(t, res.Active.Path, "add", fmt.Sprintf("bis%d.txt", i))
		runGit(t, res.Active.Path, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-m", fmt.Sprintf("bis%d", i))
	}
	tip, _ := gitOutput(ctx, repo, "rev-parse", "refs/heads/"+branch)
	if _, err := mgr.Exit(ctx, CleanupKept, false); err != nil {
		t.Fatal(err)
	}
	// 在托管目录内发起真实 bisect，并推进一步使其进入 detached 中点：此时 git worktree list --porcelain
	// 只报 detached、看不到分支名（上一轮实现的盲区），但 Git 自身仍通过 BISECT_* 拒绝删除。
	t.Logf("bisect start in %s on %s", res.Active.Path, branch)
	if out, err := gitOutput(ctx, res.Active.Path, "bisect", "start", branch, "main"); err != nil {
		t.Fatalf("git bisect start: %v\n%s", err, out)
	}
	// bisect start 一旦启动即切到中点，Worktree 立刻变为 detached（porcelain 只报 detached、看不到分支名）。
	reg, _ := ListRegistered(ctx, repo)
	for _, r := range reg {
		if r.Path == canonicalPath(res.Active.Path) && r.Branch == branch {
			t.Fatalf("前置条件：推进后 Worktree 应为 detached（porcelain 不再报分支），实际 branch=%q", branch)
		}
	}
	// Git 自身的保护作为对照：它通过 BISECT_START 拒绝，而 porcelain 看不到分支名。
	commonDir, _ := gitOutput(ctx, repo, "rev-parse", "--git-common-dir")
	if data, err := os.ReadFile(filepath.Join(repo, strings.TrimSpace(commonDir), "worktrees", "bisect-wt", "BISECT_START")); err != nil || strings.TrimSpace(string(data)) != branch {
		t.Fatalf("前置条件：bisect 应通过 BISECT_START 记录分支占用，实际 file=%q err=%v", string(data), err)
	}
	if out, err := gitOutput(ctx, repo, "branch", "-D", branch); err == nil {
		t.Fatalf("前置条件：git branch -D 应拒绝被 bisect 占用的分支，实际成功: %s", out)
	}

	err = deleteBranchAtCommit(ctx, repo, branch, strings.TrimSpace(tip))
	if !errors.Is(err, ErrBranchMoved) {
		t.Fatalf("分支被 detached bisect 占用时必须拒绝删除，实际: %v", err)
	}
	if !branchExists(ctx, repo, branch) {
		t.Fatal("被 bisect 占用的分支必须保留")
	}
	if out, err := gitOutput(ctx, res.Active.Path, "rev-parse", "HEAD"); err != nil || strings.TrimSpace(out) == "" {
		t.Fatalf("bisect 的 Worktree HEAD 必须仍可解析，实际 err=%v out=%q", err, out)
	}
	_, _ = gitOutput(ctx, res.Active.Path, "bisect", "reset")
}

// ExitVerified 核验通过后、exitLocked 删目录前目标被推进：已核验快照必须贯穿删除路径，
// 发现漂移即中止（ErrTargetChanged）且不删目录，绝不用新值替换删除操作数。
func TestManagerExitVerifiedAbortsWhenDriftAfterVerification(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr, err := NewManager(ctx, repo, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := mgr.Enter(ctx, "late-drift", "slash")
	if err != nil {
		t.Fatal(err)
	}
	managedBranch := res.Active.Branch
	cardHead, _ := gitOutput(ctx, res.Active.Path, "rev-parse", "HEAD")

	// Manager 锁内核验（ExitVerified）通过后，exitLocked 读到目标前推进分支：
	// 用 CurrentBranch/HeadCommit 之前无法注入钩子，故通过 onExitAfterRemoveDir 之前的 removeWorktreeDir 不可行；
	// 这里改为直接验证 verifiedTarget 贯穿：构造 exitLockedVerified 的快照与实际不一致。
	mgr.mu.Lock()
	_, err = mgr.exitLockedVerified(ctx, CleanupRemoved, true, verifiedTarget{branch: managedBranch, head: "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"})
	mgr.mu.Unlock()
	if !errors.Is(err, ErrTargetChanged) {
		t.Fatalf("快照与实际不一致时 exitLockedVerified 必须中止，实际: %v", err)
	}
	if _, statErr := os.Stat(res.Active.Path); statErr != nil {
		t.Fatalf("中止时目录不得删除: %v", statErr)
	}
	if !branchExists(ctx, repo, managedBranch) {
		t.Fatal("中止时分支不得删除")
	}
	// 快照一致时正常执行
	mgr.mu.Lock()
	exitRes, err := mgr.exitLockedVerified(ctx, CleanupRemoved, true, verifiedTarget{branch: managedBranch, head: strings.TrimSpace(cardHead)})
	mgr.mu.Unlock()
	if err != nil {
		t.Fatalf("快照一致时应成功: %v", err)
	}
	if exitRes == nil || exitRes.Cleanup != CleanupRemoved {
		t.Fatalf("expected CleanupRemoved, got %+v", exitRes)
	}
	if branchExists(ctx, repo, managedBranch) {
		t.Fatal("快照一致时 d+y 应删除托管分支")
	}
}

// ExitVerified：确认卡快照 (branch, head) 与执行时实际不一致（如 d 与 y 之间切了分支或提交）必须返回 ErrTargetChanged 且不执行任何删除。
func TestManagerExitVerifiedRejectsDriftWithoutDeleting(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr, err := NewManager(ctx, repo, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := mgr.Enter(ctx, "drift-wt", "slash")
	if err != nil {
		t.Fatal(err)
	}
	managedBranch := res.Active.Branch
	// 卡片快照：托管分支 + 一个独有提交
	writeFile(t, res.Active.Path+"/a.txt", "a\n", 0o644)
	runGit(t, res.Active.Path, "add", "a.txt")
	runGit(t, res.Active.Path, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-m", "a")
	cardBranch, _ := gitOutput(ctx, res.Active.Path, "symbolic-ref", "--short", "HEAD")
	cardHead, _ := gitOutput(ctx, res.Active.Path, "rev-parse", "HEAD")

	// 情形 1：d 与 y 之间切到另一分支（同提交）→ 不能删新分支
	runGit(t, res.Active.Path, "switch", "-c", "other-branch")
	if _, err := mgr.ExitVerified(ctx, CleanupRemoved, true, strings.TrimSpace(cardBranch), strings.TrimSpace(cardHead)); !errors.Is(err, ErrTargetChanged) {
		t.Fatalf("切分支后执行必须返回 ErrTargetChanged，实际: %v", err)
	}
	if _, statErr := os.Stat(res.Active.Path); statErr != nil {
		t.Fatalf("拒绝时目录不得删除: %v", statErr)
	}
	for _, b := range []string{managedBranch, "other-branch"} {
		if !branchExists(ctx, repo, b) {
			t.Fatalf("拒绝时分支 %s 不得删除", b)
		}
	}
	runGit(t, res.Active.Path, "switch", managedBranch)

	// 情形 2：同分支新增提交 → 不能删掉未经确认的提交
	writeFile(t, res.Active.Path+"/b.txt", "b\n", 0o644)
	runGit(t, res.Active.Path, "add", "b.txt")
	runGit(t, res.Active.Path, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-m", "b")
	if _, err := mgr.ExitVerified(ctx, CleanupRemoved, true, strings.TrimSpace(cardBranch), strings.TrimSpace(cardHead)); !errors.Is(err, ErrTargetChanged) {
		t.Fatalf("同分支新增提交后执行必须返回 ErrTargetChanged，实际: %v", err)
	}
	if _, statErr := os.Stat(res.Active.Path); statErr != nil {
		t.Fatalf("拒绝时目录不得删除: %v", statErr)
	}
	if !branchExists(ctx, repo, managedBranch) {
		t.Fatal("拒绝时分支不得删除")
	}

	// 快照一致时正常执行
	curHead, _ := gitOutput(ctx, res.Active.Path, "rev-parse", "HEAD")
	if _, err := mgr.ExitVerified(ctx, CleanupRemoved, true, managedBranch, strings.TrimSpace(curHead)); err != nil {
		t.Fatalf("快照一致时 d+y 应成功: %v", err)
	}
	if branchExists(ctx, repo, managedBranch) {
		t.Fatal("快照一致时 d+y 应删除托管分支")
	}
}

// 外部 git worktree remove 删除目录但留下 EiCode 元数据：分支上的提交未经核验，
// InspectTarget 必须强制弹卡（AheadUnknown），非 force 删除必须拒绝，force（确认卡 d+y）才允许。
func TestRemoveRefusesUnverifiedBranchWhenDirectoryRemovedExternally(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr, err := NewManager(ctx, repo, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := mgr.Enter(ctx, "ext-removed", "slash")
	if err != nil {
		t.Fatal(err)
	}
	branch := res.Active.Branch
	// 分支上留一个未合并的独有提交
	writeFile(t, res.Active.Path+"/unmerged.txt", "u\n", 0o644)
	runGit(t, res.Active.Path, "add", "unmerged.txt")
	runGit(t, res.Active.Path, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-m", "unmerged")
	if _, err := mgr.Exit(ctx, CleanupKept, false); err != nil {
		t.Fatal(err)
	}
	// 外部删除目录（模拟 git worktree remove），EiCode 元数据残留
	runGit(t, repo, "worktree", "remove", "--force", res.Active.Path)

	info, err := mgr.InspectTarget(ctx, "ext-removed")
	if err != nil {
		t.Fatalf("InspectTarget 不应报错: %v", err)
	}
	if !info.Status.HasChanges() {
		t.Fatalf("目录缺失但分支残留时必须强制弹卡（HasChanges=true），实际 %+v", info.Status)
	}
	if err := mgr.Remove(ctx, "ext-removed", CleanupRemoved, false); err == nil {
		t.Fatal("目录缺失但分支残留时非 force 删除必须拒绝")
	}
	if !branchExists(ctx, repo, branch) {
		t.Fatal("拒绝时未核验的分支必须保留")
	}
	// 用户在确认卡上 d+y（force）后才允许，且走带保护的删除
	if err := mgr.RemoveVerified(ctx, "ext-removed", info.Branch, info.Head, CleanupRemoved, true); err != nil {
		t.Fatalf("显式确认后 force 删除应成功: %v", err)
	}
	if branchExists(ctx, repo, branch) {
		t.Fatal("显式确认后分支应已删除")
	}
}

// Prune：ahead 检查与 CAS 操作数必须是同一个精确 SHA；HEAD 在读取之后被推进（新提交落地）时必须跳过，
// 绝不能把这个未经检查的新提交当作删除依据而删掉其唯一分支。
func TestPruneUsesExactVerifiedHeadAsCASOperand(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr, err := NewManager(ctx, repo, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := mgr.Enter(ctx, "prune-race", "slash")
	if err != nil {
		t.Fatal(err)
	}
	branch := res.Active.Branch
	if _, err := mgr.Exit(ctx, CleanupKept, false); err != nil {
		t.Fatal(err)
	}
	// 标记超期，满足时间条件
	meta, _ := readMetadata(repo, "prune-race")
	meta.LastActiveAt = time.Now().Add(-30 * 24 * time.Hour)
	if err := writeMetadata(repo, meta); err != nil {
		t.Fatal(err)
	}

	// 在 Prune 读取 HEAD 之后、ahead 核验之前，直接在托管目录内提交新内容（模拟另一进程落地提交）。
	mgr.onPruneAfterHeadRead = func(string) {
		writeFile(t, res.Active.Path+"/late.txt", "late\n", 0o644)
		runGit(t, res.Active.Path, "add", "late.txt")
		runGit(t, res.Active.Path, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-m", "late")
	}
	rep := mgr.Prune(ctx)
	mgr.onPruneAfterHeadRead = nil
	if len(rep.Removed) != 0 {
		t.Fatalf("HEAD 在检查窗口内被推进时 Prune 不得删除，实际 removed=%v", rep.Removed)
	}
	if reason, ok := rep.Skipped["prune-race"]; !ok {
		t.Fatalf("Prune 应记录跳过原因，实际 %+v", rep.Skipped)
	} else {
		t.Logf("skip reason: %s", reason)
	}
	if !branchExists(ctx, repo, branch) {
		t.Fatal("分支被推进后 Prune 绝不能删除其唯一引用")
	}
	if _, statErr := os.Stat(res.Active.Path); statErr != nil {
		t.Fatalf("跳过时目录必须保留: %v", statErr)
	}
	out, _ := gitOutput(ctx, repo, "log", "-1", "--format=%s", branch)
	if strings.TrimSpace(out) != "late" {
		t.Fatalf("分支应指向窗口内落地的新提交，实际: %q", out)
	}
}

// Worktree 内切到自建分支 user-topic（与托管分支同提交、工作区干净）后，
// InspectActive 必须判定需人工确认，非 force 的 CleanupRemoved 必须拒绝，且绝不删除 user-topic；
// force 删除（用户两次确认）只删目录、不得连带删除托管分支。
func TestManagerExitForeignBranchRefusesAutoCleanup(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr, err := NewManager(ctx, repo, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := mgr.Enter(ctx, "foreign-wt", "slash")
	if err != nil {
		t.Fatal(err)
	}
	managedBranch := res.Active.Branch
	runGit(t, res.Active.Path, "switch", "-c", "user-topic")
	writeFile(t, res.Active.Path+"/topic.txt", "topic\n", 0o644)
	runGit(t, res.Active.Path, "add", "topic.txt")
	runGit(t, res.Active.Path, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-m", "topic")
	topicHead, _ := HeadCommit(ctx, res.Active.Path)

	st, err := mgr.InspectActive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !st.HasChanges() {
		t.Fatalf("非托管分支即使工作区干净也必须判定为需人工确认: %+v", st)
	}
	if _, err := mgr.Exit(ctx, CleanupRemoved, false); err == nil {
		t.Fatal("非托管分支下非 force 退出必须拒绝自动清理")
	}
	if _, err := os.Stat(res.Active.Path); err != nil {
		t.Fatalf("拒绝后目录必须保留: %v", err)
	}
	if head, _ := HeadCommit(ctx, res.Active.Path); head != topicHead {
		t.Fatalf("拒绝后 user-topic 提交必须保留: got %s want %s", head, topicHead)
	}
	// b（删目录保留分支）：保留的是实际检出的 user-topic。
	keepRes, err := mgr.Exit(ctx, CleanupBranchKept, true)
	if err != nil {
		t.Fatalf("branch_kept 应成功: %v", err)
	}
	if keepRes.Cleanup != CleanupBranchKept || keepRes.Branch != "user-topic" {
		t.Fatalf("branch_kept 应保留实际检出分支 user-topic，实际 %+v", keepRes)
	}
	if !branchExists(ctx, repo, "user-topic") || !branchExists(ctx, repo, managedBranch) {
		t.Fatal("branch_kept 后 user-topic 与托管分支都必须保留")
	}
	if _, err := os.Stat(res.Active.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("branch_kept 后目录应已删除: %v", err)
	}
}

// detached HEAD 且含独有提交时，任何自动清理都会让该提交失去唯一引用，必须全部拒绝并保留目录。
func TestManagerExitDetachedHeadRefusesAutoCleanup(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr, err := NewManager(ctx, repo, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := mgr.Enter(ctx, "detached-wt", "cli")
	if err != nil {
		t.Fatal(err)
	}
	runGit(t, res.Active.Path, "checkout", "--detach")
	writeFile(t, res.Active.Path+"/orphan.txt", "orphan\n", 0o644)
	runGit(t, res.Active.Path, "add", "orphan.txt")
	runGit(t, res.Active.Path, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-m", "orphan")
	orphanHead, err := HeadCommit(ctx, res.Active.Path)
	if err != nil || orphanHead == "" {
		t.Fatalf("读取 detached HEAD 失败: %v", err)
	}

	st, err := mgr.InspectActive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !st.HasChanges() {
		t.Fatalf("detached HEAD 即使工作区干净也必须判定为需人工确认: %+v", st)
	}
	for _, force := range []bool{false} {
		if _, err := mgr.Exit(ctx, CleanupRemoved, force); err == nil {
			t.Fatalf("detached HEAD 下 CleanupRemoved(force=%v) 必须拒绝，避免删除唯一引用提交", force)
		}
	}
	if _, err := mgr.Exit(ctx, CleanupBranchKept, false); err == nil {
		t.Fatal("detached HEAD 下 CleanupBranchKept 必须拒绝")
	}
	if _, err := mgr.Exit(ctx, CleanupBranchKept, true); err == nil {
		t.Fatal("detached HEAD 下 CleanupBranchKept(force) 同样必须拒绝：没有可保留的分支")
	}
	if _, err := os.Stat(res.Active.Path); err != nil {
		t.Fatalf("拒绝后目录必须保留: %v", err)
	}
	if head, _ := HeadCommit(ctx, res.Active.Path); head != orphanHead {
		t.Fatalf("拒绝后独有提交必须保留: got %s want %s", head, orphanHead)
	}
	if cur := CurrentBranch(ctx, res.Active.Path); cur != "" {
		t.Fatalf("Worktree 应保持 detached HEAD，实际检出 %q", cur)
	}
	// 显式 keep 允许离开，且离开时不得改动任何引用。
	keepRes, err := mgr.Exit(ctx, CleanupKept, false)
	if err != nil {
		t.Fatalf("detached HEAD 下显式 keep 应允许离开: %v", err)
	}
	if keepRes.Branch != "" {
		t.Fatalf("detached HEAD 退出结果 Branch 应为空（UI 显示 detached HEAD），实际 %q", keepRes.Branch)
	}
	if mgr.Active() != nil {
		t.Fatal("显式 keep 后应离开 Worktree")
	}

	// 用户两次确认的强制删除（d+y）允许彻底丢弃 detached HEAD 下的目录，但绝不能连带删除托管分支。
	managedBranch := res.Active.Branch
	if !branchExists(ctx, repo, managedBranch) {
		t.Fatalf("前置条件：托管分支 %s 应仍存在", managedBranch)
	}
	if _, err := mgr.Enter(ctx, "detached-wt", "cli"); err != nil {
		t.Fatalf("重新进入已保留的 detached HEAD Worktree 失败: %v", err)
	}
	if cur := CurrentBranch(ctx, res.Active.Path); cur != "" {
		t.Fatalf("重新进入后应仍为 detached HEAD，实际 %q", cur)
	}
	forceRes, err := mgr.Exit(ctx, CleanupRemoved, true)
	if err != nil {
		t.Fatalf("d+y 强制删除应成功: %v", err)
	}
	if forceRes.Cleanup != CleanupRemoved {
		t.Fatalf("expected CleanupRemoved, got %+v", forceRes)
	}
	if _, err := os.Stat(res.Active.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("强制删除后目录应消失: %v", err)
	}
	if !branchExists(ctx, repo, managedBranch) {
		t.Fatal("强制删除 detached HEAD Worktree 不得连带删除托管分支")
	}
}

func TestInspectTargetVerifiedBranchLockAndRemoveVerified(t *testing.T) {
	repo := initTestRepo(t)
	ctx := context.Background()

	mgr1, err := NewManager(ctx, repo, "", func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	mgr2, err := NewManager(ctx, repo, "", func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}

	// 1. 跨进程占用：mgr1 持锁 dirty Worktree，mgr2.InspectTarget 必须报告 LockedByOther
	resBusy, err := mgr1.Enter(ctx, "busy-wt", "slash")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(resBusy.Active.Path, "dirty.txt"), []byte("wip\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	busyInfo, err := mgr2.InspectTarget(ctx, "busy-wt")
	if err != nil {
		t.Fatalf("InspectTarget(busy-wt) error: %v", err)
	}
	if !busyInfo.LockedByOther {
		t.Fatal("InspectTarget 应检测到另一进程占用锁")
	}
	if _, err := mgr1.Exit(ctx, CleanupKept, false); err != nil {
		t.Fatal(err)
	}

	// 2. 已保留 Worktree 内切到其他分支并提交：InspectTarget 应返回实际 Git 分支 other-branch，
	//    RemoveVerified 核验不匹配时返回 ErrTargetChanged 并保护目录与分支；匹配后才允许删除。
	runGit(t, resBusy.Active.Path, "checkout", "-b", "other-branch")
	runGit(t, resBusy.Active.Path, "add", "dirty.txt")
	runGit(t, resBusy.Active.Path, "commit", "-m", "commit on other-branch")

	info, err := mgr2.InspectTarget(ctx, "busy-wt")
	if err != nil {
		t.Fatalf("InspectTarget after branch switch error: %v", err)
	}
	if info.LockedByOther {
		t.Fatal("释放锁后 LockedByOther 应为 false")
	}
	if info.Branch != "other-branch" {
		t.Fatalf("InspectTarget.Branch = %q, want other-branch", info.Branch)
	}
	if !info.Status.HasChanges() {
		t.Fatalf("switched branch with commit must report HasChanges=true, got %+v", info.Status)
	}

	if info.Head == "" {
		t.Fatal("InspectTarget.Head 不应为空")
	}

	// 传入过期分支名 eicode/busy-wt 必须被 ErrTargetChanged 拦截，不得误删 other-branch 或目录
	if err := mgr2.RemoveVerified(ctx, "busy-wt", BranchName("busy-wt"), info.Head, CleanupRemoved, true); !errors.Is(err, ErrTargetChanged) {
		t.Fatalf("RemoveVerified with stale expected branch = %v, want ErrTargetChanged", err)
	}
	if _, err := os.Stat(resBusy.Active.Path); err != nil {
		t.Fatalf("目标变化被拦截后目录必须保留: %v", err)
	}
	if !branchExists(ctx, repo, "other-branch") {
		t.Fatal("目标变化被拦截后 other-branch 必须保留")
	}

	// 同一分支 other-branch 新增第二个提交：分支名未变但 HEAD 已推进，传入旧 HEAD 必须返回 ErrTargetChanged 并保留新提交
	if err := os.WriteFile(filepath.Join(resBusy.Active.Path, "dirty2.txt"), []byte("second commit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, resBusy.Active.Path, "add", "dirty2.txt")
	runGit(t, resBusy.Active.Path, "commit", "-m", "second commit on other-branch")
	secondSHA := strings.TrimSpace(runGit(t, resBusy.Active.Path, "rev-parse", "HEAD"))
	if secondSHA == info.Head {
		t.Fatalf("second commit HEAD %s should differ from initial %s", secondSHA, info.Head)
	}

	if err := mgr2.RemoveVerified(ctx, "busy-wt", "other-branch", info.Head, CleanupRemoved, true); !errors.Is(err, ErrTargetChanged) {
		t.Fatalf("RemoveVerified with stale HEAD on same branch = %v, want ErrTargetChanged", err)
	}
	if _, err := os.Stat(resBusy.Active.Path); err != nil {
		t.Fatalf("同分支新提交被拦截后目录必须保留: %v", err)
	}
	if !branchExists(ctx, repo, "other-branch") {
		t.Fatal("同分支新提交被拦截后 other-branch 必须保留")
	}
	if curHead := strings.TrimSpace(runGit(t, resBusy.Active.Path, "rev-parse", "HEAD")); curHead != secondSHA {
		t.Fatalf("同分支新提交被拦截后 HEAD 应仍为 %s, got %s", secondSHA, curHead)
	}

	// 重新核验拿到最新 HEAD 后，才允许执行删除
	info2, err := mgr2.InspectTarget(ctx, "busy-wt")
	if err != nil {
		t.Fatalf("InspectTarget after second commit error: %v", err)
	}
	if info2.Branch != "other-branch" || info2.Head != secondSHA {
		t.Fatalf("InspectTarget after second commit = (%q, %q), want (other-branch, %q)", info2.Branch, info2.Head, secondSHA)
	}
	if err := mgr2.RemoveVerified(ctx, "busy-wt", info2.Branch, info2.Head, CleanupRemoved, true); err != nil {
		t.Fatalf("RemoveVerified with verified branch+head error: %v", err)
	}
	if _, err := os.Stat(resBusy.Active.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("核验通过后目录应已删除: %v", err)
	}
	if branchExists(ctx, repo, "other-branch") {
		t.Fatal("核验通过后 other-branch 应已删除")
	}
}

func TestDetachedHeadRejectsBranchKeptAndRequiresConfirm(t *testing.T) {
	repo := initTestRepo(t)
	ctx := context.Background()

	mgr, err := NewManager(ctx, repo, "", func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}

	// 1. 进入 Worktree，切为 detached HEAD 并创建独占提交（工作区干净）
	res, err := mgr.Enter(ctx, "detached-wt", "slash")
	if err != nil {
		t.Fatal(err)
	}
	runGit(t, res.Active.Path, "checkout", "--detach", "HEAD")
	writeFile(t, filepath.Join(res.Active.Path, "orphan.txt"), "detached unique commit\n", 0o644)
	runGit(t, res.Active.Path, "add", "orphan.txt")
	runGit(t, res.Active.Path, "commit", "-m", "detached commit")
	detachedSHA := strings.TrimSpace(runGit(t, res.Active.Path, "rev-parse", "HEAD"))

	// 活跃态 Exit(CleanupBranchKept) 必须拒绝，防止误删 detached HEAD 唯一目录引用
	if _, err := mgr.Exit(ctx, CleanupBranchKept, false); err == nil || !strings.Contains(err.Error(), "detached HEAD") {
		t.Fatalf("Exit(CleanupBranchKept) on detached HEAD = %v, want detached HEAD error", err)
	}
	if _, err := os.Stat(res.Active.Path); err != nil {
		t.Fatalf("拒绝 branch_kept 后目录必须完整保留: %v", err)
	}
	if mgr.Active() == nil {
		t.Fatal("拒绝 branch_kept 后活跃 Worktree 状态不应被清除")
	}

	// 保留退出后，通过 InspectTarget 与 RemoveVerified 核验非活跃 detached HEAD 行为
	if _, err := mgr.Exit(ctx, CleanupKept, false); err != nil {
		t.Fatal(err)
	}
	info, err := mgr.InspectTarget(ctx, "detached-wt")
	if err != nil {
		t.Fatalf("InspectTarget(detached-wt) error: %v", err)
	}
	if info.Branch != "" || info.Head != detachedSHA {
		t.Fatalf("InspectTarget(detached-wt) = (branch=%q, head=%q), want (\"\", %q)", info.Branch, info.Head, detachedSHA)
	}
	if !info.Status.HasChanges() || info.Status.Ahead != 1 {
		t.Fatalf("detached HEAD with 1 unique commit must report HasChanges=true Ahead=1, got %+v", info.Status)
	}

	// RemoveVerified(CleanupBranchKept) 必须拒绝，保留目录与提交
	if err := mgr.RemoveVerified(ctx, "detached-wt", "", info.Head, CleanupBranchKept, false); err == nil || !strings.Contains(err.Error(), "detached HEAD") {
		t.Fatalf("RemoveVerified(CleanupBranchKept) on detached HEAD = %v, want detached HEAD error", err)
	}
	if _, err := os.Stat(res.Active.Path); err != nil {
		t.Fatalf("RemoveVerified 拒绝 branch_kept 后目录必须保留: %v", err)
	}

	// 非强制自动清理必须拒绝 detached HEAD
	if err := mgr.RemoveVerified(ctx, "detached-wt", "", info.Head, CleanupRemoved, false); err == nil || !strings.Contains(err.Error(), "detached HEAD") {
		t.Fatalf("RemoveVerified(CleanupRemoved, force=false) on detached HEAD = %v, want refusal", err)
	}

	// 仅在显式强制删除且快照匹配时移除目录，且不误删原托管分支 eicode/detached-wt
	if err := mgr.RemoveVerified(ctx, "detached-wt", "", info.Head, CleanupRemoved, true); err != nil {
		t.Fatalf("RemoveVerified(CleanupRemoved, force=true) on detached HEAD error: %v", err)
	}
	if _, err := os.Stat(res.Active.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("强制删除后目录应已移除: %v", err)
	}
	if !branchExists(ctx, repo, BranchName("detached-wt")) {
		t.Fatal("detached HEAD 强制删除不应删除未检出的分支 eicode/detached-wt")
	}

	// 2. 即使在基线同提交干净 detached HEAD（ahead=0），InspectTarget 也必须要求确认（HasChanges=true）
	res2, err := mgr.Enter(ctx, "detached-clean", "slash")
	if err != nil {
		t.Fatal(err)
	}
	runGit(t, res2.Active.Path, "checkout", "--detach", "HEAD")
	if _, err := mgr.Exit(ctx, CleanupKept, false); err != nil {
		t.Fatal(err)
	}
	infoClean, err := mgr.InspectTarget(ctx, "detached-clean")
	if err != nil {
		t.Fatalf("InspectTarget(detached-clean) error: %v", err)
	}
	if infoClean.Branch != "" || !infoClean.Status.HasChanges() || !infoClean.Status.AheadUnknown {
		t.Fatalf("clean detached HEAD must force confirm with Branch=\"\" and AheadUnknown=true, got %+v", infoClean)
	}
}

func TestReusedBranchDetachedMainHeadSetsAheadUnknown(t *testing.T) {
	repo := initTestRepo(t)
	ctx := context.Background()

	mgr, err := NewManager(ctx, repo, "", func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}

	// 1. 创建 Worktree 并提交一条独占提交，随后删除目录但保留分支（CleanupBranchKept）
	res1, err := mgr.Enter(ctx, "reused-br", "slash")
	if err != nil {
		t.Fatal(err)
	}
	if !res1.CreatedDir || !res1.CreatedBranch {
		t.Fatalf("首次创建应返回 CreatedDir=true CreatedBranch=true, got %+v", res1)
	}
	writeFile(t, filepath.Join(res1.Active.Path, "feat.txt"), "unique work\n", 0o644)
	runGit(t, res1.Active.Path, "add", "feat.txt")
	runGit(t, res1.Active.Path, "commit", "-m", "unique commit")
	uniqueSHA := strings.TrimSpace(runGit(t, res1.Active.Path, "rev-parse", "HEAD"))

	if _, err := mgr.Exit(ctx, CleanupBranchKept, false); err != nil {
		t.Fatal(err)
	}

	// 2. 主仓库切到该提交形成 detached HEAD 后再重入同名分支：
	//    绝不能用主仓库当前 HEAD 充当 base_commit（否则 ahead=0 会被误判干净删掉提交！）
	runGit(t, repo, "checkout", "--detach", uniqueSHA)
	res2, err := mgr.Enter(ctx, "reused-br", "slash")
	if err != nil {
		t.Fatalf("重入保留分支失败: %v", err)
	}
	if !res2.CreatedDir || res2.CreatedBranch {
		t.Fatalf("复用已有分支重入应返回 CreatedDir=true CreatedBranch=false, got %+v", res2)
	}
	if res2.Active.BaseCommit != "" {
		t.Fatalf("主仓库 detached HEAD 下复用分支 BaseCommit 必须为空（AheadUnknown），实际 %q", res2.Active.BaseCommit)
	}
	st, err := mgr.InspectActive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !st.AheadUnknown || !st.HasChanges() {
		t.Fatalf("detached HEAD 复用分支必须保守标记 AheadUnknown=true/HasChanges=true，got %+v", st)
	}
	if _, err := mgr.Exit(ctx, CleanupRemoved, false); err == nil {
		t.Fatal("AheadUnknown 时非强制删除必须拒绝并返回错误")
	}
	if !branchExists(ctx, repo, BranchName("reused-br")) {
		t.Fatal("ErrNotClean 后分支必须完好保留")
	}

	// 3. 主仓库切回 main 分支后再次保留分支重入：应以 merge-base(main, eicode/reused-br) 为基准准确识别 Ahead=1
	if _, err := mgr.Exit(ctx, CleanupBranchKept, false); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "checkout", "main")
	res3, err := mgr.Enter(ctx, "reused-br", "slash")
	if err != nil {
		t.Fatal(err)
	}
	mainSHA := strings.TrimSpace(runGit(t, repo, "rev-parse", "main"))
	if res3.Active.BaseCommit != mainSHA {
		t.Fatalf("主仓库在 main 上复用分支时 BaseCommit = %q, want merge-base %q", res3.Active.BaseCommit, mainSHA)
	}
	st3, err := mgr.InspectActive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st3.AheadUnknown || st3.Ahead != 1 || !st3.HasChanges() {
		t.Fatalf("复用含 1 个领先提交分支的状态应为 Ahead=1 AheadUnknown=false，got %+v", st3)
	}
	if _, err := mgr.Exit(ctx, CleanupRemoved, true); err != nil {
		t.Fatal(err)
	}
}

func TestEnterExistingReverifiesAfterLock(t *testing.T) {
	repo := initTestRepo(t)
	ctx := context.Background()

	mgr, err := NewManager(ctx, repo, "", func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}

	// 场景 1：Restore 路径在获锁前目录被外部删除+prune，获锁后必须复核并返回 ErrNotFound 且不重写元数据
	res1, err := mgr.Enter(ctx, "race-restore", "slash")
	if err != nil {
		t.Fatal(err)
	}
	wt1Path := res1.Active.Path
	if _, err := mgr.Exit(ctx, CleanupKept, false); err != nil {
		t.Fatal(err)
	}
	mgr.onEnterExistingBeforeLock = func(name string) {
		_ = os.RemoveAll(wt1Path)
		_ = os.Remove(metaFilePath(repo, name))
		runGit(t, repo, "worktree", "prune")
	}
	if _, err := mgr.Restore(ctx, "race-restore", wt1Path); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Restore 获锁前被外部删除应返回 ErrNotFound，实际: %v", err)
	}
	mgr.onEnterExistingBeforeLock = nil
	if mgr.Active() != nil {
		t.Fatalf("Restore 失败后 Active 必须为空，got %+v", mgr.Active())
	}
	if _, err := os.Stat(metaFilePath(repo, "race-restore")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Restore 失败后绝不能重写已删除的元数据文件: %v", err)
	}

	// 场景 2：Enter 复用路径在获锁前目录被外部删除+prune，同样必须返回 ErrNotFound 且不留脏元数据
	res2, err := mgr.Enter(ctx, "race-enter", "slash")
	if err != nil {
		t.Fatal(err)
	}
	wt2Path := res2.Active.Path
	if _, err := mgr.Exit(ctx, CleanupKept, false); err != nil {
		t.Fatal(err)
	}
	mgr.onEnterExistingBeforeLock = func(name string) {
		_ = os.RemoveAll(wt2Path)
		_ = os.Remove(metaFilePath(repo, name))
		runGit(t, repo, "worktree", "prune")
	}
	if _, err := mgr.Enter(ctx, "race-enter", "slash"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Enter 复用路径获锁前被外部删除应返回 ErrNotFound，实际: %v", err)
	}
	mgr.onEnterExistingBeforeLock = nil
	if mgr.Active() != nil {
		t.Fatalf("Enter 复用失败后 Active 必须为空，got %+v", mgr.Active())
	}
	if _, err := os.Stat(metaFilePath(repo, "race-enter")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Enter 复用失败后绝不能重写元数据: %v", err)
	}
}

func TestExitDetachedBranchCleanupAfterCancelAndCheckBranchExistsError(t *testing.T) {
	repo := initTestRepo(t)
	ctx := context.Background()

	// 1. checkBranchExists 必须区分“分支不存在”与“ctx 取消/执行失败”
	if exists, err := checkBranchExists(ctx, repo, "eicode/does-not-exist"); err != nil || exists {
		t.Fatalf("missing branch: exists=%v err=%v, want false nil", exists, err)
	}
	canceledCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	if exists, err := checkBranchExists(canceledCtx, repo, "main"); err == nil || exists {
		t.Fatalf("canceled checkBranchExists: exists=%v err=%v, want false non-nil error", exists, err)
	}

	// 2. Exit 删除目录后调用方 ctx 立即取消：删分支阶段应使用 detached ctx 继续清理，不遗留孤立分支或误报 CleanupRemoved
	mgr, err := NewManager(ctx, repo, "", func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	res, err := mgr.Enter(ctx, "cancel-exit", "slash")
	if err != nil {
		t.Fatal(err)
	}
	exitCtx, cancelExit := context.WithCancel(ctx)
	defer cancelExit()
	mgr.onExitAfterRemoveDir = func(string) {
		cancelExit()
	}
	exitRes, exitErr := mgr.Exit(exitCtx, CleanupRemoved, false)
	mgr.onExitAfterRemoveDir = nil
	if exitErr != nil {
		t.Fatalf("目录删除后 ctx 取消时 detached 分支清理应成功，实际 err=%v res=%+v", exitErr, exitRes)
	}
	if exitRes == nil || exitRes.Cleanup != CleanupRemoved {
		t.Fatalf("expected CleanupRemoved, got %+v", exitRes)
	}
	if branchExists(ctx, repo, res.Active.Branch) {
		t.Fatalf("CleanupRemoved 返回后分支 %s 绝不能仍残留", res.Active.Branch)
	}
	if mgr.Active() != nil {
		t.Fatalf("Exit 后 Active 必须为空，got %+v", mgr.Active())
	}
}

func TestRestoreRevalidatesAlreadyActiveWorktree(t *testing.T) {
	repo := initTestRepo(t)
	ctx := context.Background()

	mgr, err := NewManager(ctx, repo, "", func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}

	// 1. 活跃 Worktree 目录被外部删除后，再次 Restore 同名绝不能直接复用缓存状态，必须返回 ErrNotFound 并释放锁
	res, err := mgr.Enter(ctx, "active-vanish", "slash")
	if err != nil {
		t.Fatal(err)
	}
	wtPath := res.Active.Path
	if err := os.RemoveAll(wtPath); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "worktree", "prune")

	if _, err := mgr.Restore(ctx, "active-vanish", wtPath); !errors.Is(err, ErrNotFound) {
		t.Fatalf("外部删目录后同进程 Restore 应返回 ErrNotFound，实际: %v", err)
	}
	if mgr.Active() != nil {
		t.Fatalf("Restore 校验失败后必须释放活跃锁，got %+v", mgr.Active())
	}

	// 2. 活跃 Worktree 的 recordedPath 与托管路径不匹配时，同样不能走捷径，必须拒绝并释放锁
	res2, err := mgr.Enter(ctx, "active-mismatch", "slash")
	if err != nil {
		t.Fatal(err)
	}
	wrongPath := filepath.Join(repo, "not-this-worktree")
	if _, err := mgr.Restore(ctx, res2.Active.Name, wrongPath); err == nil {
		t.Fatal("recordedPath 不匹配时 Restore 必须失败")
	}
	if mgr.Active() != nil {
		t.Fatalf("recordedPath 校验失败后必须释放活跃锁，got %+v", mgr.Active())
	}
}
