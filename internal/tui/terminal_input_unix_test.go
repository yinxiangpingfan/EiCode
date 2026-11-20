//go:build unix

package tui

import (
	"os"
	"testing"
	"time"

	tui "github.com/grindlemire/go-tui"
)

func TestMouseFilterPreservesNonHorizontalInputAcrossReads(t *testing.T) {
	const prefix = "\u4f60\x1b[<65;23;9M"
	const horizontal = "\x1b[<66;23;9M"
	const rest = "\x1b[<64;23;9M\x1b[<0;23;9M\x1b[<0;23;9m\x1b[A\r"
	for i := range len(horizontal) + 1 {
		ready, pending := filterMouseReports([]byte(prefix + horizontal[:i]))
		if got := string(ready); got != prefix {
			t.Fatalf("split %d: got %q before the second read", i, got)
		}
		ready, pending = filterMouseReports(append(pending, horizontal[i:]+"\x1b[<87;23;9m"+rest...))
		if string(ready) != rest || len(pending) != 0 {
			t.Fatalf("split %d: expected real wheel, click, arrow and Enter; got %q, pending %q", i, ready, pending)
		}
	}
}

func TestTerminalInputFiltersHorizontalButKeepsWheelClicksAndKeys(t *testing.T) {
	reader, stdin := testTerminalInput(t)
	writeInput(t, stdin, "\x1b[<65;23;9M\x1b[<66;23;9M\x1b[<66;23;9M\x1b[<65;23;9M\x1b[<66;23;9M")
	for range 2 {
		wantInput(t, reader, tui.MouseEvent{Button: tui.MouseWheelDown, Action: tui.MousePress, X: 22, Y: 8})
	}
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("horizontal report reached the application: %+v", ev)
	}

	writeInput(t, stdin, "\x1b[<6")
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("incomplete report emitted an event: %+v", ev)
	}
	writeInput(t, stdin, "4;23;9M\x1b[<0;23;9M\u4f60\r\x1b[5~")
	wantInput(t, reader, tui.MouseEvent{Button: tui.MouseWheelUp, Action: tui.MousePress, X: 22, Y: 8})
	wantInput(t, reader, tui.MouseEvent{Button: tui.MouseLeft, Action: tui.MousePress, X: 22, Y: 8})
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: '\u4f60'})
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyPageUp})
}

func TestTerminalInputJoinsReadyMouseSuffixAfterDecodeDelay(t *testing.T) {
	reader, stdin := testTerminalInput(t)
	writeInput(t, stdin, "a\x1b[<6")
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'a'})
	writeInput(t, stdin, "6;23;9M\x1b[<65;23;9M")
	// Simulate the consumer pausing after the first event while bytes arrive.
	reader.joinUntil = time.Now().Add(-time.Second)
	wantInput(t, reader, tui.MouseEvent{Button: tui.MouseWheelDown, Action: tui.MousePress, X: 22, Y: 8})
}

func TestTerminalInputDoesNotHoldEscapeAndCanBeInterrupted(t *testing.T) {
	reader, stdin := testTerminalInput(t)
	writeInput(t, stdin, "\x1b")
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEscape})

	for range 2 {
		result := make(chan bool, 1)
		go func() {
			_, ok := reader.PollEvent(tui.InputLatencyBlocking)
			result <- ok
		}()
		if err := reader.Interrupt(); err != nil {
			t.Fatal(err)
		}
		select {
		case ok := <-result:
			if ok {
				t.Fatal("interrupt emitted a phantom event")
			}
		case <-time.After(time.Second):
			t.Fatal("interrupt did not unblock terminal polling")
		}
	}
	writeInput(t, stdin, "x")
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'x'})
}

func testTerminalInput(t *testing.T) (*terminalInput, *os.File) {
	t.Helper()
	in, out, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { in.Close(); out.Close() })
	reader, err := newTerminalInput(in)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reader.Close(); err != nil {
			t.Error(err)
		}
	})
	return reader, out
}

func writeInput(t *testing.T, out *os.File, input string) {
	t.Helper()
	if _, err := out.WriteString(input); err != nil {
		t.Fatal(err)
	}
}

func wantInput(t *testing.T, reader *terminalInput, want tui.Event) {
	t.Helper()
	if ev, ok := reader.PollEvent(time.Second); !ok || ev != want {
		t.Fatalf("input = %+v, want %+v", ev, want)
	}
}
