//go:build unix

package tui

import (
	"bytes"
	"errors"
	"os"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	tui "github.com/grindlemire/go-tui"
	"golang.org/x/sys/unix"
)

const (
	mousePrefix    = "\x1b[<"
	mouseReadLimit = 64
	mouseJoinWait  = 15 * time.Millisecond
)

var mouseReport = regexp.MustCompile(`\x1b\[<([0-9]+);[0-9]+;[0-9]+[Mm]`)

func newTerminalApp(opts ...tui.AppOption) (*tui.App, error) {
	input, err := newTerminalInput(os.Stdin)
	if err != nil {
		return nil, err
	}
	app, err := tui.NewAppWithReader(input, opts...)
	if err != nil {
		input.Close()
	}
	return app, err
}

// terminalInput filters the mouse axis before go-tui v0.24.0 discards it.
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
	pending         int
	joinUntil       time.Time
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
		now := time.Now()
		until := deadline
		if r.pending != 0 && (until.IsZero() || r.joinUntil.Before(until)) {
			until = r.joinUntil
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
			if r.pending == 0 || time.Now().Before(r.joinUntil) {
				return nil, false
			}
			// Only release Escape after checking for an already queued suffix.
			if _, err := r.decodeOut.Write(r.buf[:r.pending]); err != nil {
				return nil, false
			}
			r.pending = 0
			continue
		}
		n, err := unix.Read(r.source, r.buf[r.pending:])
		if err != nil || n == 0 {
			return nil, false
		}
		ready, pending := filterMouseReports(r.buf[:r.pending+n])
		// The decode pipe has been drained and each write fits in one decoder read.
		if len(ready) != 0 {
			if _, err := r.decodeOut.Write(ready); err != nil {
				return nil, false
			}
		}
		r.pending = copy(r.buf[:], pending)
		r.joinUntil = time.Now().Add(mouseJoinWait)
	}
	return nil, false
}

// filterMouseReports compacts complete reports in place and leaves an incomplete
// SGR suffix intact for the next read. 64/65 are vertical; 66/67 are horizontal.
func filterMouseReports(data []byte) (ready, pending []byte) {
	if i := bytes.LastIndexByte(data, '\x1b'); i >= 0 && partialMouseReport(data[i:]) {
		data, pending = data[:i], data[i:]
	}
	if !bytes.Contains(data, []byte(mousePrefix)) {
		return data, pending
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
	return append(out, data[start:]...), pending
}

func partialMouseReport(data []byte) bool {
	if len(data) >= mouseReadLimit {
		return false
	}
	if bytes.HasPrefix([]byte(mousePrefix), data) {
		return true
	}
	fields, ok := bytes.CutPrefix(data, []byte(mousePrefix))
	if !ok {
		return false
	}
	for _, b := range fields {
		if b != ';' && (b < '0' || b > '9') {
			return false
		}
	}
	return true
}
