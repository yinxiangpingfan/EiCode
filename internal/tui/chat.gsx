package tui

import tui "github.com/grindlemire/go-tui"

templ (c *chatFrame) Render() {
	<div class="flex-col h-full p-1 gap-1">
		<div class="flex gap-2 items-center" height={1}>
			<span class="font-bold text-gradient-cyan-magenta">EiCode</span>
			<span class="font-dim">{c.title()}</span>
		</div>
		@c.panel
		if len(c.completionRows()) > 0 {
			<div class="flex-col" id="completions">
				for _, row := range c.completionRows() {
					<span class="font-dim">{row}</span>
				}
			</div>
		}
		@c.editor
		<div class="font-dim" height={1}>{c.status.Get()}</div>
	</div>
}
