package memory

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const memoryProcessFixture = "EICODE_MEMORY_PROCESS_FIXTURE"

// TestMemoryProcessFixture is the worker for the cross-process store tests.
func TestMemoryProcessFixture(t *testing.T) {
	if os.Getenv(memoryProcessFixture) != "1" {
		return
	}
	args := os.Args[len(os.Args)-6:]
	s := New(args[0], args[1])
	sc, op, name, text := Scope(args[2]), args[3], args[4], args[5]
	if op == "hold" {
		locks, err := s.lockScopes(context.Background(), sc == ScopeProject)
		if err != nil {
			t.Fatal(err)
		}
		defer locks.close()
		fmt.Println("ready")
		_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		return
	}
	snapshot, err := s.snapshot(context.Background(), []Scope{sc}, false)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fixture snapshot failed: %v\n", err)
		t.Fatal(err)
	}
	v := snapshot.versions[sc]
	fmt.Printf("ready %d\n", v)
	if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	ty := TypeUser
	if sc == ScopeProject {
		ty = TypeProject
	}
	n, skipped, err := s.Apply(map[Scope]uint64{sc: v}, []Change{
		{Op: op, Type: ty, Name: name, Description: text, Body: text},
	})
	if errors.Is(err, ErrStale) {
		fmt.Println("stale")
		return
	}
	if n != 1 || len(skipped) != 0 || err != nil {
		t.Fatalf("apply count=%d skipped=%v err=%v", n, skipped, err)
	}
	fmt.Println("applied")
}

type memoryPeer struct {
	cmd   *exec.Cmd
	input io.WriteCloser
	out   *bufio.Reader
}

func startMemoryPeer(t *testing.T, s *Store, sc Scope, op, name, text string) *memoryPeer {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMemoryProcessFixture$", "--",
		s.userDir, s.projDir, string(sc), op, name, text)
	cmd.Env = append(os.Environ(), memoryProcessFixture+"=1")
	cmd.Stderr = os.Stderr
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		input.Close()
		if cmd.ProcessState == nil {
			cancel()
			_ = cmd.Wait()
		}
	})
	return &memoryPeer{cmd: cmd, input: input, out: bufio.NewReader(out)}
}

func (p *memoryPeer) read(t *testing.T) string {
	t.Helper()
	line, err := p.out.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(line)
}

func (p *memoryPeer) release(t *testing.T) {
	t.Helper()
	if _, err := io.WriteString(p.input, "apply\n"); err != nil {
		t.Fatal(err)
	}
}

func (p *memoryPeer) finish(t *testing.T) string {
	t.Helper()
	result := p.read(t)
	if err := p.cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestMemoryConcurrentProcessesOneWriter(t *testing.T) {
	for _, sc := range []Scope{ScopeUser, ScopeProject} {
		t.Run(string(sc), func(t *testing.T) {
			s := newStore(t)
			ty := TypeUser
			other := New(s.userDir, t.TempDir())
			if sc == ScopeProject {
				ty = TypeProject
				other = New(t.TempDir(), s.projDir)
			}
			writeMemoryFixture(t, filepath.Join(s.Dir(sc), "same.md"), Note{
				Name: "same", Type: ty, Description: "original", Body: "original",
			}.Render())
			a := startMemoryPeer(t, s, sc, "update", "same", "from-A")
			b := startMemoryPeer(t, other, sc, "update", "same", "from-B")
			first, second := a.read(t), b.read(t)
			if !strings.HasPrefix(first, "ready ") || first != second {
				t.Fatalf("processes did not use the same version: %q, %q", first, second)
			}
			a.release(t)
			b.release(t)
			var winner string
			switch results := [2]string{a.finish(t), b.finish(t)}; results {
			case [2]string{"applied", "stale"}:
				winner = "from-A"
			case [2]string{"stale", "applied"}:
				winner = "from-B"
			default:
				t.Fatalf("expected one writer and one stale result, got %v", results)
			}
			note, err := s.ReadByName(sc, "same")
			if err != nil || note.Body != winner {
				t.Fatalf("stored note = %+v, err=%v, want %q", note, err, winner)
			}
			checkMemoryFixture(t, filepath.Join(s.Dir(sc), IndexName), []byte("- [same](same.md) — "+winner+"\n"))
		})
	}
}

func TestMemoryProcessControlInvalidatesEmptySnapshot(t *testing.T) {
	for _, tc := range []struct {
		name  string
		scope Scope
		reset func(*Store) error
	}{
		{"clear-user", ScopeUser, func(s *Store) error { return s.Clear(ScopeUser) }},
		{"clear-project", ScopeProject, func(s *Store) error { return s.Clear(ScopeProject) }},
		{"disable-enable", ScopeProject, func(s *Store) error {
			if err := s.SetEnabled(false); err != nil {
				return err
			}
			return s.SetEnabled(true)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStore(t)
			if err := s.SetEnabled(true); err != nil {
				t.Fatal(err)
			}
			peer := startMemoryPeer(t, s, tc.scope, "add", "late", "old proposal")
			if got := peer.read(t); !strings.HasPrefix(got, "ready ") {
				t.Fatal(got)
			}
			if err := tc.reset(s); err != nil {
				t.Fatal(err)
			}
			peer.release(t)
			if got := peer.finish(t); got != "stale" {
				t.Fatalf("proposal before reset returned %q", got)
			}
			if _, err := s.ReadByName(tc.scope, "late"); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("note lookup returned %v", err)
			}
		})
	}
}

func TestMemoryProcessLockWaitAndRelease(t *testing.T) {
	s := newStore(t)
	expected := map[Scope]uint64{ScopeUser: s.Version(ScopeUser)}
	changes := []Change{{Op: "add", Type: TypeUser, Name: "saved", Description: "saved", Body: "saved"}}
	peer := startMemoryPeer(t, s, ScopeUser, "hold", "", "")
	if got := peer.read(t); got != "ready" {
		t.Fatal(got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 70*time.Millisecond)
	defer cancel()
	if n, _, err := s.apply(ctx, expected, changes, nil); n != 0 || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("apply during contention: count=%d err=%v", n, err)
	}
	if err := peer.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := peer.cmd.Wait(); err == nil {
		t.Fatal("holder should exit without releasing the lock explicitly")
	}
	if n, _, err := s.Apply(expected, changes); n != 1 || err != nil {
		t.Fatalf("apply after holder exited: count=%d err=%v", n, err)
	}
}
