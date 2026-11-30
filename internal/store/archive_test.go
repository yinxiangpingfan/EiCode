package store

import (
	"errors"
	"os"
	"os/exec"
	"testing"
)

func TestArchiveWriterExcludesOtherOpenersDuringRecovery(t *testing.T) {
	setup(t)
	cwd := t.TempDir()
	p := writeArchive(t, archiveDir(t, cwd), cwd, "locked", turnLine(t, userText("old")))
	appendArchive(t, p, `{"type":"turn","user":"half a record`)
	original := archiveText(t, p)
	writer := openFixture(t, cwd, "locked")
	for _, open := range []func() (*Session, error){
		func() (*Session, error) { return Open(cwd, "p", "m") },
		func() (*Session, error) { return OpenByID(cwd, "locked", "p", "m") },
	} {
		reader, err := open()
		if !errors.Is(err, ErrArchiveBusy) || !errors.Is(err, ErrArchiveReadOnly) || reader == nil {
			t.Fatalf("expected read-only snapshot of active archive: %v", err)
		}
		if reader.ID != writer.ID || reader.Archive() != p {
			t.Fatal("opening a busy archive switched sessions")
		}
		assertRecovered(t, reader, "半行")
		assertModelTexts(t, reader, "old")
		if err := reader.AppendTurn(Turn{User: "reader turn"}); !errors.Is(err, ErrArchiveReadOnly) {
			t.Fatalf("read-only append returned %v", err)
		}
		if err := reader.Rename("reader rename"); !errors.Is(err, ErrArchiveReadOnly) {
			t.Fatalf("read-only rename returned %v", err)
		}
		reader.Close()
	}
	if got := archiveText(t, p); got != original || readMeta(p) != nil {
		t.Fatal("open or read-only appends changed the busy archive")
	}
	if err := writer.AppendTurn(Turn{User: "writer turn"}); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	writer = openFixture(t, cwd, "")
	assertModelTexts(t, writer, "old", "writer turn")
}

func TestArchiveWriterLockReleasedOnProcessExit(t *testing.T) {
	const fixtureEnv = "EICODE_LOCK_FIXTURE"
	if path := os.Getenv(fixtureEnv); path != "" {
		f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := lockArchive(f); err != nil {
			t.Fatal(err)
		}
		os.Exit(17) // no Close, simulating an interrupted writer
	}
	setup(t)
	cwd := t.TempDir()
	p := writeArchive(t, archiveDir(t, cwd), cwd, "crash", turnLine(t, userText("old")))
	cmd := exec.Command(os.Args[0], "-test.run=^TestArchiveWriterLockReleasedOnProcessExit$")
	cmd.Env = append(os.Environ(), fixtureEnv+"="+p)
	out, err := cmd.CombinedOutput()
	var status *exec.ExitError
	if !errors.As(err, &status) || status.ExitCode() != 17 {
		t.Fatalf("test process failed to acquire the lock: %v\n%s", err, out)
	}
	s := openFixture(t, cwd, "crash")
	if err := s.AppendTurn(Turn{User: "after exit"}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	assertModelTexts(t, openFixture(t, cwd, ""), "old", "after exit")
}
