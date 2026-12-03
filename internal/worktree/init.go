package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// InitReport 汇报新建 Worktree 时的文件复制、软链接与 post_create 执行结果。
type InitReport struct {
	Copied     []string
	Symlinked  []string
	RanCmds    []string
	Warnings   []string
}

// InitWorkspace 按合并后的 worktree.yaml 执行 copy / symlink / post_create 初始化。
func InitWorkspace(ctx context.Context, mainRoot, wtPath, wtName string, cfg MergedConfig) InitReport {
	var rep InitReport
	canonMain := canonicalPath(mainRoot)

	for _, rel := range cfg.Copy {
		src := filepath.Join(canonMain, rel)
		dst := filepath.Join(wtPath, rel)
		info, err := os.Lstat(src)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue // 主仓库不存在：静默跳过
			}
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("copy %s 读取失败: %v", rel, err))
			continue
		}
		if _, err := os.Lstat(dst); err == nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("copy %s 已跳过（目标文件已存在，避免覆盖 Git 追踪文件）", rel))
			continue
		}
		if err := ensureSourceWithinRepo(canonMain, src); err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("copy %s 失败: %v", rel, err))
			continue
		}
		if err := copyEntry(canonMain, src, dst, info, map[string]bool{}); err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("copy %s 失败: %v", rel, err))
			continue
		}
		rep.Copied = append(rep.Copied, rel)
	}

	for _, rel := range cfg.Symlink {
		src := filepath.Join(canonMain, rel)
		dst := filepath.Join(wtPath, rel)
		if _, err := os.Lstat(src); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue // 主仓库不存在：静默跳过
			}
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("symlink %s 读取失败: %v", rel, err))
			continue
		}
		if _, err := os.Lstat(dst); err == nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("symlink %s 已跳过（目标已存在，避免覆盖 Git 追踪文件）", rel))
			continue
		}
		if err := ensureSourceWithinRepo(canonMain, src); err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("symlink %s 失败: %v", rel, err))
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("symlink %s 创建父目录失败: %v", rel, err))
			continue
		}
		if err := os.Symlink(src, dst); err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("symlink %s 创建失败: %v", rel, err))
			continue
		}
		rep.Symlinked = append(rep.Symlinked, rel)
	}

	for _, pc := range cfg.PostCreate {
		if err := runPostCreate(ctx, canonMain, wtPath, wtName, pc); err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("post_create %q 执行失败: %v", pc.Cmd, err))
			continue
		}
		rep.RanCmds = append(rep.RanCmds, pc.Cmd)
	}
	return rep
}

func ensureSourceWithinRepo(canonMain, src string) error {
	realSrc, err := filepath.EvalSymlinks(src)
	if err != nil {
		return fmt.Errorf("无法解析路径: %w", err)
	}
	if !isWithinDir(canonMain, filepath.Clean(realSrc)) {
		return errors.New("拒绝访问指向仓库外部的路径")
	}
	return nil
}

func copyEntry(canonMain, src, dst string, info fs.FileInfo, seenDirs map[string]bool) error {
	if info.Mode()&os.ModeSymlink != 0 {
		realSrc, err := filepath.EvalSymlinks(src)
		if err != nil {
			return fmt.Errorf("无法解析符号链接: %w", err)
		}
		if !isWithinDir(canonMain, filepath.Clean(realSrc)) {
			return errors.New("拒绝复制指向仓库外部的符号链接")
		}
		realInfo, err := os.Stat(realSrc)
		if err != nil {
			return err
		}
		return copyEntry(canonMain, realSrc, dst, realInfo, seenDirs)
	}
	if info.IsDir() {
		return copyDir(canonMain, src, dst, seenDirs)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("不支持复制非常规文件 %s", src)
	}
	return copyFile(src, dst, info.Mode().Perm())
}

func copyDir(canonMain, srcDir, dstDir string, seenDirs map[string]bool) error {
	realDir := canonicalPath(srcDir)
	if realDir == WorktreesRoot(canonMain) || realDir == filepath.Join(canonMain, ".git") {
		return nil
	}
	if seenDirs[realDir] {
		return fmt.Errorf("检测到目录符号链接循环: %s", srcDir)
	}
	seenDirs[realDir] = true
	defer delete(seenDirs, realDir)

	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		s := filepath.Join(srcDir, entry.Name())
		d := filepath.Join(dstDir, entry.Name())
		info, err := os.Lstat(s)
		if err != nil {
			return err
		}
		if err := copyEntry(canonMain, s, d, info, seenDirs); err != nil {
			return err
		}
	}
	return nil
}

func copyFile(src, dst string, perm fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(dst)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(dst)
		return closeErr
	}
	return nil
}

func runPostCreate(ctx context.Context, mainRoot, wtPath, wtName string, pc PostCreateCmd) error {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := pc.Timeout
	if timeout <= 0 {
		timeout = DefaultPostCreateTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, "bash", "-c", pc.Cmd)
	cmd.Dir = wtPath
	cmd.Env = append(os.Environ(),
		"EICODE_WORKTREE_NAME="+wtName,
		"EICODE_WORKTREE_PATH="+wtPath,
		"EICODE_MAIN_REPO="+mainRoot,
	)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(out.String())
		if len(msg) > 400 {
			msg = msg[:400] + "…"
		}
		if msg != "" {
			return fmt.Errorf("%v (%s)", err, msg)
		}
		return err
	}
	return nil
}
