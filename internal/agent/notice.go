// notice.go 运行时补充消息注入:agent 拥有注入时机(模式节奏、git 变更、预算收尾),
// 统一生成 <system-reminder> 包裹的 user 消息,持久入历史(见 agent SPEC)。
package agent

import (
	"context"
	"strings"
	"sync"

	"eicode/internal/envsnap"
	"eicode/internal/llm"
	"eicode/internal/perm"
	"eicode/internal/prompts"
)

// gitWatcher 跨轮跟踪已告知模型的 git 状态;首次探测只建立基线不补发。
// Agent 单实例顺序复用(TUI 同一时间只有一轮),锁仅作防御。
type gitWatcher struct {
	mu      sync.Mutex
	last    *envsnap.GitState
	enabled bool
}

func newGitWatcher(enabled bool) *gitWatcher { return &gitWatcher{enabled: enabled} }

// notice 探测当前 git 状态;相对上次已知状态发生变化时返回补发文本,否则空串。
func (w *gitWatcher) notice(ctx context.Context, cwd string, needsGitStatus bool) string {
	if !w.isEnabled() || ctx.Err() != nil {
		return ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	cur := envsnap.ProbeGitContext(ctx, cwd)
	if ctx.Err() != nil {
		return ""
	}
	last := w.last
	w.last = &cur
	if needsGitStatus {
		return prompts.NoticeGitResolved(cur.Repo, cur.Branch, cur.Head, cur.Dirty)
	}
	if last != nil && !cur.Same(*last) {
		return prompts.NoticeGitChanged(cur.Repo, cur.Branch, cur.Head, cur.Dirty)
	}
	return ""
}

func (w *gitWatcher) isEnabled() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.enabled
}

func (w *gitWatcher) setEnabled(v bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.enabled = v
}

func (w *gitWatcher) setBaseline(g envsnap.GitState) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.last = &g
}

func (w *gitWatcher) resetBaseline() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.last = nil
}

// reminderMessage 构造一条持久化的补充消息。
func reminderMessage(text string) llm.Message {
	return llm.Message{
		Role:   llm.RoleUser,
		Origin: llm.OriginReminder,
		Blocks: []llm.Block{{Kind: llm.BlockText, Text: text}},
	}
}

// planReminderText 按 Plan 模式内用户轮次选择完整/精简提醒文本。
func planReminderText(turn int) string {
	if turn <= 1 || (turn-1)%5 == 0 {
		return prompts.Reminder(prompts.NoticePlanFull)
	}
	return prompts.Reminder(prompts.NoticePlanMinimal)
}

// injectTurnNotices 轮首注入:在末条用户输入后追加本轮的补充消息
// (Plan 节奏提醒、git 变更补发)。追加式增长,不破坏前缀缓存。
func (r *runner) injectTurnNotices(ctx context.Context, hist []llm.Message) []llm.Message {
	var texts []string
	if r.mode == perm.ModePlan {
		texts = append(texts, planReminderText(r.planTurns))
	}
	if n := r.a.git.notice(ctx, r.a.tools.Cwd(), needsGitStatus(hist)); n != "" {
		texts = append(texts, prompts.Reminder(n))
	}
	// MCP server 集合变化(晚连上、被移除):只告知变化的 server,工具名靠脚本里的查找函数。
	if n := r.a.mcpNotice(); n != "" {
		texts = append(texts, prompts.Reminder(n))
	}
	for _, t := range texts {
		hist = append(hist, reminderMessage(t))
	}
	return hist
}

func needsGitStatus(hist []llm.Message) bool {
	if len(hist) == 0 || hist[0].Origin != llm.OriginEnv ||
		!strings.Contains(hist[0].Text(), "\n"+prompts.EnvGitUnknown+"\n") {
		return false
	}
	for _, m := range hist[1:] {
		if m.Origin == llm.OriginReminder && prompts.IsGitResolution(m.Text()) {
			return false
		}
	}
	return true
}
