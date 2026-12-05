package skill

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func knownBuiltin(name string) bool {
	return slices.Contains([]string{"read", "glob", "grep", "bash"}, name)
}

func writeFile(t *testing.T, root, rel, data string) string {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func doc(name, description, fields, body string) string {
	return "---\nname: " + name + "\ndescription: " + description + "\n" + fields + "---\n" + body
}

func scan(t *testing.T, c *Catalog, project string) {
	t.Helper()
	if err := c.Scan(project); err != nil {
		t.Fatal(err)
	}
}

func load(t *testing.T, c *Catalog, name string) *Definition {
	t.Helper()
	d, err := c.Load(name)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func names(c *Catalog) []string {
	var out []string
	for _, info := range c.List() {
		out = append(out, info.Name)
	}
	return out
}

func TestBuiltins(t *testing.T) {
	c := New("", knownBuiltin, nil)
	scan(t, c, "")
	if got := names(c); !slices.Equal(got, []string{"commit", "review", "test"}) {
		t.Fatalf("builtins: %v", got)
	}
	for name, want := range map[string][]string{
		"commit": {"read", "glob", "grep", CommitToolName},
		"review": {"read", "glob", "grep", ReviewDiffToolName},
		"test":   {"read", "glob", "grep", "bash"},
	} {
		d := load(t, c, name)
		mode := "shared"
		if name == "review" {
			mode = "fork"
		}
		if d.Source != "builtin" || d.Path != "builtin/"+name+".md" || d.Description == "" || d.Body == "" ||
			d.Mode != mode || d.Context != "none" || d.Recent != 0 || !slices.Equal(d.AllowedTools, want) {
			t.Errorf("unexpected builtin: %+v", d)
		}
	}
}

func TestPriorityTrustAndInvalidFallback(t *testing.T) {
	user, project := t.TempDir(), t.TempDir()
	userCommit := writeFile(t, user, "different-filename.md", doc("commit", "user commit", "", "user"))
	projectCommit := writeFile(t, project, "package/SKILL.md", doc("commit", "project commit", "", "project"))
	writeFile(t, project, "only-project.md", doc("only-project", "project only", "", ""))
	writeFile(t, project, "deep/nested/SKILL.md", doc("hidden", "not scanned recursively", "", ""))
	writeFile(t, project, "deep/flat.md", doc("hidden-flat", "not scanned recursively", "", ""))
	writeFile(t, project, "ignored.txt", doc("ignored", "not markdown", "", ""))
	var problems []string
	c := New(user, knownBuiltin, func(err error) { problems = append(problems, err.Error()) })
	scan(t, c, "")
	if got := load(t, c, "commit"); got.Path != userCommit || got.Source != "user" || got.Body != "user" {
		t.Fatalf("user override: %+v", got)
	}
	if got := names(c); !slices.Equal(got, []string{"commit", "review", "test"}) {
		t.Fatalf("untrusted project appeared in discovery: %v", got)
	}
	scan(t, c, project)
	if got := load(t, c, "commit"); got.Path != projectCommit || got.Source != "project" || got.Body != "project" {
		t.Fatalf("project override: %+v", got)
	}
	if got := names(c); !slices.Equal(got, []string{"commit", "only-project", "review", "test"}) {
		t.Fatalf("trusted project discovery: %v", got)
	}
	if len(problems) != 0 {
		t.Fatalf("unexpected reports: %v", problems)
	}
	writeFile(t, project, "package/SKILL.md", "not frontmatter")
	projectReview := writeFile(t, project, "review.md", doc("review", "fork", "mode: fork\ncontext: summary\n", "project review"))
	writeFile(t, project, "test.md", doc("test", "invalid mode", "mode: other\n", ""))
	scan(t, c, project)
	if d := load(t, c, "review"); d.Path != projectReview || d.Mode != "fork" || d.Context != "summary" || d.Body != "project review" {
		t.Fatalf("valid fork did not override the builtin: %+v", d)
	}
	if load(t, c, "commit").Path != userCommit || load(t, c, "test").Source != "builtin" {
		t.Fatal("invalid project skills masked a lower source")
	}
	if len(problems) != 2 || !strings.Contains(problems[0], projectCommit) || !strings.Contains(problems[1], "invalid skill mode") {
		t.Fatalf("invalid files should be reported, not fork skills: %v", problems)
	}
}

func TestConflictsSkipOnlyTheirSource(t *testing.T) {
	user, project := t.TempDir(), t.TempDir()
	writeFile(t, user, "commit.md", doc("commit", "first", "allowed-tools: [unknown]\n", ""))
	writeFile(t, user, "duplicate/SKILL.md", doc("commit", "second", "", ""))
	writeFile(t, user, "unique.md", doc("unique", "unique", "", ""))
	writeFile(t, project, "commit.md", doc("commit", "winner", "", ""))
	var problems []string
	c := New(user, knownBuiltin, func(err error) { problems = append(problems, err.Error()) })
	scan(t, c, project)
	if load(t, c, "commit").Source != "project" || load(t, c, "unique").Source != "user" {
		t.Fatal("duplicate user entries affected another name or source")
	}
	if len(problems) != 1 || !strings.Contains(problems[0], "conflicting user skill") || !strings.Contains(problems[0], "SKILL.md") {
		t.Fatalf("missing conflict report: %v", problems)
	}
	scan(t, c, "")
	if load(t, c, "commit").Source != "builtin" {
		t.Fatal("duplicate user entries masked an embedded skill")
	}
}

func TestUnknownToolsScanRetentionAndProjectPurge(t *testing.T) {
	user, oldProject, nextProject := t.TempDir(), t.TempDir(), t.TempDir()
	writeFile(t, user, "commit.md", doc("commit", "user fallback", "", ""))
	writeFile(t, oldProject, "commit.md", doc("commit", "old project override", "", ""))
	writeFile(t, oldProject, "old-project.md", doc("old-project", "old project only", "", ""))
	c := New(user, knownBuiltin, nil)
	scan(t, c, oldProject)
	writeFile(t, oldProject, "bad.md", doc("bad", "unknown tool", "allowed-tools: [mcp__example__missing]\n", ""))
	if err := c.Scan(oldProject); err == nil || !strings.Contains(err.Error(), "mcp__example__missing") {
		t.Fatalf("expected unknown tool error, got %v", err)
	}
	if load(t, c, "commit").Source != "project" || !slices.Contains(names(c), "old-project") || slices.Contains(names(c), "bad") {
		t.Fatalf("failed same-project scan changed catalog: %v", c.List())
	}
	writeFile(t, nextProject, "bad.md", doc("bad", "unknown tool", "allowed-tools: [missing]\n", ""))
	if err := c.Scan(nextProject); err == nil {
		t.Fatal("expected new-project scan to fail")
	}
	if _, err := c.Load("old-project"); err == nil || load(t, c, "commit").Source != "user" {
		t.Fatalf("failed project switch retained old project: %v", c.List())
	}
	if err := os.Remove(filepath.Join(oldProject, "bad.md")); err != nil {
		t.Fatal(err)
	}
	scan(t, c, oldProject)
	writeFile(t, user, "bad.md", doc("bad", "unknown tool", "allowed-tools: [missing]\n", ""))
	if err := c.Scan(""); err == nil || load(t, c, "commit").Source != "user" || slices.Contains(names(c), "old-project") {
		t.Fatalf("failed untrusted scan should purge old project: %v; %v", err, c.List())
	}
	fresh := New(user, knownBuiltin, nil)
	if err := fresh.Scan(""); err == nil || len(fresh.List()) != 0 {
		t.Fatalf("startup should fail without publishing a partial catalog: %v; %v", err, fresh.List())
	}
}

func TestExecutionFrontmatter(t *testing.T) {
	for _, tc := range []struct {
		name, fields, mode, context string
		recent                      int
		wantErr                     string
	}{
		{"defaults", "", "shared", "none", 0, ""},
		{"shared none", "mode: shared\ncontext: none\n", "shared", "none", 0, ""},
		{"fork defaults", "mode: fork\n", "fork", "none", 0, ""},
		{"fork none", "mode: fork\ncontext: none\n", "fork", "none", 0, ""},
		{"fork summary", "mode: fork\ncontext: summary\n", "fork", "summary", 0, ""},
		{"fork recent min", "mode: fork\ncontext: recent\nrecent: 1\n", "fork", "recent", 1, ""},
		{"fork recent max", "mode: fork\ncontext: recent\nrecent: 100\n", "fork", "recent", 100, ""},
		{name: "shared summary", fields: "context: summary\n", wantErr: "requires mode: fork"},
		{name: "shared recent", fields: "mode: shared\ncontext: recent\nrecent: 2\n", wantErr: "requires mode: fork"},
		{name: "unknown context", fields: "mode: fork\ncontext: all\n", wantErr: "invalid skill context"},
		{name: "null context", fields: "mode: fork\ncontext: null\n", wantErr: "expected a string"},
		{name: "empty context", fields: "mode: fork\ncontext: ''\n", wantErr: "invalid skill context"},
		{name: "recent without context", fields: "mode: fork\nrecent: 2\n", wantErr: "only allowed"},
		{name: "recent with summary", fields: "mode: fork\ncontext: summary\nrecent: 2\n", wantErr: "only allowed"},
		{name: "null recent without context", fields: "mode: fork\nrecent: null\n", wantErr: "only allowed"},
		{name: "missing recent", fields: "mode: fork\ncontext: recent\n", wantErr: "integer from 1 to 100"},
		{name: "recent too low", fields: "mode: fork\ncontext: recent\nrecent: 0\n", wantErr: "integer from 1 to 100"},
		{name: "recent too high", fields: "mode: fork\ncontext: recent\nrecent: 101\n", wantErr: "integer from 1 to 100"},
		{name: "recent string", fields: "mode: fork\ncontext: recent\nrecent: '2'\n", wantErr: "integer from 1 to 100"},
		{name: "recent float", fields: "mode: fork\ncontext: recent\nrecent: 2.0\n", wantErr: "integer from 1 to 100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := parseDefinition(Info{}, []byte(doc("example", "test execution fields", tc.fields, "")), nil)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("want %q, got %+v, %v", tc.wantErr, d, err)
				}
				return
			}
			if err != nil || d.Mode != tc.mode || d.Context != tc.context || d.Recent != tc.recent {
				t.Fatalf("unexpected definition: %+v, %v", d, err)
			}
		})
	}
}

func TestLoadRereadsAndRejectsDrift(t *testing.T) {
	user := t.TempDir()
	writeFile(t, user, "review.md", doc("review", "original", "", "original body"))
	c := New(user, knownBuiltin, nil)
	scan(t, c, "")
	if d := load(t, c, "review"); d.AllowedTools != nil || d.Model != "" {
		t.Fatalf("omitted fields changed meaning: %+v", d)
	}
	updated := doc("review", "updated", "model: selected-model\nmode: shared\nallowed-tools: []\n", "# Updated\n---\nBody continues\n")
	writeFile(t, user, "review.md", "\ufeff"+strings.ReplaceAll(updated, "\n", "\r\n"))
	if d := load(t, c, "review"); d.AllowedTools == nil || len(d.AllowedTools) != 0 || d.Model != "selected-model" || d.Body != "# Updated\r\n---\r\nBody continues\r\n" || d.Description != "updated" {
		t.Fatalf("hot update not loaded exactly: %+v", d)
	}
	for _, tc := range []struct{ data, want string }{
		{doc("renamed", "different name", "", ""), "changed name"},
		{doc("review", "tool error", "allowed-tools: [vanished]\n", ""), "unknown tools"},
		{doc("review", "null list", "allowed-tools: null\n", ""), "must be a list"},
		{doc("review", "null entry", "allowed-tools: [null]\n", ""), "non-empty strings"},
		{doc("review", "invalid fork", "mode: fork\ncontext: recent\n", ""), "requires recent"},
		{"broken", "missing YAML frontmatter"},
	} {
		writeFile(t, user, "review.md", tc.data)
		if _, err := c.Load("review"); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("want load error containing %q, got %v", tc.want, err)
		}
	}
	if got := c.List()[1].Description; got != "original" {
		t.Fatalf("Load changed discovery metadata: %q", got)
	}
	scan(t, c, "")
	if load(t, c, "review").Source != "builtin" {
		t.Fatal("rescan did not restore fallback after invalid override")
	}
}
