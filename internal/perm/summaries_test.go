package perm

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSummariesReportAppliedSnapshot(t *testing.T) {
	root := t.TempDir()
	paths := Paths{
		User:    filepath.Join(root, "user.yaml"),
		Local:   filepath.Join(root, "local.yaml"),
		Project: filepath.Join(root, "project.yaml"),
		Trust:   filepath.Join(root, "trusted"),
	}
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(paths.User, "rules: []\n")
	write(paths.Local, "rules: [\n")
	write(paths.Project, "rules:\n  - tool: bash\n    pattern: pwd\n    effect: deny\n")
	engine, err := New(root, paths)
	if err != nil {
		t.Fatal(err)
	}
	start := engine.Summaries()
	if len(start) != 3 || !start[2].Loaded || start[2].Rules != 0 || start[1].Loaded || !start[1].Ignored {
		t.Fatalf("expected loaded empty user rules and ignored project rules: %+v", start)
	}
	if err := engine.Trust(); err != nil {
		t.Fatal(err)
	}
	trusted := engine.Summaries()
	if trusted[0].Loaded || !trusted[0].Exists || trusted[0].Ignored || !trusted[1].Loaded || trusted[1].Rules != 1 {
		t.Fatalf("malformed local rules must not appear loaded: %+v", trusted)
	}
	write(paths.Local, "rules: []\n")
	if got := engine.Summaries()[0]; got.Loaded || !got.Exists {
		t.Fatalf("a file changed since loading must not appear applied: %+v", got)
	}
	if err := os.Remove(paths.Project); err != nil {
		t.Fatal(err)
	}
	if got := engine.Summaries()[1]; !got.Loaded || got.Exists || got.Rules != 1 {
		t.Fatalf("a removed file still has cached rules before reload: %+v", got)
	}
	if got := engine.Evaluate(ModeDefault, "bash", []byte(`{"command":"pwd"}`)); got.Kind != KindDeny {
		t.Fatalf("expected the cached project deny rule to still apply: %+v", got)
	}
	if err := engine.Reload(); err != nil {
		t.Fatal(err)
	}
	if got := engine.Summaries(); !got[0].Loaded || got[1].Loaded || got[1].Rules != 0 {
		t.Fatalf("expected the summary to reflect the reloaded layers: %+v", got)
	}
	write(paths.Project, "rules: []\n")
	if got := engine.Summaries()[1]; got.Loaded || !got.Exists || got.Ignored {
		t.Fatalf("a new file in a trusted project is present but not applied: %+v", got)
	}
}
