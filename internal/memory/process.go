package memory

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"time"

	"eicode/internal/filelock"
	"gopkg.in/yaml.v3"
)

const (
	memoryLockName  = "memory.lock"
	memoryStateName = "memory-state.json"
	memoryLockWait  = time.Second
)

type scopeStates struct {
	user, project         *os.Root
	userLock, projectLock *os.File
}

func (s *Store) lockScopes(ctx context.Context, project bool) (*scopeStates, error) {
	ctx, cancel := context.WithTimeout(ctx, memoryLockWait)
	defer cancel()
	var states scopeStates
	var err error
	states.user, states.userLock, err = s.lockScope(ctx, ScopeUser)
	if err == nil && project {
		err = s.lockProject(ctx, &states)
	}
	if err != nil {
		states.close()
		return nil, err
	}
	return &states, nil
}

func (s *Store) lockScope(ctx context.Context, sc Scope) (*os.Root, *os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	root, err := s.openScopeBase(sc, true)
	if err != nil {
		return nil, nil, err
	}
	lock, err := filelock.Open(ctx, root, memoryLockName)
	if err != nil {
		root.Close()
		return nil, nil, fmt.Errorf("获取 %s 记忆锁: %w", sc, err)
	}
	return root, lock, nil
}

func (s *Store) lockProject(ctx context.Context, states *scopeStates) error {
	project, err := s.openScopeBase(ScopeProject, true)
	if err != nil {
		return err
	}
	userInfo, userErr := states.user.Stat(".")
	projectInfo, projectErr := project.Stat(".")
	if err := errors.Join(userErr, projectErr); err != nil {
		project.Close()
		return err
	}
	if os.SameFile(userInfo, projectInfo) {
		project.Close()
		states.project = states.user
		return nil
	}
	lock, err := filelock.Open(ctx, project, memoryLockName)
	if err != nil {
		project.Close()
		return fmt.Errorf("获取 %s 记忆锁: %w", ScopeProject, err)
	}
	states.project, states.projectLock = project, lock
	return nil
}

func (l *scopeStates) close() {
	if l.projectLock != nil {
		l.projectLock.Close()
		l.project.Close()
	}
	if l.userLock != nil {
		l.userLock.Close()
		l.user.Close()
	}
}

func (l *scopeStates) base(sc Scope) *os.Root {
	if sc == ScopeProject {
		return l.project
	}
	return l.user
}

type scopeRevision struct {
	Revision uint64 `json:"revision"`
	Cleared  uint64 `json:"cleared,omitempty"`
}

func readRevision(base *os.Root) (scopeRevision, error) {
	var state scopeRevision
	raw, _, err := readRegular(base, memoryStateName)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	if err := json.Unmarshal(raw, &state); err != nil || state.Revision == 0 || state.Cleared > state.Revision {
		return state, fmt.Errorf("%s 中的记忆版本无效", memoryStateName)
	}
	return state, nil
}

func advanceRevision(base *os.Root, state scopeRevision, clear bool) error {
	if state.Revision == ^uint64(0) {
		return fmt.Errorf("记忆版本已达上限")
	}
	state.Revision++
	if clear {
		state.Cleared = state.Revision
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return atomicWrite(base, memoryStateName, raw, false)
}

type memorySettings struct {
	Settings
	fingerprint string
}

func loadSettings(base *os.Root) (memorySettings, error) {
	raw, info, err := readRegular(base, settingsName)
	if errors.Is(err, os.ErrNotExist) {
		return memorySettings{}, nil
	}
	if err != nil {
		return memorySettings{}, err
	}
	var st Settings
	if yaml.Unmarshal(raw, &st) != nil {
		st = Settings{}
	}
	return memorySettings{Settings: st, fingerprint: fmt.Sprintf("%d:%x", info.ModTime().UnixNano(), sha256.Sum256(raw))}, nil
}

type resetStamp struct {
	settings                string
	userClear, projectClear uint64
}

// currentReset reads the small, atomically replaced control files for queued turns.
func (s *Store) currentReset(project bool) (resetStamp, bool, error) {
	st, user, err := s.readControl(ScopeUser)
	stamp := resetStamp{settings: st.fingerprint, userClear: user.Cleared}
	if err == nil && project {
		var state scopeRevision
		_, state, err = s.readControl(ScopeProject)
		stamp.projectClear = state.Cleared
	}
	return stamp, st.IsEnabled(), err
}

func (s *Store) readControl(sc Scope) (memorySettings, scopeRevision, error) {
	var st memorySettings
	var revision scopeRevision
	base, err := s.openScopeBase(sc, false)
	if errors.Is(err, os.ErrNotExist) {
		return st, revision, nil
	}
	if err != nil {
		return st, revision, err
	}
	defer base.Close()
	if sc == ScopeUser {
		st, err = loadSettings(base)
		if err != nil {
			return st, revision, err
		}
	}
	revision, err = readRevision(base)
	return st, revision, err
}

func (l *scopeStates) revisions(st memorySettings) (map[Scope]scopeRevision, resetStamp, error) {
	user, err := readRevision(l.user)
	if err != nil {
		return nil, resetStamp{}, err
	}
	revisions := map[Scope]scopeRevision{ScopeUser: user}
	stamp := resetStamp{settings: st.fingerprint, userClear: user.Cleared}
	if l.project != nil {
		project, err := readRevision(l.project)
		if err != nil {
			return nil, resetStamp{}, err
		}
		revisions[ScopeProject] = project
		stamp.projectClear = project.Cleared
	}
	return revisions, stamp, nil
}

type extractionSnapshot struct {
	versions map[Scope]uint64
	notes    map[Scope][]Note
	reset    resetStamp
}

func (s *Store) snapshot(ctx context.Context, scopes []Scope, collectNotes bool) (extractionSnapshot, error) {
	includeProject := false
	for _, sc := range scopes {
		if s.Dir(sc) == "" {
			return extractionSnapshot{}, fmt.Errorf("%s 记忆目录不可用", sc)
		}
		includeProject = includeProject || sc == ScopeProject
	}
	locks, err := s.lockScopes(ctx, includeProject)
	if err != nil {
		return extractionSnapshot{}, err
	}
	defer locks.close()
	st, err := loadSettings(locks.user)
	if err != nil {
		return extractionSnapshot{}, err
	}
	if collectNotes && !st.IsEnabled() {
		return extractionSnapshot{}, ErrDisabled
	}
	revisions, stamp, err := locks.revisions(st)
	if err != nil {
		return extractionSnapshot{}, err
	}
	out := extractionSnapshot{
		versions: make(map[Scope]uint64, len(scopes)),
		notes:    make(map[Scope][]Note, len(scopes)),
		reset:    stamp,
	}
	for _, sc := range scopes {
		version, notes, err := snapshotScope(ctx, sc, locks.base(sc), st, revisions[sc], collectNotes)
		if err != nil {
			return extractionSnapshot{}, err
		}
		out.versions[sc], out.notes[sc] = version, notes
	}
	return out, nil
}

func snapshotScope(ctx context.Context, sc Scope, base *os.Root, st memorySettings, state scopeRevision, collectNotes bool) (uint64, []Note, error) {
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s:%q:%d:%s\n", sc, base.Name(), state.Revision, st.fingerprint)
	root, err := openChildDir(base, "memory", false)
	if errors.Is(err, os.ErrNotExist) {
		return versionToken(h), nil, nil
	}
	if err != nil {
		return 0, nil, err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return 0, nil, err
	}
	var notes []Note
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return 0, nil, err
		}
		file := entry.Name()
		if _, ok := noteName(file); !ok || !entry.Type().IsRegular() {
			continue
		}
		f, _, err := openRegular(root, file)
		if err != nil {
			return 0, nil, err
		}
		content := sha256.New()
		var raw []byte
		if collectNotes {
			raw, err = io.ReadAll(io.TeeReader(f, content))
		} else {
			_, err = io.Copy(content, f)
		}
		f.Close()
		if err != nil {
			return 0, nil, err
		}
		fmt.Fprintf(h, "%s:%x\n", file, content.Sum(nil))
		if collectNotes {
			note, err := parseScopedNote(root, sc, file, raw)
			if err == nil {
				note.Body = ""
				notes = append(notes, note)
			}
		}
	}
	return versionToken(h), notes, nil
}

func versionToken(h hash.Hash) uint64 {
	return max(1, binary.BigEndian.Uint64(h.Sum(nil)))
}
