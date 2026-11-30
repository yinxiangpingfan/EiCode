//go:build !unix

package tui

import tui "github.com/grindlemire/go-tui"

func newTerminalApp(opts ...tui.AppOption) (*tui.App, error) {
	return tui.NewApp(opts...)
}

func setBracketedPaste(bool) {}
