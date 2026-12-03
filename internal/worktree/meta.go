package worktree

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"eicode/internal/filelock"
)

const (
	managedRelDir = ".eicode/worktrees"
	metaDirName   = ".meta"
	branchPrefix  = "eicode/"
)

var validNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

// Metadata 存储在 <main_repo>/.eicode/worktrees/.meta/<name>.json 中的元数据。
type Metadata struct {
	Name           string    `json:"name"`
	Path           string    `json:"path"`
	Branch         string    `json:"branch"`
	BaseCommit     string    `json:"base_commit"`
	OriginalBranch string    `json:"original_branch,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	LastActiveAt   time.Time `json:"last_active_at"`
	CreatedBy      string    `json:"created_by,omitempty"`
}

// ValidateName 按严格白名单校验 Worktree 名称，防止路径遍历与非法字符注入。
func ValidateName(name string) error {
	if name == "" {
		return fmt.Errorf("%w: 名称不能为空", ErrInvalidName)
	}
	if name == "." || name == ".." || name == metaDirName {
		return fmt.Errorf("%w: 名称 %q 为保留名", ErrInvalidName, name)
	}
	if strings.Contains(name, "..") || strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("%w: 名称 %q 不能包含路径分隔符或 ..", ErrInvalidName, name)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%w: 名称包含控制字符", ErrInvalidName)
		}
	}
	if !validNameRe.MatchString(name) {
		return fmt.Errorf("%w: 名称 %q 仅允许字母数字开头，且只能包含字母、数字、.、_、-（最长 64 字符）", ErrInvalidName, name)
	}
	return nil
}

// BranchName 返回托管 Worktree 对应的统一分支名 eicode/<name>。
func BranchName(name string) string {
	return branchPrefix + name
}

// WorktreesRoot 返回主仓库的托管 Worktree 根目录 <main_repo>/.eicode/worktrees。
func WorktreesRoot(mainRoot string) string {
	return filepath.Join(mainRoot, ".eicode", "worktrees")
}

// MetaDir 返回主仓库的 Worktree 元数据与锁目录 <main_repo>/.eicode/worktrees/.meta。
func MetaDir(mainRoot string) string {
	return filepath.Join(WorktreesRoot(mainRoot), metaDirName)
}

// ManagedPath 校验名称与路径边界并返回托管 Worktree 的绝对路径。
// 若托管根目录已存在，还会通过 EvalSymlinks 验证其未逃出主仓库根。
func ManagedPath(mainRoot, name string) (string, error) {
	if err := ValidateName(name); err != nil {
		return "", err
	}
	canonMain := canonicalPath(mainRoot)
	wtRoot := WorktreesRoot(canonMain)
	if _, err := os.Lstat(wtRoot); err == nil {
		realRoot, err := filepath.EvalSymlinks(wtRoot)
		if err != nil {
			return "", fmt.Errorf("解析托管目录失败: %w", err)
		}
		if !isWithinDir(canonMain, filepath.Clean(realRoot)) {
			return "", fmt.Errorf("%w: 托管目录 %s 指向主仓库外部", ErrInvalidName, wtRoot)
		}
	}
	target := filepath.Clean(filepath.Join(wtRoot, name))
	rel, err := filepath.Rel(wtRoot, target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || strings.ContainsRune(rel, filepath.Separator) {
		return "", fmt.Errorf("%w: 路径 %q 越出托管根目录", ErrInvalidName, name)
	}
	return target, nil
}

func isWithinDir(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// GenerateName 生成唯一的自动短名 wt-<yymmdd>-<4位随机十六进制>。
func GenerateName(mainRoot string, now time.Time) (string, error) {
	wtRoot := WorktreesRoot(mainRoot)
	metaDir := MetaDir(mainRoot)
	prefix := "wt-" + now.Format("060102") + "-"
	buf := make([]byte, 2)
	for range 32 {
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		name := prefix + hex.EncodeToString(buf)
		if _, err := os.Lstat(filepath.Join(wtRoot, name)); err == nil {
			continue
		}
		if _, err := os.Lstat(filepath.Join(metaDir, name+".json")); err == nil {
			continue
		}
		return name, nil
	}
	return "", errors.New("自动生成唯一 Worktree 名称失败")
}

func metaFilePath(mainRoot, name string) string {
	return filepath.Join(MetaDir(mainRoot), name+".json")
}

func writeMetadata(mainRoot string, m Metadata) error {
	dir := MetaDir(mainRoot)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return atomicWriteFile(metaFilePath(mainRoot, m.Name), data, 0o600)
}

func readMetadata(mainRoot, name string) (Metadata, error) {
	data, err := os.ReadFile(metaFilePath(mainRoot, name))
	if err != nil {
		return Metadata{}, err
	}
	var m Metadata
	if err := json.Unmarshal(data, &m); err != nil {
		return Metadata{}, err
	}
	return m, nil
}

func removeMetadata(mainRoot, name string) {
	_ = os.Remove(metaFilePath(mainRoot, name))
}

// Lock 持有 .meta/<name>.lock 的非阻塞跨进程独占锁。
type Lock struct {
	name string
	file *os.File
}

// Release 释放独占锁并关闭句柄（锁文件保留在磁盘，避免 inode 竞争）。
func (l *Lock) Release() {
	if l == nil || l.file == nil {
		return
	}
	_ = l.file.Close()
	l.file = nil
}

// tryAcquireLock 尝试非阻塞获取 .meta/<name>.lock 独占锁；已被他进程持有时返回 ErrLocked。
func tryAcquireLock(mainRoot, name string) (*Lock, error) {
	dir := MetaDir(mainRoot)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建元数据目录失败: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("打开元数据目录失败: %w", err)
	}
	defer root.Close()

	lockName := name + ".lock"
	f, err := openLockRegular(root, lockName)
	if err != nil {
		return nil, err
	}
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("锁路径 %s 无效", lockName)
	}
	if err := filelock.Try(f); err != nil {
		_ = f.Close()
		if errors.Is(err, filelock.ErrBusy) {
			return nil, fmt.Errorf("%w: %s", ErrLocked, name)
		}
		return nil, err
	}
	cur, err := root.Lstat(lockName)
	if err != nil || !cur.Mode().IsRegular() || !os.SameFile(opened, cur) {
		_ = f.Close()
		return nil, fmt.Errorf("锁文件 %s 在获取期间被替换", lockName)
	}
	return &Lock{name: name, file: f}, nil
}

func openLockRegular(root *os.Root, name string) (*os.File, error) {
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		f, createErr := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if !errors.Is(createErr, os.ErrExist) {
			return f, createErr
		}
		info, err = root.Lstat(name)
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("锁路径 %s 不是普通文件", name)
	}
	return root.OpenFile(name, os.O_RDWR, 0)
}
