package tool

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestEditDiffShowsChangeAtOriginalLineNumbers(t *testing.T) {
	r, cwd := mustRegistry(t)
	path := filepath.Join(cwd, "note.txt")
	before := strings.Repeat("unrelated\n", 30) + "close 1\nclose 2\nclose 3\nold\nnext\nfinal"
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	res := run(t, r, "edit", `{"path":"note.txt","old_text":"old","new_text":"new"}`)
	if res.IsError || res.Content != "Replaced 1 occurrence in note.txt at line 34 (3 -> 3 bytes)." {
		t.Fatalf("unexpected edit result: %+v", res)
	}
	for _, want := range []string{"@@ -31,6 +31,6 @@", "\n close 3\n-old\n+new\n next\n", "\\ No newline at end of file"} {
		if !strings.Contains(res.Diff, want) {
			t.Fatalf("missing %q in diff: %q", want, res.Diff)
		}
	}
	if strings.Contains(res.Diff, "unrelated") {
		t.Fatalf("diff includes distant context: %q", res.Diff)
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != strings.Replace(before, "old", "new", 1) {
		t.Fatalf("written content differs from the edit: %s (%v)", after, err)
	}
}

func TestEditDiffNormalizesCRLFOnlyForDisplay(t *testing.T) {
	change, err := applyEdit([]byte("one\r\ntwo\r\n"), "two", "TWO", "crlf.txt")
	if err != nil || change.text != "one\r\nTWO\r\n" {
		t.Fatalf("CRLF content changed unexpectedly: %+v (%v)", change, err)
	}
	if !strings.Contains(change.diff, "\n-two\n+TWO\n") || strings.Contains(change.diff, "\r") {
		t.Fatalf("CRLF display diff: %q", change.diff)
	}
}

func TestWriteToolDoesNotReturnDiff(t *testing.T) {
	r, _ := mustRegistry(t)
	res := run(t, r, "write", `{"path":"note.txt","content":"hello"}`)
	if res.IsError || res.Diff != "" {
		t.Fatalf("write should return text without a diff: %+v", res)
	}
}

func TestReplacementDiffBoundsPreview(t *testing.T) {
	const before = "unchanged\nold\n"
	const start = len("unchanged\n")
	const end = start + len("old")
	for _, tt := range []struct {
		name string
		size int
		want string
	}{
		{"truncated", maxEditDiffBytes, "[diff truncated]"},
		{"too large", maxEditWindowBytes, "[diff omitted: change is too large to display]"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			after := strings.Repeat("\u754c", tt.size)
			diff, err := replacementDiff("wide.txt", before, start, end, after)
			if err != nil || len(diff) > maxEditDiffBytes || !utf8.ValidString(diff) || !strings.HasSuffix(diff, tt.want) {
				t.Fatalf("invalid preview: len=%d tail=%q err=%v", len(diff), tail(diff, 80), err)
			}
		})
	}
}
