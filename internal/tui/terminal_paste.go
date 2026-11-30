package tui

import tui "github.com/grindlemire/go-tui"

// pasteEvent embeds the marker method of go-tui's sealed Event interface.
// Its dynamic type is distinct from a key press.
type pasteEvent struct {
	tui.KeyEvent
	text string
}
