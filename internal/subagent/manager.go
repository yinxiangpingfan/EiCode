// Package subagent manages task lifecycles, transcript archives, and role definitions.
package subagent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"eicode/internal/llm"
)

const defaultForegroundLimit = 120 * time.Second

// Options describes the task and the session that owns it.
type Options struct {
	Session, Workspace, Label, Role, Task string
	Background, SerialWrite               bool
}

// Result contains the outcome and any partial progress, even on cancellation.
type Result struct {
	Status, Text, Error, Workspace, Changes string
	Usage                                   llm.Usage
	Messages                                []llm.Message `json:",omitempty"`
}

// Record is a task snapshot. Workspace is the dispatch workspace;
// Result.Workspace may instead describe a workspace retained by the worker.
type Record struct {
	ID, Session, Role, Label, Task, Workspace string
	Started, Ended                            time.Time
	Background                                bool
	Result                                    `json:"result"`
}

// Manager owns live tasks and per-session completion delivery.
type Manager struct {
	mu      sync.Mutex
	workers sync.WaitGroup
	closed  bool
	active  map[string]*Task
	local   map[string]Record // completed records without an available archive
	writers map[string][]*Task
	pending map[string][]Record
	wake    chan struct{}
	archive string
	limit   time.Duration
}

// Task is a handle to a single run. ID is immutable. Mutable state is guarded
// by the manager mutex.
type Task struct {
	ID string

	m          *Manager
	record     Record
	ctx        context.Context
	cancel     context.CancelCauseFunc
	parent     context.Context
	unwatch    func() bool
	done       chan struct{}
	writerKey  string
	ready      chan struct{}
	waiting    bool
	abandoned  bool
	remaining  time.Duration
	timer      *time.Timer
	countingAt time.Time
}

// New creates a manager. A blank archiveDir keeps transcripts in memory only.
// Nonpositive foreground limits use the default of 120 seconds.
func New(archiveDir string, foregroundLimit time.Duration) *Manager {
	if foregroundLimit <= 0 {
		foregroundLimit = defaultForegroundLimit
	}
	if archiveDir != "" {
		if abs, err := filepath.Abs(archiveDir); err == nil {
			archiveDir = abs
		}
	}
	return &Manager{
		active: make(map[string]*Task), local: make(map[string]Record),
		writers: make(map[string][]*Task), pending: make(map[string][]Record),
		wake: make(chan struct{}, 1), archive: archiveDir, limit: foregroundLimit,
	}
}

// Start registers a task and schedules its callback once. A serialized writer
// waits for the previous writer without consuming its foreground time budget.
func (m *Manager) Start(ctx context.Context, opts Options, work func(context.Context, *Task) Result) (*Task, error) {
	if work == nil {
		return nil, errors.New("subagent work is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var key string
	if opts.SerialWrite {
		var err error
		key, err = filepath.Abs(opts.Workspace)
		if err != nil {
			return nil, fmt.Errorf("resolve subagent workspace: %w", err)
		}
		if resolved, err := filepath.EvalSymlinks(key); err == nil {
			key = resolved
		}
	}
	var root *os.Root
	if m.archive != "" {
		var err error
		root, err = openArchive(m.archive, opts.Session, true)
		if err != nil {
			return nil, fmt.Errorf("open subagent archive: %w", err)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || ctx.Err() != nil {
		if root != nil {
			root.Close()
		}
		if m.closed {
			return nil, errors.New("subagent manager is closed")
		}
		return nil, ctx.Err()
	}
	var b [16]byte
	rand.Read(b[:])
	id := hex.EncodeToString(b[:])
	workCtx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	t := &Task{
		ID: id, m: m, ctx: workCtx, cancel: cancel, done: make(chan struct{}),
		writerKey: key, remaining: m.limit,
		record: Record{
			ID: id, Session: opts.Session, Role: opts.Role, Label: opts.Label,
			Task: opts.Task, Workspace: opts.Workspace, Started: time.Now(),
			Background: opts.Background, Result: Result{Status: "queued"},
		},
	}
	if !opts.Background {
		t.parent = ctx
		t.unwatch = context.AfterFunc(ctx, func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			t.checkParentLocked()
		})
	}
	if opts.SerialWrite {
		t.ready = make(chan struct{})
		if len(m.writers[key]) == 0 {
			close(t.ready)
		}
		m.writers[key] = append(m.writers[key], t)
	}
	m.active[id] = t
	m.workers.Go(func() { t.run(work, root) })
	return t, nil
}

func (t *Task) run(work func(context.Context, *Task) Result, root *os.Root) {
	if root != nil {
		defer root.Close()
	}
	result := Result{Status: "failed", Error: "subagent exited without a result"}
	defer func() {
		if p := recover(); p != nil {
			result.Error = fmt.Sprintf("subagent panicked: %v", p)
		}
		t.finish(result, root)
	}()
	if t.ready != nil {
		select {
		case <-t.ready:
		case <-t.ctx.Done():
			result = Result{}
			return
		}
	}
	t.m.mu.Lock()
	t.checkParentLocked()
	canceled := t.ctx.Err() != nil
	if !canceled {
		t.record.Status = "running"
		t.startTimerLocked()
	}
	t.m.mu.Unlock()
	if canceled {
		result = Result{}
		return
	}
	result = work(t.ctx, t)
}

func (t *Task) finish(result Result, root *os.Root) {
	m := t.m
	m.mu.Lock()
	t.checkParentLocked()
	if cause := context.Cause(t.ctx); cause != nil {
		result.Status = "canceled"
		addResultError(&result, cause.Error())
	} else if result.Status == "" {
		result.Status = "completed"
		if result.Error != "" {
			result.Status = "failed"
		}
	}
	t.unwatchParentLocked()
	t.stopTimerLocked()
	t.cancel(nil)
	t.record.Ended = time.Now()
	t.record.Result = result
	t.record.Messages = nil
	if t.ready != nil {
		q := m.writers[t.writerKey]
		i := slices.Index(q, t)
		q = slices.Delete(q, i, i+1)
		if len(q) == 0 {
			delete(m.writers, t.writerKey)
		} else {
			m.writers[t.writerKey] = q
			if i == 0 {
				close(q[0].ready)
			}
		}
	}
	record := t.record
	m.mu.Unlock()

	result.Messages = cloneMessages(result.Messages)
	record.Result = result
	saved := false
	if root != nil {
		if err := saveRecord(root, record); err != nil {
			addResultError(&record.Result, fmt.Sprintf("archive subagent transcript: %v", err))
		} else {
			saved = true
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t.record = record
	if !saved {
		m.local[record.ID] = record
	}
	delete(m.active, record.ID)
	if record.Background && !t.abandoned {
		m.pending[record.Session] = append(m.pending[record.Session], summary(record))
		select {
		case m.wake <- struct{}{}:
		default:
		}
	}
	close(t.done)
}

func addResultError(result *Result, message string) {
	if result.Error == "" {
		result.Error = message
	} else if result.Error != message {
		result.Error += "; " + message
	}
}

func (t *Task) checkParentLocked() {
	if t.parent != nil && t.parent.Err() != nil {
		t.cancelLocked(context.Cause(t.parent))
	}
}

func (t *Task) unwatchParentLocked() {
	if t.unwatch != nil {
		t.unwatch()
		t.unwatch = nil
		t.parent = nil
	}
}

func (t *Task) cancelLocked(cause error) bool {
	if !t.record.Ended.IsZero() || t.ctx.Err() != nil {
		return false
	}
	t.cancel(cause)
	t.unwatchParentLocked()
	t.stopTimerLocked()
	return true
}

func (t *Task) startTimerLocked() {
	if t.record.Background || t.waiting || t.record.Status != "running" || t.ctx.Err() != nil {
		return
	}
	t.countingAt = time.Now()
	var timer *time.Timer
	timer = time.AfterFunc(t.remaining, func() {
		t.m.mu.Lock()
		defer t.m.mu.Unlock()
		if t.timer == timer {
			t.detachLocked()
		}
	})
	t.timer = timer
}

func (t *Task) stopTimerLocked() {
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
		t.remaining -= time.Since(t.countingAt)
	}
}

func (t *Task) detachLocked() bool {
	t.checkParentLocked()
	if t.record.Background || t.waiting || !t.record.Ended.IsZero() || t.ctx.Err() != nil {
		return false
	}
	t.record.Background = true
	t.unwatchParentLocked()
	t.stopTimerLocked()
	return true
}

// Background reports whether the task has moved to or started in the background.
func (t *Task) Background() bool {
	t.m.mu.Lock()
	defer t.m.mu.Unlock()
	return t.record.Background
}

// Detach moves the same live task to the background, unless waiting for approval.
func (t *Task) Detach() bool {
	t.m.mu.Lock()
	defer t.m.mu.Unlock()
	return t.detachLocked()
}

// SetWaiting pauses or resumes the foreground budget for user approval.
func (t *Task) SetWaiting(waiting bool) {
	t.m.mu.Lock()
	defer t.m.mu.Unlock()
	if t.waiting == waiting || t.record.Background || !t.record.Ended.IsZero() || t.ctx.Err() != nil {
		return
	}
	t.waiting = waiting
	if waiting {
		t.stopTimerLocked()
	} else {
		t.startTimerLocked()
	}
}

// Done is closed once the terminal result and archive attempt are available.
func (t *Task) Done() <-chan struct{} { return t.done }

// Result returns a snapshot; callers can wait on Done for the terminal result.
func (t *Task) Result() Result {
	t.m.mu.Lock()
	result := t.record.Result
	t.m.mu.Unlock()
	result.Messages = cloneMessages(result.Messages)
	return result
}

// Detach moves the most recently registered live foreground task in the session.
func (m *Manager) Detach(session string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	var latest *Task
	for _, t := range m.active {
		if t.record.Session != session {
			continue
		}
		t.checkParentLocked()
		if !t.record.Background && t.record.Ended.IsZero() && t.ctx.Err() == nil &&
			(latest == nil || t.record.Started.After(latest.record.Started)) {
			latest = t
		}
	}
	return latest != nil && latest.detachLocked()
}

// CancelSession leaves archival intact but discards notifications when leaving its workspace or session.
func (m *Manager) CancelSession(session string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.pending, session)
	for _, t := range m.active {
		if t.record.Session == session {
			t.abandoned = true
			t.cancelLocked(context.Canceled)
		}
	}
}

// Cancel requests cancellation of one live task owned by the supplied session.
func (m *Manager) Cancel(id, session string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.active[id]
	return t != nil && t.record.Session == session && t.cancelLocked(context.Canceled)
}

// List returns task summaries, newest first, without loading archived transcripts.
func (m *Manager) List(session string) []Record {
	byID := make(map[string]Record)
	m.mu.Lock()
	for _, t := range m.active {
		if t.record.Session == session {
			byID[t.record.ID] = summary(t.record)
		}
	}
	for id, record := range m.local {
		if record.Session == session {
			byID[id] = summary(record)
		}
	}
	m.mu.Unlock()
	if m.archive != "" {
		for _, record := range listArchive(m.archive, session) {
			byID[record.ID] = record
		}
	}
	var records []Record
	for _, record := range byID {
		records = append(records, record)
	}
	slices.SortFunc(records, func(a, b Record) int {
		if order := b.Started.Compare(a.Started); order != 0 {
			return order
		}
		return strings.Compare(a.ID, b.ID)
	})
	return records
}

// Detail returns a task and its full transcript, if the session owns it.
func (m *Manager) Detail(id, session string) (Record, error) {
	m.mu.Lock()
	record, ok := m.local[id]
	if t := m.active[id]; t != nil {
		record, ok = t.record, true
	}
	m.mu.Unlock()
	if ok && record.Session == session {
		record.Messages = cloneMessages(record.Messages)
		return record, nil
	}
	if ok || m.archive == "" || !validID(id) {
		return Record{}, fmt.Errorf("subagent task not found: %w", os.ErrNotExist)
	}
	root, err := openArchive(m.archive, session, false)
	if err != nil {
		return Record{}, err
	}
	defer root.Close()
	return readRecord(root, id, session, true)
}

func summary(record Record) Record {
	record.Messages = nil
	return record
}

// Notifications is a coalesced wake signal; Take retrieves session-specific data.
// The wake channel is not closed; the owner's lifecycle governs its consumer.
func (m *Manager) Notifications() <-chan struct{} { return m.wake }

// Take returns completed background summaries once for the supplied session.
// Archived tasks from earlier manager instances are not redelivered.
func (m *Manager) Take(session string) []Record {
	m.mu.Lock()
	defer m.mu.Unlock()
	records := m.pending[session]
	delete(m.pending, session)
	return records
}

// Close stops accepting work, cancels live tasks, and waits for them to return.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	for _, t := range m.active {
		t.cancelLocked(context.Canceled)
	}
	m.mu.Unlock()
	m.workers.Wait()
}
