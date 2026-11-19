package tui

import (
	"fmt"

	tui "github.com/grindlemire/go-tui"

	"eicode/internal/llm"
)

templ (c *ChatApp) Render() {
	<div class="flex-col h-full p-1 gap-1">
		// 标题栏
		<div class="flex gap-2 items-center">
			<span class="font-bold text-gradient-cyan-magenta">EiCode</span>
			<span class="font-dim">{c.title}</span>
		</div>

		// 聊天滚动区
		<div class="overflow-y-scroll scrollbar-hidden grow border-single border-cyan p-1" ref={c.feed}
			scrollOffset={0, c.scrollY.Get()}>
			for i, m := range c.msgs.Get() {
				if m.Role == llm.RoleUser {
					<div class="flex-col gap-0 mb-1">
						<span class="text-green font-bold">你</span>
						<span class="pl-1">{m.Text}</span>
					</div>
				} else {
					<div class="flex-col gap-0 mb-1">
						<span class="text-cyan font-bold">EiCode</span>
						if m.Thinking != "" {
							if m.Collapsed {
								<button class="font-dim" onActivate={func(){ c.toggleThinking(i) }}>
									{thinkingLabel(m)}
								</button>
							} else {
								<div class="flex-col pl-1">
									<span class="font-dim italic">{m.Thinking}</span>
								</div>
							}
						}
						if m.Text != "" {
							<markdown source={m.Text} width={c.mdWidth()} />
						}
						if m.Streaming && m.Text == "" && m.Thinking == "" {
							<span class="font-dim">…</span>
						}
						if m.Err != "" {
							<span class="text-red">{m.Err}</span>
						}
					</div>
				}
			}
		</div>

		// 输入区
		<textarea value={c.inputText} placeholder="输入问题,Enter 发送"
			maxHeight={8} border={tui.BorderRounded} onSubmit={c.handleSubmit} autoFocus={true} class="w-full" />

		// 状态行
		<div class="flex gap-2">
			<span class="font-dim">{c.status.Get()}</span>
			<span class="grow"></span>
			<span class="font-dim">Enter 发送 · Ctrl+J 换行 · Ctrl+C 中断/退出 · Ctrl+T 思考 · /new /exit</span>
		</div>
	</div>
}

func thinkingLabel(m msgView) string {
	if m.ThinkMS > 0 {
		return fmt.Sprintf("✻ 思考了 %s", formatDur(m.ThinkMS))
	}
	return "✻ 思考"
}

func formatDur(ms int64) string {
	s := float64(ms) / 1000
	if s < 60 {
		return fmt.Sprintf("%.1fs", s)
	}
	return fmt.Sprintf("%dm%ds", int(s)/60, int(s)%60)
}
