// hook.go Hook 规则引擎:两层 hooks.yaml 的加载与重载、按事件索引规则、Fire 的同步/后台两条
// 路径、拒绝判定(多规则合并)、once 计数、投递队列与运行记录。动作执行与渲染见 exec.go / render.go。
package hook

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// Options 引擎装配选项。
type Options struct {
	Trusted  func() bool // 项目是否已 /trust;未信任时项目级文件整体忽略(可为 nil = 永不信任)
	SpillDir string      // 注入正文超限时的完整文本落盘目录(空 = 只截断不落盘)
}

// Outcome 一次 Fire 的同步结果;后台事件(app_start/session_start)总返回零值。
type Outcome struct {
	Deny    bool
	RuleIDs []string // reject 的规则,按声明顺序
	Reason  string   // 去重后拼接的拒绝原因(≤2 KiB)
	Runs    []Run    // 同步动作的运行记录
}

// Run 一次 hook 运行的记录(供 TUI 一行展示与日志)。
type Run struct {
	RuleID    string
	Event     Event
	Actions   string // 动作类型,如 command+http
	ElapsedMS int64
	Status    string // ok | failed | denied
	Output    string // stdout/stderr 摘要(≤2 KiB)
}

// Reminder 待注入的正文;触发方在请求边界以 system-reminder 注入。
type Reminder struct {
	RuleID string
	Event  Event
	Text   string
}

const (
	statusOK     = "ok"
	statusFailed = "failed"
	statusDenied = "denied"
)

// asyncLimit 每会话的异步并发上限,超出排队。
const asyncLimit = 8

type engineSnapshot struct {
	cwd     string
	paths   Paths
	user    *layer
	project *layer
	byEvent map[Event][]*rule // 用户级在前、项目级在后
}

// Engine 规则引擎。零值不可用,经 New 构造。
type Engine struct {
	opts Options

	loadMu                sync.Mutex // 串行化 Reload / Rebind，避免较慢的旧重载覆盖新工作区快照
	mu                    sync.RWMutex
	snap                  *engineSnapshot
	runSink               func(Run)
	onReloadBeforePublish func() // 仅用于单元测试模拟加载完成前触发 Fire 的并发窗口

	qMu       sync.Mutex
	queue     []Reminder
	onceDone  map[string]map[string]bool // 会话 id → 规则 id
	startupWG sync.WaitGroup
	startupCh chan struct{} // 最近一次启动期事件完成时关闭;nil = 没有在途的
	startupAt time.Time     // 在途启动期事件的等待上限
	spillSeq  atomic.Int64

	asyncSem chan struct{}
}

// New 构造并加载两层文件;加载错误记在 Summaries 里,不阻止构造。
func New(cwd string, paths Paths, opts Options) *Engine {
	e := &Engine{
		opts: opts,
		snap: &engineSnapshot{
			cwd:     cwd,
			paths:   paths,
			user:    &layer{name: "user", path: paths.User},
			project: &layer{name: "project", path: paths.Project},
			byEvent: map[Event][]*rule{},
		},
		asyncSem: make(chan struct{}, asyncLimit),
		onceDone: map[string]map[string]bool{},
	}
	e.Reload()
	return e
}

// Fork shares the immutable rule snapshot, but isolates reminders, startup state and once counts.
func (e *Engine) Fork(cwd string) *Engine {
	if e == nil {
		return nil
	}
	e.mu.RLock()
	snap := *e.snap
	e.mu.RUnlock()
	snap.cwd = cwd
	return &Engine{opts: e.opts, snap: &snap, asyncSem: e.asyncSem, onceDone: map[string]map[string]bool{}}
}

// Cwd 返回当前 hook 命令执行工作目录。
func (e *Engine) Cwd() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.snap.cwd
}

// Rebind 动态切换 hook 命令执行目录与项目级 hooks.yaml 路径，加载完毕后将目录与规则索引作为单一快照原子发布；
// 投递队列与 once 计数保留。
func (e *Engine) Rebind(cwd, projectDir string) {
	e.loadMu.Lock()
	defer e.loadMu.Unlock()
	e.mu.RLock()
	paths := e.snap.paths
	e.mu.RUnlock()
	if projectDir != "" {
		paths.Project = filepath.Join(projectDir, ".eicode", "hooks.yaml")
	} else {
		paths.Project = ""
	}
	e.loadAndPublishLocked(cwd, paths)
}

// Reload 重新加载两层文件(启动、/trust、Worktree 切换与 /hooks reload 时调用);投递队列与 once 计数保留。
func (e *Engine) Reload() {
	e.loadMu.Lock()
	defer e.loadMu.Unlock()
	e.mu.RLock()
	cwd := e.snap.cwd
	paths := e.snap.paths
	e.mu.RUnlock()
	e.loadAndPublishLocked(cwd, paths)
}

func (e *Engine) loadAndPublishLocked(cwd string, paths Paths) {
	ids := map[string]string{}
	user := loadLayer(paths.User, "user", ids)
	var project *layer
	if e.trusted() && paths.Project != "" {
		project = loadLayer(paths.Project, "project", ids)
	} else {
		project = &layer{name: "project", path: paths.Project}
	}
	idx := map[Event][]*rule{}
	for _, r := range append(append([]*rule{}, user.rules...), project.rules...) {
		idx[r.Event] = append(idx[r.Event], r)
	}
	if e.onReloadBeforePublish != nil {
		e.onReloadBeforePublish()
	}
	next := &engineSnapshot{
		cwd:     cwd,
		paths:   paths,
		user:    user,
		project: project,
		byEvent: idx,
	}
	e.mu.Lock()
	e.snap = next
	e.mu.Unlock()
}

func (e *Engine) trusted() bool { return e.opts.Trusted != nil && e.opts.Trusted() }

// Summaries 两层的状态(user 在前),供 /hooks 与启动提示。
func (e *Engine) Summaries() []LayerSummary {
	e.mu.RLock()
	snap := e.snap
	e.mu.RUnlock()
	return []LayerSummary{e.summary(snap.user), e.summary(snap.project)}
}

func (e *Engine) summary(l *layer) LayerSummary {
	s := LayerSummary{Name: l.name, Path: l.path, Rules: len(l.rules), Loaded: l.loaded, Exists: fileExists(l.path)}
	if l.err != nil {
		s.Err = l.err.Error()
	}
	if l.name == "project" && s.Exists && !e.trusted() {
		s.Ignored, s.Loaded = true, false
	}
	return s
}

// LoadErrors 两层最近的加载错误(空 = 无;被忽略的项目级文件不算),供启动时在转录区提示。
func (e *Engine) LoadErrors() []string {
	var out []string
	for _, s := range e.Summaries() {
		if s.Err != "" && !s.Ignored {
			out = append(out, s.Err)
		}
	}
	return out
}

// SetRunSink 设置异步完成与后台事件的运行记录接收方(可为 nil)。
func (e *Engine) SetRunSink(fn func(Run)) {
	e.mu.Lock()
	e.runSink = fn
	e.mu.Unlock()
}

// RulesFor 事件上的规则数(测试与 /hooks 用)。
func (e *Engine) RulesFor(ev Event) int {
	e.mu.RLock()
	snap := e.snap
	e.mu.RUnlock()
	return len(snap.byEvent[ev])
}

// Fire 触发一个事件。app_start 与 session_start 在后台执行、立即返回零值;
// 其余事件同步执行动作并返回拒绝判定与运行记录;注入正文一律进投递队列。
func (e *Engine) Fire(ctx context.Context, ev Event, c Context) Outcome {
	if c == nil {
		c = Context{}
	}
	c["event"] = string(ev)
	for k, v := range c { // 带 String() 的类型(如 Event)统一成字符串,比较与模板才一致
		if s, ok := v.(fmt.Stringer); ok {
			if _, isStr := v.(string); !isStr {
				c[k] = s.String()
			}
		}
	}
	e.mu.RLock()
	snap := e.snap
	e.mu.RUnlock()
	rules := snap.byEvent[ev]
	cwd := snap.cwd
	if len(rules) == 0 {
		return Outcome{}
	}
	if ev == AppStart || ev == SessionStart {
		e.fireBackground(ctx, ev, c, rules, cwd)
		return Outcome{}
	}
	return e.fireSync(ctx, ev, c, rules, cwd)
}

// fireBackground 后台跑启动期事件:记在途数与等待上限(各规则同步动作的缺省/显式超时的最大值),
// TakeReminders 在首次请求前等它们完成。运行记录经 sink 投递。
func (e *Engine) fireBackground(ctx context.Context, ev Event, c Context, rules []*rule, cwd string) {
	bg := context.WithoutCancel(ctx)
	wait := time.Duration(0)
	for _, r := range rules {
		if r.If != nil && !r.If.eval(c) {
			continue
		}
		for _, a := range r.Actions {
			if !a.Async && a.timeout(r, ev) > wait {
				wait = a.timeout(r, ev)
			}
		}
	}
	ch := make(chan struct{})
	e.qMu.Lock()
	e.startupWG.Add(1)
	e.startupCh = ch
	if deadline := time.Now().Add(wait); deadline.After(e.startupAt) {
		e.startupAt = deadline
	}
	e.qMu.Unlock()
	go func() {
		defer close(ch)
		defer e.startupWG.Done()
		for _, run := range e.fireSync(bg, ev, c, rules, cwd).Runs { // 后台事件没有调用方接收 Outcome,记录经 sink 投递
			e.emit(run)
		}
	}()
}

// fireSync 顺序执行命中规则的动作,汇总拒绝与运行记录。
func (e *Engine) fireSync(ctx context.Context, ev Event, c Context, rules []*rule, cwd string) Outcome {
	var out Outcome
	seen := map[string]bool{}
	for _, r := range rules {
		if r.If != nil && !r.If.eval(c) {
			continue
		}
		if r.Once {
			if e.onceFired(c, r) {
				continue
			}
			e.markOnce(c, r)
		}
		if r.Reject {
			out.Deny = true
			out.RuleIDs = append(out.RuleIDs, r.ID)
			if !seen[r.Reason] {
				seen[r.Reason] = true
				if out.Reason != "" {
					out.Reason += "；"
				}
				out.Reason += r.Reason
			}
		}
		for _, a := range r.Actions {
			if a.Async {
				e.runAsync(ctx, ev, c, r, a, cwd)
				continue
			}
			run := e.runAction(ctx, ev, c, r, a, cwd)
			if r.Reject {
				run.Status = statusDenied
			}
			out.Runs = append(out.Runs, run) // 同步记录交给触发方(agent 经 EventHook 交给 TUI),不走 sink
			logRun(run)
		}
		// 只拦截、没有动作的规则也要留一条记录,转录区才看得到这次拒绝
		if r.Reject && len(r.Actions) == 0 {
			run := Run{RuleID: r.ID, Event: ev, Status: statusDenied}
			out.Runs = append(out.Runs, run)
			logRun(run)
		}
	}
	out.Reason = clip(out.Reason, 2<<10)
	return out
}

// runAsync 异步动作:并发上限 8,超出排队;运行记录经 sink 投递,注入正文进队列。
func (e *Engine) runAsync(ctx context.Context, ev Event, c Context, r *rule, a *action, cwd string) {
	bg := context.WithoutCancel(ctx)
	e.asyncSem <- struct{}{}
	go func() {
		defer func() { <-e.asyncSem }()
		e.emit(e.runAction(bg, ev, c, r, a, cwd))
	}()
}

// emit 运行记录:写日志,交给 sink(异步完成与后台事件的记录由此到 TUI)。
func (e *Engine) emit(run Run) {
	logRun(run)
	e.mu.RLock()
	fn := e.runSink
	e.mu.RUnlock()
	if fn != nil {
		fn(run)
	}
}

// TakeReminders 取走到期的注入正文。有在途的启动期事件时先等它完成——最多等到各动作的
// 超时上限或 ctx 结束;之后只排空队列。
func (e *Engine) TakeReminders(ctx context.Context) []Reminder {
	e.waitStartup(ctx)
	e.qMu.Lock()
	out := e.queue
	e.queue = nil
	e.qMu.Unlock()
	return out
}

func (e *Engine) waitStartup(ctx context.Context) {
	e.qMu.Lock()
	ch, deadline := e.startupCh, e.startupAt
	e.qMu.Unlock()
	if ch == nil {
		return
	}
	select {
	case <-ch:
	case <-ctx.Done():
	case <-time.After(time.Until(deadline)):
	}
}

// PendingReminders 队列里未取走的正文数(测试用)。
func (e *Engine) PendingReminders() int {
	e.qMu.Lock()
	defer e.qMu.Unlock()
	return len(e.queue)
}

func (e *Engine) enqueue(rm Reminder) {
	e.qMu.Lock()
	e.queue = append(e.queue, rm)
	e.qMu.Unlock()
}

func sessionKey(c Context) string {
	s, _ := c["session_id"].(string)
	return s
}

func (e *Engine) onceFired(c Context, r *rule) bool {
	e.qMu.Lock()
	defer e.qMu.Unlock()
	return e.onceDone[sessionKey(c)][r.ID]
}

func (e *Engine) markOnce(c Context, r *rule) {
	e.qMu.Lock()
	defer e.qMu.Unlock()
	k := sessionKey(c)
	if e.onceDone[k] == nil {
		e.onceDone[k] = map[string]bool{}
	}
	e.onceDone[k][r.ID] = true
}

// defaultTimeout 事件的缺省超时:工具路径 10 秒,app_exit 1 秒,其他同步 30 秒,异步 60 秒。
func defaultTimeout(ev Event, async bool) time.Duration {
	if async {
		return 60 * time.Second
	}
	switch ev {
	case PreToolUse, PostToolUse:
		return 10 * time.Second
	case AppExit:
		return time.Second
	}
	return 30 * time.Second
}

func (a *action) timeout(r *rule, ev Event) time.Duration {
	if a.Timeout > 0 {
		return a.Timeout
	}
	if r.Timeout > 0 {
		return r.Timeout
	}
	return defaultTimeout(ev, a.Async)
}

func fileExists(p string) bool { return p != "" && exists(p) }
