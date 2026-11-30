// compact.go TUI 侧的上下文压缩:/compact 命令、压缩事件处理、分割线文案。
package tui

import (
	"context"
	"time"

	"eicode/internal/agent"
	"eicode/internal/compact"
	"eicode/internal/logx"
	"eicode/internal/store"
)

// compactDivider 分割线文案(中英混排与状态行一致)。
func compactDivider(trigger string, before, after int) string {
	label := map[string]string{
		"auto": "自动压缩", "manual": "手动压缩", "overflow": "超限紧急压缩",
	}[trigger]
	if label == "" {
		label = "上下文压缩"
	}
	if before > 0 && after >= 0 {
		return label + "(约 " + itoa(before) + " → " + itoa(after) + " token)"
	}
	return label
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// compactNow /compact [压缩说明]:空闲时手动触发一次压缩;结果经事件流返回。
// focus 为命令名之后的自由文本(已去两端空白;空 = 默认摘要指令)。
func (c *ChatApp) compactNow(focus string) {
	if c.turn != nil {
		c.setStatus("生成中,无法压缩")
		return
	}
	if c.agent == nil || c.agent.Compactor() == nil {
		c.setStatus("压缩未启用")
		return
	}
	c.setStatus("正在压缩上下文…")
	ctx, cancel := context.WithCancel(context.Background())
	c.user, c.cancel, c.canceling = "", cancel, false
	history, offset, prefix := c.session.ModelHistory()
	c.compacting = true
	c.compactOffset = offset
	c.turn = c.agent.Compact(ctx, history, focus, prefix)
}

// onCompact displays the checkpoint now, but saves in-flight checkpoints with the raw turn.
func (c *ChatApp) onCompact(ev *agent.Event) error {
	cp := ev.Compact
	if cp == nil || !cp.OK {
		return nil
	}
	after := compact.EstimateHistory(cp.Messages)
	record := store.Compact{TS: time.Now(), Trigger: string(cp.Trigger), Summary: cp.Summary,
		Before: compact.EstimateHistory(cp.Old), After: after, KeptFrom: cp.KeptFrom, Messages: cp.Messages}
	var err error
	if ev.Kind == agent.EventCompactDone {
		record.KeptFrom += c.compactOffset
		err = c.session.AppendCompact(record)
		if err != nil {
			logx.Dev().Info("压缩记录写入失败", "err", err.Error())
		}
	} else {
		c.turnCompactions = append(c.turnCompactions, record)
	}
	c.sealReply()
	c.chat.follow = true
	c.chat.append(msgView{Compact: compactDivider(record.Trigger, record.Before, record.After)})
	c.redraw()
	return err
}

// onCompactDone 手动压缩的终止事件。
func (c *ChatApp) onCompactDone(ev agent.Event) {
	c.compacting = false
	c.turn = nil
	if c.cancel != nil {
		c.cancel()
		c.cancel = nil
	}
	c.canceling = false
	switch {
	case ev.Err != nil:
		c.setStatus("压缩失败: " + clipLine(ev.Err.Error(), 60))
	case ev.Compact != nil:
		if err := c.onCompact(&ev); err != nil {
			c.setStatus("已压缩上下文，但写入会话失败: " + clipLine(err.Error(), 60))
		} else {
			c.setStatus("已压缩上下文")
		}
	default:
		c.setStatus("没有可压缩的旧历史")
	}
}
