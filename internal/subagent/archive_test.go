package subagent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"eicode/internal/llm"
)

func TestArchiveRoundTripAndSessionIsolation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "archive")
	m := New(dir, 0)
	defer m.Close()
	opts := Options{Session: "../../session", Workspace: "original", Label: "look", Role: "explore", Task: "inspect", Background: true}
	messages := []llm.Message{{Role: llm.RoleAssistant, Origin: llm.OriginReminder, Blocks: []llm.Block{
		{Kind: llm.BlockThinking, Signature: "signature", Redacted: true},
		{Kind: llm.BlockToolUse, ToolUse: &llm.ToolUse{ID: "call", Name: "read", Input: []byte(`{"interrupted`)}},
	}}, {Role: llm.RoleUser, Blocks: []llm.Block{
		{Kind: llm.BlockToolResult, ToolResult: &llm.ToolResult{
			ToolID: "call", Name: "read", Content: "tool result", Diff: "diff", PermRuleID: "rule", PermReason: "reason", Spill: "spill",
			Calls:  []llm.NestedCall{{Name: "nested", ElapsedMS: 17}},
			Images: []llm.Image{{MIMEType: "image/png", Path: "image", Data: []byte{1, 2, 3}}},
		}},
	}}}
	want := Result{Status: "completed", Text: "summary", Workspace: "retained", Changes: "one file", Usage: llm.Usage{CachedTokens: 10}, Messages: messages}
	task := startTask(t, m, t.Context(), opts, func(context.Context, *Task) Result { return want })
	got := waitTask(t, task)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("task result = %+v", got)
	}
	got.Messages[0].Blocks[1].ToolUse.Input[0] = 'X'
	got.Messages[1].Blocks[0].ToolResult.Images[0].Data[0] = 99
	if !reflect.DeepEqual(task.Result(), want) {
		t.Fatal("caller mutated the task's result")
	}
	m.Close()

	var paths []string
	if err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if info.Mode().Perm() != 0o700 {
				t.Errorf("directory permissions = %o", info.Mode().Perm())
			}
		} else {
			if info.Mode().Perm() != 0o600 || entry.Name() != task.ID+archiveSuffix {
				t.Errorf("unexpected archive entry %s (%o)", path, info.Mode().Perm())
			}
			paths = append(paths, path)
		}
		return nil
	}); err != nil || len(paths) != 1 {
		t.Fatalf("archive paths = %v, error = %v", paths, err)
	}

	reopened := New(dir, 0)
	defer reopened.Close()
	r, err := reopened.Detail(task.ID, opts.Session)
	if err != nil || r.ID != task.ID || r.Session != opts.Session || r.Role != opts.Role || r.Label != opts.Label || r.Task != opts.Task ||
		r.Workspace != opts.Workspace || !r.Background || r.Started.IsZero() || r.Ended.Before(r.Started) || !reflect.DeepEqual(r.Result, want) {
		t.Fatalf("archive round trip = %+v, error = %v", r, err)
	}
	if records := reopened.List(opts.Session); len(records) != 1 || records[0].ID != task.ID || records[0].Messages != nil {
		t.Fatalf("archived list = %+v", records)
	}
	if _, err := reopened.Detail(task.ID, "another session"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("wrong session: %v", err)
	}
	if _, err := reopened.Detail("../"+task.ID, opts.Session); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unsafe task ID: %v", err)
	}
	if len(reopened.List("another session")) != 0 || len(reopened.Take(opts.Session)) != 0 {
		t.Fatal("archived task leaked or was redelivered")
	}
	if err := os.Rename(paths[0], paths[0]+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(paths[0]+".moved", paths[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Detail(task.ID, opts.Session); err == nil || len(reopened.List(opts.Session)) != 0 {
		t.Fatal("archive reader accepted a symlink")
	}
}

func TestStartRejectsSymlinkArchive(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "redirect")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	m := New(link, 0)
	defer m.Close()
	if _, err := m.Start(t.Context(), Options{Session: "session"}, waitForCancellation); err == nil {
		t.Fatal("Start accepted a symlink archive")
	}
}
