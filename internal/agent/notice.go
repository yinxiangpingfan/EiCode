// notice.go 运行时补充消息注入:agent 拥有注入时机(模式节奏、git 变更、预算收尾),
// 统一生成 <system-reminder> 包裹的 user 消息,持久入历史(见 agent SPEC)。
package agent

import (
	"context"
	"sync"

	"eicode/internal/envsnap"
	"eicode/internal/llm"
	"eicode/internal/perm"
	"eicode/internal/prompts"
)

// gitWatcher tracks a fallback baseline for runs without environment history.
type gitWatcher struct {
	mu      sync.Mutex
	last    string
	enabled bool
}

func newGitWatcher(enabled bool) *gitWatcher { return &gitWatcher{enabled: enabled} }

func (w *gitWatcher) notice(ctx context.Context, cwd string, hist []llm.Message, syntheticPrefix int) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.enabled || ctx.Err() != nil {
		return ""
	}
	cur, known := envsnap.ProbeGitContext(ctx, cwd)
	if !known || ctx.Err() != nil {
		return ""
	}
	status := prompts.GitStatus(cur.Repo, cur.Branch, cur.Head, cur.Dirty)
	last, tracked := lastGitStatus(hist, syntheticPrefix)
	if !tracked {
		last = w.last
	}
	w.last = status
	if last == "" && tracked {
		return prompts.NoticeGitCurrent(status)
	}
	if last != "" && status != last {
		return prompts.NoticeGitChanged(status)
	}
	return ""
}

func (w *gitWatcher) setEnabled(v bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.enabled = v
}

func (w *gitWatcher) resetBaseline() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.last = ""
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
	if n := r.a.git.notice(ctx, r.a.tools.Cwd(), hist, r.prefixLen); n != "" {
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

func lastGitStatus(hist []llm.Message, syntheticPrefix int) (string, bool) {
	for i := len(hist) - 1; i >= max(0, syntheticPrefix); i-- {
		if m := hist[i]; m.Role == llm.RoleUser && m.Origin == llm.OriginReminder {
			if status, ok := prompts.GitReminderStatus(m.Text()); ok {
				return status, true
			}
		}
	}
	if syntheticPrefix > 0 {
		return "", true // Compaction may have replaced a newer status than the snapshot.
	}
	if len(hist) > 0 && hist[0].Origin == llm.OriginEnv {
		return prompts.EnvGitStatus(hist[0].Text()), true
	}
	return "", false
}
