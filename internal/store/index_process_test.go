package store

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"eicode/internal/filelock"
)

func TestMetaSummaryMergesAcrossProcesses(t *testing.T) {
	const fixture = "EICODE_META_SUMMARY_ARCHIVE"
	if archive := os.Getenv(fixture); archive != "" {
		fmt.Println("ready")
		if err := UpdateSummary(archive, "generated title", "background summary", 2); err != nil {
			t.Fatal(err)
		}
		return
	}
	setup(t)
	s := openFixture(t, t.TempDir(), "")
	for _, text := range []string{"first", "second"} {
		if err := s.AppendTurn(Turn{User: text}); err != nil {
			t.Fatal(err)
		}
	}
	archive := s.Archive()
	dir, err := os.OpenRoot(filepath.Dir(archive))
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	lock, err := filelock.Open(ctx, dir, metaLockName)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMetaSummaryMergesAcrossProcesses$")
	cmd.Env = append(os.Environ(), fixture+"="+archive)
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			cancel()
			_ = cmd.Wait()
		}
	}()
	out := bufio.NewReader(stdout)
	if line, err := out.ReadString('\n'); line != "ready\n" || err != nil {
		t.Fatalf("summary process did not start: %q, %v", line, err)
	}
	updated := make(chan struct {
		line string
		err  error
	}, 1)
	go func() {
		line, err := out.ReadString('\n')
		updated <- struct {
			line string
			err  error
		}{line, err}
	}()
	select {
	case got := <-updated:
		t.Fatalf("summary process completed with metadata locked: %q, %v", got.line, got.err)
	case <-time.After(70 * time.Millisecond):
	}
	// Advance the sidecar while the background writer is waiting on the lock.
	m := readMeta(archive)
	m.Title, m.TitleSource = "custom title", TitleCustom
	m.MessageCount = 5
	if err := writeMeta(archive, *m); err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if got := <-updated; got.line != "PASS\n" || got.err != nil {
		t.Fatalf("summary process output: %q, %v", got.line, got.err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	m = readMeta(archive)
	if m == nil || m.Title != "custom title" || m.Summary != "background summary" || m.SummaryTurns != 2 || m.MessageCount != 5 {
		t.Fatalf("metadata lost a concurrent update: %+v", m)
	}
}

func TestDeleteSessionAndLateSummary(t *testing.T) {
	setup(t)
	cwd := t.TempDir()
	s := openFixture(t, cwd, "")
	if err := s.AppendTurn(Turn{User: "first"}); err != nil {
		t.Fatal(err)
	}
	if err := Delete(cwd, s.ID); !errors.Is(err, ErrArchiveBusy) {
		t.Fatalf("delete with active writer returned %v", err)
	}
	archive := s.Archive()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := Delete(cwd, s.ID); err != nil {
		t.Fatal(err)
	}
	if err := UpdateSummary(archive, "old title", "late summary", 2); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{archive, metaPath(archive)} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("deleted session artifact %s: %v", path, err)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(archive), metaLockName)); err != nil {
		t.Fatalf("metadata lock file did not survive deletion: %v", err)
	}
}
