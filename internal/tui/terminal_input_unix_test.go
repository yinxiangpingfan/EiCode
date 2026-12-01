//go:build unix

package tui

import (
	"os"
	"strconv"
	"strings"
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

func TestTerminalInputPasteAcrossEverySplit(t *testing.T) {
	const frame = "\x1b[200~/mode\tstrict\r\n\u4f60\rtext\n\x1b[A\x1b[<66;23;9M\x1b[200~\x03\x7f\x00\x1b[20\x1b[201~"
	const text = "/mode\tstrict\n\u4f60\ntext\n\x1b[A\x1b[<66;23;9M\x1b[200~\x03\x7f\x00\x1b[20"
	for i := range len(frame) + 1 {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			reader, stdin := testTerminalInput(t)
			writeInput(t, stdin, frame[:i])
			if i < len(frame) {
				if ev, ok := reader.PollEvent(0); ok {
					t.Fatalf("incomplete paste emitted an event: %+v", ev)
				}
				if i > len(frame)-len("\x1b[201~") {
					reader.joinUntil = time.Now().Add(-time.Second)
					if ev, ok := reader.PollEvent(0); ok {
						t.Fatalf("partial closing marker timed out as an event: %+v", ev)
					}
				}
				writeInput(t, stdin, frame[i:])
			}
			wantInput(t, reader, pasteEvent{text: text})
			if ev, ok := reader.PollEvent(0); ok {
				t.Fatalf("paste emitted an extra event: %+v", ev)
			}
		})
	}
}

func TestTerminalInputOrdersKeysMouseAndPastes(t *testing.T) {
	reader, stdin := testTerminalInput(t)
	writeInput(t, stdin, "a\x1b[<65;23;9M\x1b[<66;23;9M\x1b\x1b[200~/mode\tstrict\x1b[201~"+
		"\x1b[<0;23;9M\x1b[200~\x1b[201~\t\r\x1b[5~")
	for _, want := range []tui.Event{
		tui.KeyEvent{Key: tui.KeyRune, Rune: 'a'},
		tui.MouseEvent{Button: tui.MouseWheelDown, Action: tui.MousePress, X: 22, Y: 8},
		tui.KeyEvent{Key: tui.KeyEscape},
		pasteEvent{text: "/mode\tstrict"},
		tui.MouseEvent{Button: tui.MouseLeft, Action: tui.MousePress, X: 22, Y: 8},
		pasteEvent{},
		tui.KeyEvent{Key: tui.KeyTab},
		tui.KeyEvent{Key: tui.KeyEnter},
		tui.KeyEvent{Key: tui.KeyPageUp},
	} {
		wantInput(t, reader, want)
	}
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("unexpected extra event: %+v", ev)
	}
}

func TestTerminalInputPasteLargerThanReadBuffer(t *testing.T) {
	reader, stdin := testTerminalInput(t)
	const start = "\x1b[200~"
	first := strings.Repeat("x", len(reader.buf)-len(start)-1)
	last := strings.Repeat("\u4f60", 80)
	writeInput(t, stdin, start+first+"\r\n"+last+"\x1b[201~\r")
	wantInput(t, reader, pasteEvent{text: first + "\n" + last})
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
}

func TestTerminalInputDiscardsIdleIncompletePaste(t *testing.T) {
	reader, stdin := testTerminalInput(t)
	writeInput(t, stdin, pasteStart+"/exit\r\x03\x1b[20")
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("incomplete paste emitted an event: %+v", ev)
	}
	if ev, ok := reader.PollEvent(pasteIdleWait + 500*time.Millisecond); ok {
		t.Fatalf("aborted paste emitted an event: %+v", ev)
	}
	writeInput(t, stdin, "x\r\x03"+pasteStart+"new paste"+pasteEnd)
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'x'})
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Mod: tui.ModCtrl, Rune: 'c'})
	wantInput(t, reader, pasteEvent{text: "new paste"})
}

func TestTerminalInputDiscardsExpiredPasteBeforeQueuedInput(t *testing.T) {
	for _, extra := range []string{"", pasteStart + "new paste" + pasteEnd} {
		reader, stdin := testTerminalInput(t)
		writeInput(t, stdin, pasteStart+"/exit\r\x1b[20")
		if ev, ok := reader.PollEvent(0); ok {
			t.Fatalf("incomplete paste emitted an event: %+v", ev)
		}
		reader.lastRead = time.Now().Add(-pasteIdleWait)
		writeInput(t, stdin, "x\r\x03"+extra)
		wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'x'})
		wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
		wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Mod: tui.ModCtrl, Rune: 'c'})
		if extra != "" {
			wantInput(t, reader, pasteEvent{text: "new paste"})
		}
	}
}

func TestTerminalInputDiscardsLatePasteTailThroughClose(t *testing.T) {
	for _, tc := range []struct {
		name           string
		observeTimeout bool
		partialBefore  string
		tail           string
	}{
		{name: "expired with queued data", tail: "late\r\x03" + pasteEnd},
		{name: "expired while idle", observeTimeout: true, tail: "late\r\x03" + pasteEnd},
		{name: "close split across reads", observeTimeout: true, tail: "\r" + strings.Repeat("z", 252) + pasteEnd},
		{name: "close split across deadline", observeTimeout: true, partialBefore: pasteEnd[:3], tail: pasteEnd[3:]},
		{name: "stale prefix is not a new opener", observeTimeout: true, partialBefore: "\x1b[20", tail: "0~late\r" + pasteEnd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader, stdin := testTerminalInput(t)
			writeInput(t, stdin, pasteStart+"old paste"+tc.partialBefore)
			if ev, ok := reader.PollEvent(0); ok {
				t.Fatalf("incomplete paste emitted an event: %+v", ev)
			}
			reader.lastRead = time.Now().Add(-pasteIdleWait)
			if tc.observeTimeout {
				if ev, ok := reader.PollEvent(0); ok {
					t.Fatalf("idle expiry emitted an event: %+v", ev)
				}
			}

			writeInput(t, stdin, tc.tail+"x\r"+pasteStart+"new paste"+pasteEnd)
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'x'})
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
			wantInput(t, reader, pasteEvent{text: "new paste"})
			if ev, ok := reader.PollEvent(0); ok {
				t.Fatalf("late paste emitted an extra event: %+v", ev)
			}
		})
	}
}

func TestTerminalInputResumesPasteRecoveryAfterInterrupt(t *testing.T) {
	reader, stdin := testTerminalInput(t)
	writeInput(t, stdin, pasteStart+"old paste")
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("incomplete paste emitted an event: %+v", ev)
	}
	reader.lastRead = time.Now().Add(-pasteIdleWait)

	writeInput(t, stdin, "late\r"+pasteEnd[:3])
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("partial recovery emitted an event: %+v", ev)
	}
	if err := reader.Interrupt(); err != nil {
		t.Fatal(err)
	}
	if ev, ok := reader.PollEvent(time.Second); ok {
		t.Fatalf("interrupt emitted an event: %+v", ev)
	}
	writeInput(t, stdin, pasteEnd[3:]+"x\r")
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'x'})
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
}

func TestTerminalInputHoldsSplitPasteClosePastKeyJoin(t *testing.T) {
	for cut := 1; cut < len(pasteEnd); cut++ {
		t.Run(strconv.Itoa(cut), func(t *testing.T) {
			t.Parallel()
			reader, stdin := testTerminalInput(t)
			writeInput(t, stdin, pasteStart+"old paste")
			if ev, ok := reader.PollEvent(0); ok {
				t.Fatalf("incomplete paste emitted an event: %+v", ev)
			}
			reader.lastRead = time.Now().Add(-pasteIdleWait)
			writeInput(t, stdin, "late\r\x03"+pasteEnd[:cut])
			if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
				t.Fatalf("unconfirmed paste tail emitted an event: %+v", ev)
			}
			writeInput(t, stdin, pasteEnd[cut:]+"x"+pasteStart+"new paste"+pasteEnd+"\r")
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'x'})
			wantInput(t, reader, pasteEvent{text: "new paste"})
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
		})
	}
}

func TestTerminalInputHoldsLeadingEscapeOfLateClose(t *testing.T) {
	reader, stdin := testTerminalInput(t)
	writeInput(t, stdin, pasteStart+"old paste")
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("incomplete paste emitted an event: %+v", ev)
	}
	reader.lastRead = time.Now().Add(-pasteIdleWait)
	writeInput(t, stdin, pasteEnd[:1])
	if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
		t.Fatalf("leading close fragment emitted an event: %+v", ev)
	}
	writeInput(t, stdin, pasteEnd[1:]+"x"+pasteStart+"new paste"+pasteEnd+"\r")
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'x'})
	wantInput(t, reader, pasteEvent{text: "new paste"})
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
}

func TestTerminalInputQuarantinesPasteTailAfterPrefixMismatch(t *testing.T) {
	for _, tc := range []struct {
		name, boundary string
	}{
		{"old close", pasteEnd},
		{"fresh start", pasteStart + "new paste" + pasteEnd},
		{"recovery deadline", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reader, stdin := testTerminalInput(t)
			writeInput(t, stdin, pasteStart+"old paste")
			if ev, ok := reader.PollEvent(0); ok {
				t.Fatalf("incomplete paste emitted an event: %+v", ev)
			}
			reader.lastRead = time.Now().Add(-pasteIdleWait)
			writeInput(t, stdin, "late\r\x03"+pasteEnd[:4])
			if ev, ok := reader.PollEvent(0); ok || reader.recovery == nil {
				t.Fatalf("partial close must stay buffered: %+v", ev)
			}
			until := reader.recovery.until
			writeInput(t, stdin, "q")
			if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
				t.Fatalf("mismatched close released the old tail: %+v", ev)
			}
			if reader.recovery == nil {
				t.Fatal("prefix mismatch ended recovery")
			}
			if got := reader.recovery.until; !got.Equal(until) {
				t.Fatalf("prefix mismatch changed the deadline from %v to %v", until, got)
			}
			if tc.boundary == "" {
				reader.recovery.until = time.Now().Add(-time.Second)
				if ev, ok := reader.PollEvent(0); ok {
					t.Fatalf("recovery deadline replayed the old tail: %+v", ev)
				}
			}
			writeInput(t, stdin, tc.boundary+"x\r")
			if strings.HasPrefix(tc.boundary, pasteStart) {
				wantInput(t, reader, pasteEvent{text: "new paste"})
			}
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'x'})
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
		})
	}
}

func TestTerminalInputTreatsSplitNewStartAsFreshInput(t *testing.T) {
	reader, stdin := testTerminalInput(t)
	writeInput(t, stdin, pasteStart+"old paste")
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("incomplete paste emitted an event: %+v", ev)
	}
	reader.lastRead = time.Now().Add(-pasteIdleWait)
	writeInput(t, stdin, "x\r"+pasteStart[:4])
	if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
		t.Fatalf("unconfirmed marker emitted an event: %+v", ev)
	}
	writeInput(t, stdin, pasteStart[4:5])
	if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
		t.Fatalf("partial new opening marker emitted an event: %+v", ev)
	}
	writeInput(t, stdin, pasteStart[5:]+"new paste"+pasteEnd)
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'x'})
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
	wantInput(t, reader, pasteEvent{text: "new paste"})
}

func TestTerminalInputDoesNotReplayAnExpiredClosePrefix(t *testing.T) {
	for _, complete := range []bool{false, true} {
		t.Run(strconv.FormatBool(complete), func(t *testing.T) {
			reader, stdin := testTerminalInput(t)
			writeInput(t, stdin, pasteStart+"old paste")
			if ev, ok := reader.PollEvent(0); ok {
				t.Fatalf("incomplete paste emitted an event: %+v", ev)
			}
			reader.lastRead = time.Now().Add(-pasteIdleWait)
			writeInput(t, stdin, "late\r\x03"+pasteEnd[:4])
			if ev, ok := reader.PollEvent(0); ok || reader.recovery == nil {
				t.Fatalf("partial close must stay buffered: %+v", ev)
			}
			reader.recovery.until = time.Now().Add(-time.Second)
			input := "x\r"
			if complete {
				input = pasteEnd[4:] + input
			}
			writeInput(t, stdin, input)
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'x'})
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
			if ev, ok := reader.PollEvent(0); ok {
				t.Fatalf("expired tail emitted an extra event: %+v", ev)
			}
		})
	}
}

func TestTerminalInputDoesNotRearmRecoveryForExpiredPrefix(t *testing.T) {
	for _, tail := range []string{"0", "1"} {
		t.Run(tail, func(t *testing.T) {
			reader, stdin := testTerminalInput(t)
			writeInput(t, stdin, pasteStart+"old paste")
			if ev, ok := reader.PollEvent(0); ok {
				t.Fatalf("incomplete paste emitted an event: %+v", ev)
			}
			reader.lastRead = time.Now().Add(-pasteIdleWait)
			writeInput(t, stdin, "late\r"+pasteEnd[:4])
			if ev, ok := reader.PollEvent(0); ok || reader.recovery == nil {
				t.Fatalf("partial close must stay buffered: %+v", ev)
			}
			reader.recovery.until = time.Now().Add(-time.Second)
			writeInput(t, stdin, tail)
			if ev, ok := reader.PollEvent(4 * escapeJoinWait); !ok || ev != (tui.KeyEvent{Key: tui.KeyRune, Rune: rune(tail[0])}) {
				t.Fatalf("expired fragment should not trap new input: %+v", ev)
			}
			writeInput(t, stdin, "x"+pasteStart+"new paste"+pasteEnd+"\r")
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'x'})
			wantInput(t, reader, pasteEvent{text: "new paste"})
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
		})
	}
}

func TestTerminalInputHoldsCloseFragmentFromExpiredPaste(t *testing.T) {
	reader, stdin := testTerminalInput(t)
	writeInput(t, stdin, pasteStart+"old paste"+pasteEnd[:1])
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("incomplete paste emitted an event: %+v", ev)
	}
	reader.lastRead = time.Now().Add(-pasteIdleWait)
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("paste expiry emitted an event: %+v", ev)
	}
	writeInput(t, stdin, pasteEnd[1:4])
	if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
		t.Fatalf("partial close from the old paste emitted an event: %+v", ev)
	}
	writeInput(t, stdin, pasteEnd[4:]+"x\r")
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'x'})
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
}

func TestTerminalInputJoinsSplitKeyAfterLateClose(t *testing.T) {
	reader, stdin := testTerminalInput(t)
	writeInput(t, stdin, pasteStart+"old paste")
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("incomplete paste emitted an event: %+v", ev)
	}
	reader.lastRead = time.Now().Add(-pasteIdleWait)

	writeInput(t, stdin, "late\r"+pasteEnd+"\x1b[1")
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("partial key emitted an event: %+v", ev)
	}
	writeInput(t, stdin, "3;2ux\r")
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter, Mod: tui.ModShift})
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'x'})
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
}

func TestTerminalInputAcceptsQueuedEndOfExpiredPaste(t *testing.T) {
	for _, cut := range []int{0, 3, len(pasteEnd) - 1} {
		reader, stdin := testTerminalInput(t)
		writeInput(t, stdin, pasteStart+"/exit\r"+pasteEnd[:cut])
		if ev, ok := reader.PollEvent(0); ok {
			t.Fatalf("incomplete paste emitted an event: %+v", ev)
		}
		reader.lastRead = time.Now().Add(-pasteIdleWait)
		writeInput(t, stdin, pasteEnd[cut:]+"x\r")
		wantInput(t, reader, pasteEvent{text: "/exit\n"})
		wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'x'})
		wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
	}
}

func TestTerminalInputPasteExpiryWhileDrainingEarlierEvents(t *testing.T) {
	for _, tc := range []struct {
		name, prefix string
		first        tui.Event
	}{
		{"key before paste body", "a", tui.KeyEvent{Key: tui.KeyRune, Rune: 'a'}},
		{"complete paste before next start", pasteStart + "first paste" + pasteEnd, pasteEvent{text: "first paste"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reader, stdin := testTerminalInput(t)
			writeInput(t, stdin, tc.prefix+pasteStart+"unterminated paste\r\x1b[20")
			wantInput(t, reader, tc.first)
			// Delay consumption of the remaining bytes from the same read.
			time.Sleep(pasteIdleWait)
			writeInput(t, stdin, "x\r"+pasteStart+"new paste"+pasteEnd)
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'x'})
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
			wantInput(t, reader, pasteEvent{text: "new paste"})
		})
	}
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
