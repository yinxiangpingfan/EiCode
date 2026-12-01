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

func TestTerminalInputDeliversStandaloneEscapeAndCanBeInterrupted(t *testing.T) {
	reader, stdin := testTerminalInput(t)
	writeInput(t, stdin, "\x1b")
	if ev, ok := reader.PollEvent(pasteIdleWait + time.Second); !ok || ev != (tui.KeyEvent{Key: tui.KeyEscape}) {
		t.Fatalf("standalone Escape was not delivered: %+v", ev)
	}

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

func TestTerminalInputJoinsSlowPasteStart(t *testing.T) {
	for cut := 1; cut < len(pasteStart); cut++ {
		t.Run(strconv.Itoa(cut), func(t *testing.T) {
			t.Parallel()
			reader, stdin := testTerminalInput(t)
			writeInput(t, stdin, "x"+pasteStart[:cut])
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'x'})
			if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
				t.Fatalf("incomplete paste opener emitted: %+v", ev)
			}
			writeInput(t, stdin, pasteStart[cut:]+"pasted\r\nline"+pasteEnd+"\r")
			wantInput(t, reader, pasteEvent{text: "pasted\nline"})
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
		})
	}
}

func TestTerminalInputDoesNotTurnEscapeAndLaterTextIntoAlt(t *testing.T) {
	reader, stdin := testTerminalInput(t)
	writeInput(t, stdin, "\x1b")
	if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
		t.Fatalf("paste opener candidate was released early: %+v", ev)
	}
	writeInput(t, stdin, "x\r")
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEscape})
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'x'})
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})

	writeInput(t, stdin, "\x1bx")
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'x', Mod: tui.ModAlt})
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

func TestTerminalInputQuarantinesDamagedMarkerWithinRead(t *testing.T) {
	for _, invalid := range []string{"\x1b[x", "\x1b[2x", "\x1b[20x", "\x1b[201x"} {
		t.Run(strconv.Quote(invalid), func(t *testing.T) {
			t.Parallel()
			reader, stdin := testTerminalInput(t)
			writeInput(t, stdin, pasteStart+"old paste")
			if ev, ok := reader.PollEvent(0); ok {
				t.Fatalf("incomplete paste emitted an event: %+v", ev)
			}
			reader.lastRead = time.Now().Add(-pasteIdleWait)
			writeInput(t, stdin, "late\r\x03"+invalid)
			if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
				t.Fatalf("damaged marker released the old paste tail: %+v", ev)
			}
			writeInput(t, stdin, pasteEnd+"x"+pasteStart+"new paste"+pasteEnd+"\r")
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'x'})
			wantInput(t, reader, pasteEvent{text: "new paste"})
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
		})
	}
}

func TestTerminalInputDoesNotTreatShortenedPasteMarkerAsKey(t *testing.T) {
	for _, parts := range [][]string{{"\x1b[20~\r"}, {"\x1b[20", "~\r"}, {"\x1b[20", "1u\r"}, {"\x1b[21~\r"}, {"\x1b[21", "~\r"},
		{"\x1b[200u\r"}, {"\x1b[201", "u\r"}} {
		t.Run(strconv.Quote(strings.Join(parts, "|")), func(t *testing.T) {
			t.Parallel()
			reader, stdin := testTerminalInput(t)
			writeInput(t, stdin, pasteStart+"old paste")
			if ev, ok := reader.PollEvent(0); ok {
				t.Fatalf("incomplete paste emitted an event: %+v", ev)
			}
			reader.lastRead = time.Now().Add(-pasteIdleWait)
			writeInput(t, stdin, "late"+parts[0])
			for i := range parts {
				if i > 0 {
					writeInput(t, stdin, parts[i])
				}
				if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
					t.Fatalf("ambiguous report released a paste tail: %+v", ev)
				}
			}
			writeInput(t, stdin, pasteEnd+"x\r")
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'x'})
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
		})
	}
}

func TestTerminalInputReplaysSplitNavigationDuringPasteRecovery(t *testing.T) {
	for _, report := range []string{"\x1b[D", "\x1bOD", "\x1b[1;5D"} {
		t.Run(strconv.Quote(report), func(t *testing.T) {
			t.Parallel()
			reader, stdin := testTerminalInput(t)
			writeInput(t, stdin, pasteStart+"old paste")
			if ev, ok := reader.PollEvent(0); ok {
				t.Fatalf("incomplete paste emitted an event: %+v", ev)
			}
			reader.lastRead = time.Now().Add(-pasteIdleWait)
			writeInput(t, stdin, "x"+report[:1])
			if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
				t.Fatalf("partial key emitted an event: %+v", ev)
			}
			writeInput(t, stdin, report[1:]+"y\r")
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'x'})
			mod := tui.ModNone
			if strings.Contains(report, ";5") {
				mod = tui.ModCtrl
			}
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyLeft, Mod: mod})
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'y'})
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
		})
	}
}

func TestTerminalInputDeliversDistantKeysAfterPasteExpiry(t *testing.T) {
	for _, key := range []struct {
		report string
		want   tui.KeyEvent
	}{
		{"\x1b[1~", tui.KeyEvent{Key: tui.KeyHome}},
		{"\x1b[2~", tui.KeyEvent{Key: tui.KeyInsert}},
		{"\x1b[23~", tui.KeyEvent{Key: tui.KeyF11}},
		{"\x1b[24~", tui.KeyEvent{Key: tui.KeyF12}},
		{"\x1b[97u", tui.KeyEvent{Key: tui.KeyRune, Rune: 'a'}},
	} {
		t.Run(strconv.Quote(key.report), func(t *testing.T) {
			t.Parallel()
			reader, stdin := testTerminalInput(t)
			writeInput(t, stdin, pasteStart+"old paste")
			if ev, ok := reader.PollEvent(0); ok {
				t.Fatalf("incomplete paste emitted an event: %+v", ev)
			}
			reader.lastRead = time.Now().Add(-pasteIdleWait)
			writeInput(t, stdin, "late"+key.report)
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'l'})
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'a'})
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 't'})
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'e'})
			wantInput(t, reader, key.want)
		})
	}
}

func TestTerminalInputEscapeAfterPasteExpiryClosesCompletion(t *testing.T) {
	reader, stdin := testTerminalInput(t)
	writeInput(t, stdin, pasteStart+"old paste")
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("incomplete paste emitted an event: %+v", ev)
	}
	reader.lastRead = time.Now().Add(-pasteIdleWait)
	writeInput(t, stdin, "\x1b")
	if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
		t.Fatalf("Escape was released before its continuation arrived: %+v", ev)
	}
	writeInput(t, stdin, "x\r")
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEscape})
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'x'})
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})

	// A typed Escape followed by a split arrow keeps both keys in order.
	writeInput(t, stdin, "\x1b")
	if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
		t.Fatalf("second Escape was released early: %+v", ev)
	}
	writeInput(t, stdin, "\x1b")
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEscape})
	writeInput(t, stdin, "[D")
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyLeft})
}

func TestTerminalInputEscapeWithinJoinWindowFormsAltAfterPasteExpiry(t *testing.T) {
	// Within the key-join window, Escape and a following rune form one Alt chord,
	// exactly as they do in ordinary input.
	reader, stdin := testTerminalInput(t)
	writeInput(t, stdin, pasteStart+"old paste")
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("incomplete paste emitted an event: %+v", ev)
	}
	reader.lastRead = time.Now().Add(-pasteIdleWait)
	writeInput(t, stdin, "\x1b")
	if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
		t.Fatalf("Escape was released early: %+v", ev)
	}
	reader.recovery.suspectRead = time.Now()
	writeInput(t, stdin, "x\r")
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'x', Mod: tui.ModAlt})
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
}

func TestTerminalInputEscapeDoesNotJoinFollowingPasteOpener(t *testing.T) {
	reader, stdin := testTerminalInput(t)
	writeInput(t, stdin, pasteStart+"old paste")
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("incomplete paste emitted an event: %+v", ev)
	}
	reader.lastRead = time.Now().Add(-pasteIdleWait)
	writeInput(t, stdin, "\x1b")
	if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
		t.Fatalf("Escape was released early: %+v", ev)
	}
	reader.recovery.suspectRead = time.Now()
	writeInput(t, stdin, "\x1b")
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEscape})
	if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
		t.Fatalf("paste opener prefix was released as a key: %+v", ev)
	}
	writeInput(t, stdin, "[200~ PASTED\rLINE"+pasteEnd)
	wantInput(t, reader, pasteEvent{text: " PASTED\nLINE"})
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("extra event after the paste: %+v", ev)
	}
}

func TestTerminalInputEscapeReleaseRescansRemainingBytes(t *testing.T) {
	reader, stdin := testTerminalInput(t)
	writeInput(t, stdin, pasteStart+"old paste")
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("incomplete paste emitted an event: %+v", ev)
	}
	reader.lastRead = time.Now().Add(-pasteIdleWait)
	writeInput(t, stdin, "\x1b")
	if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
		t.Fatalf("Escape was released early: %+v", ev)
	}
	writeInput(t, stdin, "x\x1b[21~\r")
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEscape})
	if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
		t.Fatalf("bytes after the released Escape skipped quarantine: %+v", ev)
	}
	writeInput(t, stdin, pasteEnd+"y\r")
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'y'})
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
}

func TestTerminalInputExpiredEscapeStillMatchesLateClose(t *testing.T) {
	reader, stdin := testTerminalInput(t)
	writeInput(t, stdin, pasteStart+"old paste")
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("incomplete paste emitted an event: %+v", ev)
	}
	reader.lastRead = time.Now().Add(-pasteIdleWait)
	writeInput(t, stdin, "late\x1b")
	if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
		t.Fatalf("Escape was released early: %+v", ev)
	}
	if ev, ok := reader.PollEvent(pasteIdleWait + time.Second); !ok || ev != (tui.KeyEvent{Key: tui.KeyRune, Rune: 'l'}) {
		t.Fatalf("text before the lone Escape was not delivered: %+v", ev)
	}
	for _, want := range []rune{'a', 't', 'e'} {
		wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: want})
	}
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEscape})
	writeInput(t, stdin, "[201~KEPT\r")
	for _, want := range []rune{'K', 'E', 'P', 'T'} {
		wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: want})
	}
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("retained Escape prefix emitted an extra event: %+v", ev)
	}
}

func TestTerminalInputExpiredEscapeMatchesFragmentedLateClose(t *testing.T) {
	reader, stdin := testTerminalInput(t)
	writeInput(t, stdin, pasteStart+"old paste")
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("incomplete paste emitted an event: %+v", ev)
	}
	reader.lastRead = time.Now().Add(-pasteIdleWait)
	writeInput(t, stdin, "\x1b")
	if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
		t.Fatalf("Escape was released early: %+v", ev)
	}
	if ev, ok := reader.PollEvent(pasteIdleWait + time.Second); !ok || ev != (tui.KeyEvent{Key: tui.KeyEscape}) {
		t.Fatalf("lone Escape after paste expiry was not delivered: %+v", ev)
	}
	writeInput(t, stdin, "[20")
	if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
		t.Fatalf("partial close after the expired Escape was released as keys: %+v", ev)
	}
	writeInput(t, stdin, "1~KEPT\r")
	for _, want := range []rune{'K', 'E', 'P', 'T'} {
		wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: want})
	}
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
}

func TestTerminalInputExpiredEscapeQuarantinesDamagedClose(t *testing.T) {
	reader, stdin := testTerminalInput(t)
	writeInput(t, stdin, pasteStart+"old paste")
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("incomplete paste emitted an event: %+v", ev)
	}
	reader.lastRead = time.Now().Add(-pasteIdleWait)
	writeInput(t, stdin, "\x1b")
	if ev, ok := reader.PollEvent(pasteIdleWait + time.Second); !ok || ev != (tui.KeyEvent{Key: tui.KeyEscape}) {
		t.Fatalf("lone Escape after paste expiry was not delivered: %+v", ev)
	}
	writeInput(t, stdin, "[20x\r")
	if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
		t.Fatalf("damaged close after the expired Escape leaked: %+v", ev)
	}
	writeInput(t, stdin, pasteEnd+"y\r")
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'y'})
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
}

func TestTerminalInputExpiryDuringReadKeepsRetainedState(t *testing.T) {
	// The deadline may pass while the process is paused and the next fragment is already queued.
	reader, stdin := testTerminalInput(t)
	writeInput(t, stdin, pasteStart+"old paste")
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("incomplete paste emitted an event: %+v", ev)
	}
	reader.lastRead = time.Now().Add(-pasteIdleWait)
	writeInput(t, stdin, "\x1b")
	if ev, ok := reader.PollEvent(0); ok || reader.recovery == nil {
		t.Fatalf("Escape must be quarantined: %+v", ev)
	}
	reader.recovery.until = time.Now().Add(-time.Second)
	writeInput(t, stdin, "[20")
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEscape})
	if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
		t.Fatalf("queued close fragment bypassed the retained prefix: %+v", ev)
	}
	writeInput(t, stdin, "1~KEPT\r")
	for _, want := range []rune{'K', 'E', 'P', 'T'} {
		wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: want})
	}
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
}

func TestTerminalInputJoinsSplitSS3AcrossLongGap(t *testing.T) {
	for _, recovery := range []bool{false, true} {
		t.Run(strconv.FormatBool(recovery), func(t *testing.T) {
			reader, stdin := testTerminalInput(t)
			events := make(chan tui.Event, 16)
			go func() {
				for {
					ev, ok := reader.PollEvent(-1)
					if !ok {
						close(events)
						return
					}
					events <- ev
				}
			}()
			next := func(want tui.Event) {
				t.Helper()
				select {
				case ev := <-events:
					if ev != want {
						t.Fatalf("input = %+v, want %+v", ev, want)
					}
				case <-time.After(2 * time.Second):
					t.Fatalf("timed out waiting for %+v", want)
				}
			}
			if recovery {
				writeInput(t, stdin, pasteStart+"old paste")
				time.Sleep(pasteIdleWait + 100*time.Millisecond)
			}
			writeInput(t, stdin, "\x1bO")
			time.Sleep(100 * time.Millisecond)
			writeInput(t, stdin, "DX\r")
			next(tui.KeyEvent{Key: tui.KeyLeft})
			next(tui.KeyEvent{Key: tui.KeyRune, Rune: 'X'})
			next(tui.KeyEvent{Key: tui.KeyEnter})
			reader.Close()
		})
	}
}

func TestTerminalInputRetainedFrameEscapeAnchorsDamageDetection(t *testing.T) {
	for _, tc := range []struct {
		tail, after string
		want        []tui.Event
	}{
		{"[20x\r", pasteEnd + "y\r", []tui.Event{tui.KeyEvent{Key: tui.KeyRune, Rune: 'y'}, tui.KeyEvent{Key: tui.KeyEnter}}},
		{"x", "", []tui.Event{tui.KeyEvent{Key: tui.KeyRune, Rune: 'x'}}},
	} {
		t.Run(strconv.Quote(tc.tail), func(t *testing.T) {
			t.Parallel()
			reader, stdin := testTerminalInput(t)
			writeInput(t, stdin, pasteStart+"abandoned\x1b")
			if ev, ok := reader.PollEvent(0); ok {
				t.Fatalf("incomplete paste emitted an event: %+v", ev)
			}
			reader.lastRead = time.Now().Add(-pasteIdleWait)
			writeInput(t, stdin, tc.tail)
			if tc.after != "" {
				if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
					t.Fatalf("damaged close after the retained frame Escape leaked: %+v", ev)
				}
				writeInput(t, stdin, tc.after)
			}
			for _, want := range tc.want {
				wantInput(t, reader, want)
			}
			if ev, ok := reader.PollEvent(0); ok {
				t.Fatalf("unexpected extra event: %+v", ev)
			}
		})
	}
}

func TestTerminalInputSplitKeyPrefixWaitsFromLatestFragment(t *testing.T) {
	reader, stdin := testTerminalInput(t)
	writeInput(t, stdin, pasteStart+"old paste")
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("incomplete paste emitted an event: %+v", ev)
	}
	reader.lastRead = time.Now().Add(-pasteIdleWait)
	events := make(chan tui.Event, 16)
	go func() {
		for {
			ev, ok := reader.PollEvent(-1)
			if !ok {
				close(events)
				return
			}
			events <- ev
		}
	}()
	for _, fragment := range []string{"\x1b", "[", "1;1", "DX\r"} {
		time.Sleep(650 * time.Millisecond)
		writeInput(t, stdin, fragment)
	}
	for _, want := range []tui.Event{
		tui.KeyEvent{Key: tui.KeyLeft}, tui.KeyEvent{Key: tui.KeyRune, Rune: 'X'}, tui.KeyEvent{Key: tui.KeyEnter},
	} {
		select {
		case ev := <-events:
			if ev != want {
				t.Fatalf("input = %+v, want %+v", ev, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for %+v", want)
		}
	}
	reader.Close()
}

func TestTerminalInputRetainedEscapeRenewsAcrossSlowDamageFragments(t *testing.T) {
	reader, stdin := testTerminalInput(t)
	writeInput(t, stdin, pasteStart+"abandoned\x1b")
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("incomplete paste emitted an event: %+v", ev)
	}
	reader.lastRead = time.Now().Add(-pasteIdleWait)
	if ev, ok := reader.PollEvent(pasteIdleWait + time.Second); ok {
		t.Fatalf("frame-trailing Escape was dispatched: %+v", ev)
	}
	for _, fragment := range []string{"[", "20", "x\r"} {
		time.Sleep(650 * time.Millisecond)
		writeInput(t, stdin, fragment)
		if ev, ok := reader.PollEvent(100 * time.Millisecond); ok {
			t.Fatalf("fragment %q released an event: %+v", fragment, ev)
		}
	}
	writeInput(t, stdin, pasteEnd+"y\r")
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'y'})
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
}

func TestTerminalInputDispatchedEscapeIsNotBorrowedByNewPaste(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		want        []tui.Event
	}{
		{"opener without its own Escape", "[200~OLD-TAIL\r\x1b[201~KEPT\r", []tui.Event{
			tui.KeyEvent{Key: tui.KeyRune, Rune: 'K'}, tui.KeyEvent{Key: tui.KeyRune, Rune: 'E'},
			tui.KeyEvent{Key: tui.KeyRune, Rune: 'P'}, tui.KeyEvent{Key: tui.KeyRune, Rune: 'T'}, tui.KeyEvent{Key: tui.KeyEnter},
		}},
		{"paste with its own Escape", "\x1b[200~NEW\x1b[201~", []tui.Event{pasteEvent{text: "NEW"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader, stdin := testTerminalInput(t)
			writeInput(t, stdin, pasteStart+"old paste")
			if ev, ok := reader.PollEvent(0); ok {
				t.Fatalf("incomplete paste emitted an event: %+v", ev)
			}
			reader.lastRead = time.Now().Add(-pasteIdleWait)
			writeInput(t, stdin, "\x1b")
			if ev, ok := reader.PollEvent(pasteIdleWait + time.Second); !ok || ev != (tui.KeyEvent{Key: tui.KeyEscape}) {
				t.Fatalf("lone Escape after paste expiry was not delivered: %+v", ev)
			}
			writeInput(t, stdin, tc.input)
			for _, want := range tc.want {
				wantInput(t, reader, want)
			}
			if ev, ok := reader.PollEvent(0); ok {
				t.Fatalf("unexpected extra event: %+v", ev)
			}
		})
	}
}

func TestTerminalInputSecondLoneEscapeAfterReleaseIsDelivered(t *testing.T) {
	reader, stdin := testTerminalInput(t)
	writeInput(t, stdin, pasteStart+"old paste")
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("incomplete paste emitted an event: %+v", ev)
	}
	reader.lastRead = time.Now().Add(-pasteIdleWait)
	for i := 1; i <= 2; i++ {
		writeInput(t, stdin, "\x1b")
		if ev, ok := reader.PollEvent(pasteIdleWait + time.Second); !ok || ev != (tui.KeyEvent{Key: tui.KeyEscape}) {
			t.Fatalf("Escape #%d after paste expiry was not delivered: %+v", i, ev)
		}
	}
	writeInput(t, stdin, "x\r")
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'x'})
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
}

func TestTerminalInputNavigationDoesNotReleaseSuspectPasteTail(t *testing.T) {
	for _, parts := range [][2]string{{"\x1b", "[D"}, {"\x1bO", "D"}} {
		t.Run(strconv.Quote(parts[0]), func(t *testing.T) {
			t.Parallel()
			reader, stdin := testTerminalInput(t)
			writeInput(t, stdin, pasteStart+"old paste")
			if ev, ok := reader.PollEvent(0); ok {
				t.Fatalf("incomplete paste emitted an event: %+v", ev)
			}
			reader.lastRead = time.Now().Add(-pasteIdleWait)
			writeInput(t, stdin, "late\r"+parts[0])
			if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
				t.Fatalf("partial key released the suspect tail: %+v", ev)
			}
			writeInput(t, stdin, parts[1])
			if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
				t.Fatalf("navigation bytes released the suspect tail: %+v", ev)
			}
			writeInput(t, stdin, pasteEnd+"y\r")
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'y'})
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
		})
	}
}

func TestTerminalInputCompleteMouseReportDoesNotReleaseTail(t *testing.T) {
	for _, first := range []string{"", "\x1b"} {
		t.Run(strconv.Quote(first), func(t *testing.T) {
			reader, stdin := testTerminalInput(t)
			writeInput(t, stdin, pasteStart+"old paste")
			if ev, ok := reader.PollEvent(0); ok {
				t.Fatalf("incomplete paste emitted an event: %+v", ev)
			}
			reader.lastRead = time.Now().Add(-pasteIdleWait)
			if first != "" {
				writeInput(t, stdin, first)
				if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
					t.Fatalf("partial arrow emitted an event: %+v", ev)
				}
				writeInput(t, stdin, "[D")
			}
			writeInput(t, stdin, "late\r\x1b[<64;23;9M")
			if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
				t.Fatalf("complete mouse report released the suspect tail: %+v", ev)
			}
			writeInput(t, stdin, pasteEnd+"x\r")
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'x'})
			wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
		})
	}
}

func TestTerminalInputRecognizesKittyEscapeDuringRecovery(t *testing.T) {
	reader, stdin := testTerminalInput(t)
	writeInput(t, stdin, pasteStart+"old paste")
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("incomplete paste emitted an event: %+v", ev)
	}
	reader.lastRead = time.Now().Add(-pasteIdleWait)
	writeInput(t, stdin, "\x1b[27u")
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEscape})
}

func TestTerminalInputKeepsOrdinaryKeyJoinAfterRecovery(t *testing.T) {
	reader, stdin := testTerminalInput(t)
	writeInput(t, stdin, pasteStart+"old paste")
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("incomplete paste emitted an event: %+v", ev)
	}
	reader.lastRead = time.Now().Add(-pasteIdleWait)
	writeInput(t, stdin, "\x1bO")
	if ev, ok := reader.PollEvent(0); ok || reader.recovery == nil {
		t.Fatalf("partial SS3 was not buffered: %+v", ev)
	}
	reader.lastRead = time.Now().Add(-2 * escapeJoinWait)
	reader.recovery.until = time.Now().Add(-escapeJoinWait)
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("partial SS3 was flushed at handoff: %+v", ev)
	}
	writeInput(t, stdin, "Dx\r")
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyLeft})
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'x'})
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
}

func TestTerminalInputReplaysConsecutiveSplitReports(t *testing.T) {
	reader, stdin := testTerminalInput(t)
	writeInput(t, stdin, pasteStart+"old paste")
	if ev, ok := reader.PollEvent(0); ok {
		t.Fatalf("incomplete paste emitted an event: %+v", ev)
	}
	reader.lastRead = time.Now().Add(-pasteIdleWait)
	for _, fragment := range []string{"x\x1b", "[D\x1b", "[<64;23;9M\x1b"} {
		writeInput(t, stdin, fragment)
		if ev, ok := reader.PollEvent(4 * escapeJoinWait); ok {
			t.Fatalf("incomplete sequence emitted an event: %+v", ev)
		}
	}
	writeInput(t, stdin, "[Dy\r")
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'x'})
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyLeft})
	wantInput(t, reader, tui.MouseEvent{Button: tui.MouseWheelUp, Action: tui.MousePress, X: 22, Y: 8})
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyLeft})
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyRune, Rune: 'y'})
	wantInput(t, reader, tui.KeyEvent{Key: tui.KeyEnter})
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
