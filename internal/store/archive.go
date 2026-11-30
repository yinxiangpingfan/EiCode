package store

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"eicode/internal/logx"
)

// ErrArchiveReadOnly means the returned session cannot append to its archive.
var ErrArchiveReadOnly = errors.New("会话存档只读")

// ErrArchiveBusy means another process or session holds the archive writer lock.
var ErrArchiveBusy = errors.New("会话存档已有写入者")

type archiveCandidate struct {
	path   string
	header metaJSON
	info   os.FileInfo
}

// sessionProject verifies the actual directory or Git worktree. ProjectDir's
// encoding is kept for new archives, but is never used as a membership test.
func sessionProject(cwd string) os.FileInfo {
	cwd, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return nil
	}
	info, err := os.Stat(cwd)
	if err != nil || !info.IsDir() {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", cwd, "rev-parse", "--show-toplevel")
	// Repository-routing overrides can make two unrelated directories appear
	// to have the same worktree. Inspect the repository at this path instead.
	cmd.Env = slices.DeleteFunc(cmd.Environ(), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_IMPLICIT_WORK_TREE", "GIT_CEILING_DIRECTORIES", "GIT_DISCOVERY_ACROSS_FILESYSTEM":
			return true
		}
		return false
	})
	if out, err := cmd.Output(); err == nil {
		root := strings.TrimRight(string(out), "\r\n")
		if filepath.IsAbs(root) {
			root, err := filepath.EvalSymlinks(root)
			if err == nil {
				rel, err := filepath.Rel(root, cwd)
				if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
					if st, err := os.Stat(root); err == nil && st.IsDir() {
						return st
					}
				}
			}
		}
	}
	return info
}

// archives only reads the JSONL header for identity. Looking across directories
// also finds sessions in legacy subdirectory or symlink-path encodings.
func archives(root, cwd string) ([]archiveCandidate, error) {
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return nil, err
	}
	project := sessionProject(abs)
	if project == nil {
		return nil, fmt.Errorf("无法确认项目目录 %q", cwd)
	}
	base := filepath.Join(root, "projects")
	dirs, err := os.ReadDir(base)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	projects := map[string]os.FileInfo{abs: project}
	var candidates []archiveCandidate
	for _, dir := range dirs {
		if !dir.IsDir() {
			continue
		}
		files, err := os.ReadDir(filepath.Join(base, dir.Name()))
		if err != nil {
			continue
		}
		for _, file := range files {
			name := file.Name()
			if !file.Type().IsRegular() || !strings.HasPrefix(name, "session-") || !strings.HasSuffix(name, ".jsonl") {
				continue
			}
			path := filepath.Join(base, dir.Name(), name)
			info, err := file.Info()
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			f, err := os.Open(path)
			if err != nil {
				continue
			}
			m, _, err := readArchiveHeader(bufio.NewReaderSize(f, archiveHeaderLimit))
			f.Close()
			if err != nil {
				continue
			}
			actual, ok := projects[m.Cwd]
			if !ok {
				actual = sessionProject(m.Cwd)
				projects[m.Cwd] = actual
			}
			if actual != nil && os.SameFile(project, actual) {
				candidates = append(candidates, archiveCandidate{path, m, info})
			}
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if a.info.ModTime().Equal(b.info.ModTime()) {
			return a.path > b.path
		}
		return a.info.ModTime().After(b.info.ModTime())
	})
	return candidates, nil
}

const archiveHeaderLimit = 16 << 10

func readArchiveHeader(r *bufio.Reader) (metaJSON, int, error) {
	var m metaJSON
	// A header is small. Avoid reading a corrupt first line all the way through
	// an archive, and require a complete newline-terminated identity record.
	line, err := r.ReadSlice('\n')
	if err != nil {
		return m, 0, err
	}
	if json.Unmarshal(line, &m) != nil || m.Type != "meta" || m.ID == "" || !filepath.IsAbs(m.Cwd) {
		return m, 0, errors.New("会话存档缺少有效的首行身份记录")
	}
	return m, len(line), nil
}

// Open loads the latest nonempty archive, or returns an unpersisted draft.
// A verified archive that cannot be written is returned read-only with an error.
func Open(cwd, provider, model string) (*Session, error) {
	root, err := Root()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(root, "projects", encodeCwd(ProjectKey(cwd)))
	candidates, err := archives(root, cwd)
	if err != nil {
		return newDraft(dir, cwd, provider, model), err
	}
	for _, a := range candidates {
		if _, empty := loadItem(a); !empty {
			return openArchive(a, dir, cwd, provider, model)
		}
	}
	return newDraft(dir, cwd, provider, model), nil
}

// OpenByID opens an archive in cwd's project and retains cwd as the running
// session's working directory. A recoverable archive reports via Recovered.
func OpenByID(cwd, id, provider, model string) (*Session, error) {
	root, err := Root()
	if err != nil {
		return nil, err
	}
	candidates, err := archives(root, cwd)
	if err != nil {
		return nil, err
	}
	for _, a := range candidates {
		if a.header.ID == id {
			if _, empty := loadItem(a); empty {
				continue
			}
			dir := filepath.Join(root, "projects", encodeCwd(ProjectKey(cwd)))
			return openArchive(a, dir, cwd, provider, model)
		}
	}
	return nil, os.ErrNotExist
}

// Delete removes a verified session and its derived metadata if no writer owns it.
func Delete(cwd, id string) error {
	root, err := Root()
	if err != nil {
		return err
	}
	candidates, err := archives(root, cwd)
	if err != nil {
		return err
	}
	for _, a := range candidates {
		if a.header.ID == id {
			return deleteArchive(a)
		}
	}
	return os.ErrNotExist
}

func deleteArchive(a archiveCandidate) error {
	return withMetaLock(a.path, func(dir *os.Root) error {
		name := filepath.Base(a.path)
		f, err := dir.OpenFile(name, os.O_RDWR, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		if err := lockArchive(f); err != nil {
			return err
		}
		opened, err := f.Stat()
		if err != nil {
			return err
		}
		current, err := dir.Lstat(name)
		if err != nil {
			return err
		}
		if !current.Mode().IsRegular() || !os.SameFile(opened, current) || !os.SameFile(opened, a.info) {
			return errors.New("会话存档已被替换")
		}
		if err := dir.Remove(name); err != nil {
			return err
		}
		if err := dir.Remove(filepath.Base(metaPath(a.path))); !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	})
}

// openArchive validates identity again on the descriptor used for replay and
// append. A busy or unwritable archive can be replayed from a bounded snapshot.
func openArchive(a archiveCandidate, dir, cwd, provider, model string) (*Session, error) {
	s := &Session{ID: a.header.ID, Cwd: cwd, archiveCwd: a.header.Cwd, path: a.path, projectDir: dir,
		Provider: a.header.Provider, Model: a.header.Model}
	s.StartedAt, _ = time.Parse(time.RFC3339, a.header.StartedAt)
	if s.Provider == "" {
		s.Provider = provider
	}
	if s.Model == "" {
		s.Model = model
	}
	f, lockErr := os.OpenFile(a.path, os.O_RDWR|os.O_APPEND, 0)
	if lockErr != nil {
		f, _ = os.Open(a.path)
	} else {
		lockErr = lockArchive(f)
	}
	if f == nil {
		return s.readOnly(lockErr)
	}
	defer func() {
		if s.file == nil {
			f.Close()
		}
	}()
	info, err := f.Stat()
	if err != nil {
		return s.readOnly(err)
	}
	if !info.Mode().IsRegular() || !os.SameFile(info, a.info) {
		return s.readOnly(errors.New("会话存档已被替换"))
	}
	r := bufio.NewReaderSize(io.LimitReader(f, info.Size()), archiveHeaderLimit)
	header, headerLen, err := readArchiveHeader(r)
	if err != nil {
		return s.readOnly(err)
	}
	if header != a.header {
		return s.readOnly(errors.New("会话存档首行身份已改变"))
	}
	s.archiveEnd = int64(headerLen)
	rep, err := s.replay(r)
	s.applyReport(rep)
	if err != nil {
		return s.readOnly(err)
	}
	if s.archiveEnd != info.Size() {
		return s.readOnly(io.ErrUnexpectedEOF)
	}
	if lockErr != nil {
		return s.readOnly(lockErr)
	}
	s.file = f
	logx.Usage().Info("会话恢复", "session", s.ID, "messages", len(s.History))
	return s, nil
}

func (s *Session) readOnly(err error) (*Session, error) {
	s.writeErr = fmt.Errorf("%w: %w", ErrArchiveReadOnly, err)
	return s, s.writeErr
}
