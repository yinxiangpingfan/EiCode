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
	"unicode/utf8"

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
	sgrMouseReport  = `\x1b\[<([0-9]+);[0-9]+;[0-9]+[Mm]`
)

var (
	mouseReport = regexp.MustCompile(sgrMouseReport)
	// Only recognize reports that the key decoder consumes without emitting a stray Escape.
	recoveryReport = regexp.MustCompile(`^(` + sgrMouseReport +
		`|\x1b(O[ABCDFHPQRS]|\[((1(;[0-9]+)?)?[ABCDFHPQRSZ]|([1-6]|1[1-5789]|2[0134])(;[0-9]+)?~` +
		`|(9|13|27|3[2-9]|[4-9][0-9]|[1-9][0-9]{2,})(;[0-9]+)?u)))`)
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
	escReleased   bool // the retained prefix starts with an Escape already dispatched as a key
	suspectAt     int  // first tentative delimiter, or -1 before quarantine
	suspectRead   time.Time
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
		previousRead := r.lastRead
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
		if !r.pasting && r.pending == 1 && input[0] == '\x1b' && r.lastRead.Sub(previousRead) >= escapeJoinWait {
			// Waiting for a paste opener does not extend the Alt-key window.
			if b := fresh[0]; b >= ' ' && b < 0x7f && b != '[' && b != 'O' {
				r.trailingEscapes++
				input = fresh
			}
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
		if r.recovery != p {
			if r.recovery == nil {
				r.readahead = bytes.Clone(fresh)
			} else {
				r.collectLatePaste(fresh)
			}
			return
		}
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
	if p.suspectAt >= 0 && (p.suspectAt >= p.replayFrom || p.retainedScannable()) && p.suspectAt < prefixEnd {
		tail := p.bytes[p.suspectAt:prefixEnd]
		before := p.bytes[min(p.replayFrom, p.suspectAt):p.suspectAt]
		if size := recoveryReportLen(tail); size != 0 && canReplayBeforeReport(before) {
			// A recognized report can only vouch for its own prefix.
			searchFrom = max(searchFrom, p.suspectAt+size)
			p.suspectAt = -1
			p.until = r.lastRead.Add(escapeJoinWait)
		} else if len(tail) > 1 && tail[1] != '[' && tail[1] != 'O' && canReplayBeforeReport(before) {
			// Nothing that follows can complete a marker, so this is a typed Escape.
			r.releaseEscape(p, p.bytes[p.suspectAt+1:])
			return
		} else if partialEscapeSequence(p.bytes[p.suspectAt:]) || (prefixEnd == len(p.bytes) && p.isMarkerPrefix(p.suspectAt)) {
			// Like ordinary input, a prefix that can still complete waits from its latest fragment.
			p.until = r.lastRead.Add(pasteIdleWait)
		}
	}
	if p.suspectAt < 0 {
		if marker := p.firstSuspect(searchFrom, prefixEnd); marker >= 0 {
			p.suspectAt = marker
			p.suspectRead = r.lastRead
			p.until = r.lastRead.Add(pasteIdleWait)
		} else if p.until.IsZero() {
			p.until = r.lastRead.Add(escapeJoinWait)
		}
	}
	if newPaste {
		replayFrom := min(p.replayFrom, prefixEnd)
		if p.suspectAt >= 0 && p.suspectAt != prefixEnd {
			replayFrom = prefixEnd
		}
		r.finishRecovery(p.bytes[replayFrom:])
	}
}

func recoveryReportLen(data []byte) int {
	match := recoveryReport.FindIndex(data)
	if match == nil || pasteMarkerNear(data[:match[1]]) {
		return 0
	}
	return match[1]
}

// pasteMarkerNear reports whether a CSI report's parameter is within one corrupted
// byte of a bracketed paste marker's, so a damaged marker could read as that key.
func pasteMarkerNear(report []byte) bool {
	if report[1] != '[' {
		return false
	}
	end := 2
	for end < len(report) && report[end] >= '0' && report[end] <= '9' {
		end++
	}
	param := string(report[2:end])
	return oneEditApart(param, "200") || oneEditApart(param, "201")
}

// oneEditApart reports whether a becomes b after deleting, inserting or replacing one byte.
func oneEditApart(a, b string) bool {
	if len(a) > len(b) {
		a, b = b, a
	}
	if len(b)-len(a) > 1 {
		return false
	}
	i := 0
	for i < len(a) && a[i] == b[i] {
		i++
	}
	if len(a) == len(b) {
		return i == len(a) || a[i+1:] == b[i+1:]
	}
	return a[i:] == b[i+1:]
}

// A recognized report can disambiguate its own prefix, not preceding controls.
func canReplayBeforeReport(data []byte) bool {
	for {
		i := bytes.IndexFunc(data, func(r rune) bool { return r < ' ' || r == 0x7f })
		if i < 0 {
			return true
		}
		if data[i] != '\x1b' {
			return false
		}
		size := recoveryReportLen(data[i:])
		if size == 0 {
			return false
		}
		data = data[i+size:]
	}
}

func (p *pasteRecovery) firstSuspect(from, end int) int {
	if p.prefixExpired && !p.escReleased {
		from = max(from, p.replayFrom)
	}
	for from < end {
		offset := bytes.IndexByte(p.bytes[from:end], '\x1b')
		if offset < 0 {
			break
		}
		start := from + offset
		suffix := p.bytes[start:end]
		// A retained prefix that has not spent its window, or a dispatched Escape,
		// still anchors marker and damage detection without ever being replayed.
		if before := p.bytes[min(p.replayFrom, start):start]; start >= p.replayFrom || (start == 0 && p.retainedScannable()) {
			if size := recoveryReportLen(suffix); size != 0 {
				if !canReplayBeforeReport(before) {
					return start
				}
				from = start + size
				continue
			}
			if bytes.HasPrefix(suffix, []byte("\x1b[")) ||
				(bytes.Equal(suffix, []byte("\x1bO")) && !canReplayBeforeReport(before)) {
				return start
			}
		}
		if end == len(p.bytes) && p.isMarkerPrefix(start) {
			return start
		}
		from = start + 1
	}
	return -1
}

func (p *pasteRecovery) retainedScannable() bool {
	// A lone retained Escape is where a late or damaged close begins; a longer
	// retained marker fragment keeps its established match-only contract.
	return p.replayFrom == 1 && (!p.prefixExpired || p.escReleased)
}

func (p *pasteRecovery) isMarkerPrefix(start int) bool {
	suffix := p.bytes[start:]
	return bytes.HasPrefix([]byte(pasteEnd), suffix) ||
		(start >= p.newStartFrom && bytes.HasPrefix([]byte(pasteStart), suffix))
}

func (p *pasteRecovery) trailingMarker() int {
	from := max(0, len(p.bytes)-max(len(pasteStart), len(pasteEnd))+1)
	if i := bytes.LastIndexByte(p.bytes[from:], '\x1b'); i >= 0 && p.isMarkerPrefix(from+i) {
		return from + i
	}
	return -1
}

func (r *terminalInput) expireRecovery() {
	p := r.recovery
	if p.suspectAt < 0 {
		r.finishRecovery(p.bytes[p.replayFrom:])
		return
	}
	// Only a new suspect is dispatched; the retained Escape below replayFrom already was.
	if p.suspectAt >= p.replayFrom && bytes.Equal(p.bytes[p.suspectAt:], []byte("\x1b")) && canReplayBeforeReport(p.bytes[p.replayFrom:p.suspectAt]) {
		r.releaseEscape(p, nil)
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

// releaseEscape dispatches a quarantined Escape like one typed directly: the bytes
// before it are released, then the Escape alone or joined with the rune that followed
// within the key-join window. Bytes not yet judged re-enter recovery; with nothing
// following, the Escape is retained only to match a late marker.
func (r *terminalInput) releaseEscape(p *pasteRecovery, rest []byte) {
	out := filterHorizontalMouse(bytes.Clone(p.bytes[p.replayFrom:p.suspectAt]))
	rest = bytes.Clone(rest)
	r.recovery = nil
	if len(rest) == 0 {
		// The dispatched Escape may only complete an old close; a fresh paste brings its own.
		r.recovery = &pasteRecovery{bytes: []byte("\x1b"), replayFrom: 1, newStartFrom: 1, suspectAt: -1, prefixExpired: true, escReleased: true}
		r.trailingEscapes++
	} else if r.lastRead.Sub(p.suspectRead) < escapeJoinWait && rest[0] >= ' ' && rest[0] != 0x7f {
		// Only a printable rune forms an Alt chord; another Escape stays available for markers.
		_, n := utf8.DecodeRune(rest)
		out = append(append(out, '\x1b'), rest[:n]...)
		rest = rest[n:]
	} else {
		r.trailingEscapes++
	}
	if len(out) != 0 {
		_, _ = r.decodeOut.Write(out)
	}
	if len(rest) != 0 {
		r.recovery = &pasteRecovery{suspectAt: -1}
		r.collectLatePaste(rest)
	}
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
		// A held escape prefix can only complete into a key or a marker, never a
		// standalone key, so it gets the same bounded window as a paste opener.
		r.joinUntil = r.lastRead.Add(pasteIdleWait)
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
