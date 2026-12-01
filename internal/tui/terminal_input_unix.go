//go:build unix

package tui

import (
	"bytes"
	"errors"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tui "github.com/grindlemire/go-tui"
	"golang.org/x/sys/unix"
)

const (
	mousePrefix     = "\x1b[<"
	escapeReadLimit = 64
	escapeJoinWait  = 15 * time.Millisecond
	pasteIdleWait   = time.Second
	pasteStart      = "\x1b[200~"
	pasteEnd        = "\x1b[201~"
)

var (
	mouseReport   = regexp.MustCompile(`\x1b\[<([0-9]+);[0-9]+;[0-9]+[Mm]`)
	pasteNewlines = strings.NewReplacer("\r\n", "\n", "\r", "\n")
)

func newTerminalApp(opts ...tui.AppOption) (*tui.App, error) {
	input, err := newTerminalInput(os.Stdin)
	if err != nil {
		return nil, err
	}
	hooks := []tui.AppOption{
		tui.WithOnSuspend(func() { setBracketedPaste(false) }),
		tui.WithOnResume(func() { setBracketedPaste(true) }),
	}
	app, err := tui.NewAppWithReader(input, append(hooks, opts...)...)
	if err != nil {
		input.Close()
	}
	return app, err
}

func setBracketedPaste(enabled bool) {
	mode := "\x1b[?2004l"
	if enabled {
		mode = "\x1b[?2004h"
	}
	_, _ = os.Stdout.WriteString(mode)
}

// terminalInput handles bracketed paste and filters horizontal mouse reports.
// Keyboard, Unicode, and supported mouse reports still use go-tui's decoder.
type terminalInput struct {
	source          int
	decode          tui.EventReader
	decodeIn        *os.File
	decodeOut       *os.File
	wakeIn, wakeOut *os.File
	wakeFD          int
	closed, waking  atomic.Bool
	mu              sync.Mutex
	buf             [256]byte
	raw             []byte // unprocessed part of buf, held while earlier events drain
	readahead       []byte // bytes to decode after paste recovery
	pending         int    // incomplete sequence at the start of buf
	joinUntil       time.Time
	trailingEscapes int
	pasting         bool
	recovery        *pasteRecovery
	lastRead        time.Time
	paste           strings.Builder
}

type pasteRecovery struct {
	bytes         []byte
	replayFrom    int  // bytes kept only to complete a delimiter
	newStartFrom  int  // bytes from inside the old paste cannot start a fresh one
	prefixExpired bool // the retained prefix has already used its recovery window
	suspectAt     int  // first tentative delimiter, or -1 before quarantine
	until         time.Time
}

var _ tui.InterruptibleReader = (*terminalInput)(nil)

func newTerminalInput(stdin *os.File) (*terminalInput, error) {
	in, out, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	decode, err := tui.NewEventReader(in)
	if err != nil {
		in.Close()
		out.Close()
		return nil, err
	}
	wakeIn, wakeOut, err := os.Pipe()
	if err != nil {
		decode.Close()
		in.Close()
		out.Close()
		return nil, err
	}
	return &terminalInput{
		source: int(stdin.Fd()), decode: decode, decodeIn: in, decodeOut: out,
		wakeIn: wakeIn, wakeOut: wakeOut, wakeFD: int(wakeIn.Fd()),
	}, nil
}

func (*terminalInput) EnableInterrupt() error { return nil }

func (r *terminalInput) Interrupt() error {
	if !r.waking.CompareAndSwap(false, true) {
		return nil
	}
	if _, err := r.wakeOut.Write([]byte{1}); err != nil {
		r.waking.Store(false)
		return err
	}
	return nil
}

func (r *terminalInput) Close() error {
	if r.closed.Swap(true) {
		return nil
	}
	_ = r.Interrupt()
	r.mu.Lock()
	defer r.mu.Unlock()
	return errors.Join(r.decode.Close(), r.decodeIn.Close(), r.decodeOut.Close(), r.wakeIn.Close(), r.wakeOut.Close())
}

func (r *terminalInput) PollEvent(timeout time.Duration) (tui.Event, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var deadline time.Time
	if timeout >= 0 {
		deadline = time.Now().Add(timeout)
	}
	for !r.closed.Load() {
		if ev, ok := r.decode.PollEvent(0); ok {
			return ev, true
		}
		if r.trailingEscapes > 0 {
			r.trailingEscapes--
			if _, err := r.decodeOut.Write([]byte{'\x1b'}); err != nil {
				return nil, false
			}
			continue
		}
		if len(r.raw) != 0 {
			ev, err := r.consumeRaw()
			if err != nil {
				return nil, false
			}
			if ev != nil {
				return ev, true
			}
			continue
		}
		if len(r.readahead) != 0 {
			n := copy(r.buf[r.pending:], r.readahead)
			r.raw = r.buf[:r.pending+n]
			r.pending = 0
			if n == len(r.readahead) {
				r.readahead = nil
			} else {
				r.readahead = r.readahead[n:]
			}
			continue
		}
		now := time.Now()
		until := deadline
		var inputDeadline time.Time
		switch {
		case r.recovery != nil:
			inputDeadline = r.recovery.until
		case r.pasting:
			inputDeadline = r.lastRead.Add(pasteIdleWait)
		case r.pending != 0:
			inputDeadline = r.joinUntil
		}
		if !inputDeadline.IsZero() && (until.IsZero() || inputDeadline.Before(until)) {
			until = inputDeadline
		}
		ms := -1
		if !until.IsZero() {
			ms = int(min(1<<31-1, max(0, until.Sub(now)+time.Millisecond-1)/time.Millisecond))
		}
		fds := [2]unix.PollFd{
			{Fd: int32(r.source), Events: unix.POLLIN},
			{Fd: int32(r.wakeFD), Events: unix.POLLIN},
		}
		if _, err := unix.Poll(fds[:], ms); err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return nil, false
		}
		if fds[1].Revents&unix.POLLIN != 0 {
			var wake [1]byte
			_, _ = r.wakeIn.Read(wake[:])
			r.waking.Store(false)
			return nil, false
		}
		if r.closed.Load() {
			return nil, false
		}
		if fds[0].Revents&unix.POLLIN == 0 {
			if inputDeadline.IsZero() || time.Now().Before(inputDeadline) {
				return nil, false
			}
			switch {
			case r.recovery != nil:
				r.expireRecovery()
			case r.pasting:
				r.expirePaste()
			default:
				if _, err := r.decodeOut.Write(r.buf[:r.pending]); err != nil {
					return nil, false
				}
				r.pending = 0
			}
			continue
		}
		n, err := unix.Read(r.source, r.buf[r.pending:])
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil || n == 0 {
			return nil, false
		}
		r.lastRead = time.Now()
		input := r.buf[:r.pending+n]
		fresh := input[r.pending:]
		if r.pasting && !r.lastRead.Before(inputDeadline) && !bytes.HasPrefix(input, []byte(pasteEnd)) {
			r.expirePaste()
		}
		if r.recovery != nil {
			r.collectLatePaste(fresh)
			continue
		}
		r.raw = input
		r.pending = 0
	}
	return nil, false
}

func (r *terminalInput) expirePaste() {
	r.resetPaste()
	r.recovery = &pasteRecovery{
		bytes: bytes.Clone(r.buf[:r.pending]), replayFrom: r.pending, newStartFrom: r.pending, suspectAt: -1,
	}
	r.pending = 0
}

// Keep the next burst together long enough to identify a late closing marker.
func (r *terminalInput) collectLatePaste(fresh []byte) {
	p := r.recovery
	if p.suspectAt >= 0 && !r.lastRead.Before(p.until) {
		r.expireRecovery()
	}
	// Only a delimiter split across reads can begin before the new bytes.
	searchFrom := max(0, len(p.bytes)-max(len(pasteStart), len(pasteEnd))+1)
	p.bytes = append(p.bytes, fresh...)
	firstNew := max(searchFrom, p.newStartFrom)
	prefix, _, newPaste := bytes.Cut(p.bytes[firstNew:], []byte(pasteStart))
	prefixEnd := firstNew + len(prefix)
	if _, after, closed := bytes.Cut(p.bytes[searchFrom:prefixEnd], []byte(pasteEnd)); closed {
		r.finishRecovery(bytes.Clone(p.bytes[prefixEnd-len(after):]))
		return
	}
	if newPaste {
		replayFrom := min(p.replayFrom, prefixEnd)
		if p.suspectAt >= 0 && p.suspectAt != prefixEnd {
			replayFrom = prefixEnd // A different boundary cannot validate the suspect tail.
		}
		r.finishRecovery(p.bytes[replayFrom:])
		return
	}

	if p.suspectAt >= 0 {
		return // A mismatch does not make the buffered bytes safe to replay.
	}
	if marker := p.trailingMarker(); marker >= 0 && (!p.prefixExpired || marker >= p.replayFrom) {
		p.suspectAt = marker
		p.until = r.lastRead.Add(pasteIdleWait)
	} else if p.until.IsZero() {
		p.until = r.lastRead.Add(escapeJoinWait)
	}
}

func (p *pasteRecovery) trailingMarker() int {
	from := max(0, len(p.bytes)-max(len(pasteStart), len(pasteEnd))+1)
	if i := bytes.LastIndexByte(p.bytes[from:], '\x1b'); i >= 0 {
		start := from + i
		suffix := p.bytes[start:]
		if bytes.HasPrefix([]byte(pasteEnd), suffix) ||
			(start >= p.newStartFrom && bytes.HasPrefix([]byte(pasteStart), suffix)) {
			return start
		}
	}
	return -1
}

func (r *terminalInput) expireRecovery() {
	p := r.recovery
	if p.suspectAt < 0 {
		r.finishRecovery(p.bytes[p.replayFrom:])
		return
	}
	// Do not dispatch the speculative tail. Retain only the partial marker so
	// even a later completion can be recognized without trapping keyboard input.
	if start := p.trailingMarker(); start >= 0 {
		*p = pasteRecovery{
			bytes: bytes.Clone(p.bytes[start:]), replayFrom: len(p.bytes) - start,
			newStartFrom: max(0, p.newStartFrom-start), prefixExpired: true, suspectAt: -1,
		}
	} else {
		*p = pasteRecovery{suspectAt: -1}
	}
}

func (r *terminalInput) finishRecovery(input []byte) {
	r.recovery = nil
	r.readahead = input
}

func (r *terminalInput) resetPaste() {
	r.paste.Reset()
	r.pasting = false
}

func (r *terminalInput) consumeRaw() (tui.Event, error) {
	if r.pasting {
		body, after, done := bytes.Cut(r.raw, []byte(pasteEnd))
		r.raw = after
		var pending []byte
		if !done {
			if i := bytes.LastIndexByte(body, '\x1b'); i >= 0 && bytes.HasPrefix([]byte(pasteEnd), body[i:]) {
				body, pending = body[:i], body[i:]
			}
		}
		r.paste.Write(body)
		r.pending = copy(r.buf[:], pending)
		if !done {
			return nil, nil
		}
		text := pasteNewlines.Replace(r.paste.String())
		r.resetPaste()
		return pasteEvent{text: text}, nil
	}

	keys, after, start := bytes.Cut(r.raw, []byte(pasteStart))
	r.raw, r.pasting = after, start
	var pending []byte
	if start {
		keys = filterHorizontalMouse(keys)
	} else {
		keys, pending = filterMouseReports(keys)
	}
	// go-tui defers an Escape at the end of a mixed read. Feed those Escapes
	// separately so real key presses cannot be reordered across a paste.
	ready := bytes.TrimRight(keys, "\x1b")
	r.trailingEscapes = len(keys) - len(ready)
	if len(ready) != 0 {
		if _, err := r.decodeOut.Write(ready); err != nil {
			return nil, err
		}
	}
	r.pending = copy(r.buf[:], pending)
	if r.pending != 0 {
		r.joinUntil = time.Now().Add(escapeJoinWait)
	}
	return nil, nil
}

// filterMouseReports compacts horizontal reports in place, holding any
// incomplete escape sequence for the next read.
func filterMouseReports(data []byte) (ready, pending []byte) {
	if i := bytes.LastIndexByte(data, '\x1b'); i >= 0 && partialEscapeSequence(data[i:]) {
		data, pending = data[:i], data[i:]
	}
	return filterHorizontalMouse(data), pending
}

func filterHorizontalMouse(data []byte) []byte {
	if !bytes.Contains(data, []byte(mousePrefix)) {
		return data
	}
	out := data[:0]
	start := 0
	for _, m := range mouseReport.FindAllSubmatchIndex(data, -1) {
		button, err := strconv.Atoi(string(data[m[2]:m[3]]))
		axis := button &^ (4 | 8 | 16)
		if err == nil && (axis == 66 || axis == 67) {
			out = append(out, data[start:m[0]]...)
			start = m[1]
		}
	}
	return append(out, data[start:]...)
}

func partialEscapeSequence(data []byte) bool {
	if len(data) == 1 {
		return true // Escape itself may be followed by a sequence in the next read.
	}
	if len(data) >= escapeReadLimit {
		return false
	}
	switch data[1] {
	case 'O':
		return len(data) == 2 // SS3
	case '[':
		for _, b := range data[2:] {
			if b < 0x20 || b > 0x3f {
				return false // CSI parameter and intermediate bytes precede the final byte.
			}
		}
		return true
	default:
		return false
	}
}
