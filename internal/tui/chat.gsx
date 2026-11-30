package tui

import tui "github.com/grindlemire/go-tui"

templ (c *chatFrame) Render() {
	<div class="flex-col h-full p-1 gap-1">
		<div class="flex gap-2 items-center" height={1}>
			<span class="font-bold text-gradient-cyan-magenta">EiCode</span>
			<span class="font-dim">{c.title()}</span>
		</div>
		@c.panel
		if c.completions != nil {
			@c.completions
		}
		@c.editor
		<div class="font-dim" height={1}>{c.statusText}</div>
	</div>
}
