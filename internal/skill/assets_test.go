package skill

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testSchema = `{"type":"object","properties":{},"description":"Schema description"}`

func packageDoc(name, schemaPath, scriptPath, extra string) string {
	return doc(name, "Directory skill", extra+"tools:\n  - name: status_check\n    schema: '"+schemaPath+"'\n    script: '"+scriptPath+"'\n", "# Package\n")
}

func TestDirectorySkillSnapshotsAssets(t *testing.T) {
	user := t.TempDir()
	docPath := writeFile(t, user, "example/SKILL.md", packageDoc("example-skill", "args/schema.json", "src/run.js", "allowed-tools: [skill__example-skill__status_check]\n"))
	writeFile(t, user, "example/args/schema.json", testSchema)
	path := writeFile(t, user, "example/src/run.js", "const result = 1;\n")
	c := New(user, knownBuiltin, nil)
	scan(t, c, "")
	d := load(t, c, "example-skill")
	if d.Path != docPath || len(d.Tools) != 1 {
		t.Fatalf("directory definition: %+v", d)
	}
	tool := d.Tools[0]
	if tool.Path != path || tool.Name != "skill__example-skill__status_check" || tool.Script != "const result = 1;\n" || string(tool.Schema) != testSchema || tool.Description != "Schema description" {
		t.Fatalf("directory tool: %+v", tool)
	}
	writeFile(t, user, "example/src/run.js", "const result = 2;\n")
	updated := load(t, c, "example-skill")
	if updated.Tools[0].Script != "const result = 2;\n" || d.Tools[0].Script != "const result = 1;\n" {
		t.Fatalf("asset snapshot not isolated: before=%q after=%q", d.Tools[0].Script, updated.Tools[0].Script)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Load("example-skill"); err == nil {
		t.Fatal("load succeeded with a missing script")
	}
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func TestInvalidDirectoryAssetsDoNotMaskFallback(t *testing.T) {
	for _, tc := range []struct {
		name, schemaPath, scriptPath, want string
		prepare                            func(*testing.T, string)
	}{
		{"parent", "schema.json", "../outside.js", "unsafe asset path", nil},
		{"cleaned traversal", "schema.json", "src/../run.js", "unsafe asset path", nil},
		{"absolute", "schema.json", "/tmp/skill.js", "unsafe asset path", nil},
		{"windows separator", "schema.json", `src\run.js`, "unsafe asset path", nil},
		{"windows volume", "C:/schema.json", "run.js", "unsafe asset path", nil},
		{"dot", "./schema.json", "run.js", "unsafe asset path", nil},
		{"empty", "", "run.js", "unsafe asset path", nil},
		{"missing", "schema.json", "missing.js", "missing.js", nil},
		{"directory", "schema.json", "src", "not a regular file", func(t *testing.T, root string) {
			writeFile(t, root, "pkg/src/run.js", "1;")
		}},
		{"linked file", "schema.json", "linked.js", "symlinks are not allowed", func(t *testing.T, root string) {
			symlink(t, "run.js", filepath.Join(root, "pkg", "linked.js"))
		}},
		{"linked directory", "schema.json", "linked/run.js", "symlinks are not allowed", func(t *testing.T, root string) {
			writeFile(t, root, "pkg/src/run.js", "1;")
			symlink(t, "src", filepath.Join(root, "pkg", "linked"))
		}},
		{"outside symlink", "schema.json", "linked.js", "symlinks are not allowed", func(t *testing.T, root string) {
			outside := writeFile(t, root, "outside.js", "1;")
			symlink(t, outside, filepath.Join(root, "pkg", "linked.js"))
		}},
		{"malformed schema", "schema.json", "run.js", "invalid JSON schema", func(t *testing.T, root string) {
			writeFile(t, root, "pkg/schema.json", `{"type":`)
		}},
		{"non-object schema", "schema.json", "run.js", "schema must be a JSON object", func(t *testing.T, root string) {
			writeFile(t, root, "pkg/schema.json", `null`)
		}},
		{"external schema", "schema.json", "run.js", "invalid JSON schema", func(t *testing.T, root string) {
			writeFile(t, root, "pkg/schema.json", `{"$ref":"https://example.test/external.json"}`)
		}},
		{"oversized schema", "schema.json", "run.js", "exceeds", func(t *testing.T, root string) {
			writeFile(t, root, "pkg/schema.json", strings.Repeat(" ", maxSchemaBytes+1))
		}},
		{"oversized script", "schema.json", "run.js", "exceeds", func(t *testing.T, root string) {
			writeFile(t, root, "pkg/run.js", strings.Repeat("x", maxScriptBytes+1))
		}},
		{"oversized entry", "schema.json", "run.js", "exceeds", func(t *testing.T, root string) {
			writeFile(t, root, "pkg/SKILL.md", strings.Repeat("x", maxDocumentBytes+1))
		}},
		{"invalid script text", "schema.json", "run.js", "non-empty UTF-8 text", func(t *testing.T, root string) {
			writeFile(t, root, "pkg/run.js", "\x00")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := t.TempDir()
			writeFile(t, user, "pkg/SKILL.md", packageDoc("review", tc.schemaPath, tc.scriptPath, ""))
			writeFile(t, user, "pkg/schema.json", testSchema)
			writeFile(t, user, "pkg/run.js", "1;")
			if tc.prepare != nil {
				tc.prepare(t, user)
			}
			var problems []string
			c := New(user, knownBuiltin, func(err error) { problems = append(problems, err.Error()) })
			scan(t, c, "")
			if d := load(t, c, "review"); d.Source != "builtin" {
				t.Fatalf("invalid directory skill masked fallback: %+v", d)
			}
			if len(problems) != 1 || !strings.Contains(problems[0], tc.want) {
				t.Fatalf("want problem containing %q, got %v", tc.want, problems)
			}
		})
	}
}

func TestFlatAndSymlinkedEntriesCannotDeclareAssets(t *testing.T) {
	user, elsewhere := t.TempDir(), t.TempDir()
	writeFile(t, user, "review.md", packageDoc("review", "schema.json", "run.js", ""))
	outside := writeFile(t, elsewhere, "SKILL.md", doc("outside", "outside the source", "", ""))
	symlink(t, outside, filepath.Join(user, "linked.md"))
	symlink(t, elsewhere, filepath.Join(user, "linked-package"))
	writeFile(t, user, "package/other.txt", "")
	symlink(t, outside, filepath.Join(user, "package", "SKILL.md"))
	var problems []string
	c := New(user, knownBuiltin, func(err error) { problems = append(problems, err.Error()) })
	scan(t, c, "")
	if load(t, c, "review").Source != "builtin" || len(c.List()) != 3 || len(problems) != 4 {
		t.Fatalf("unexpected scan: %v; reports %v", c.List(), problems)
	}
}
