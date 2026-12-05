package subagent

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeRole(t *testing.T, dir, file, data string) {
	t.Helper()
	path := filepath.Join(dir, file)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func roleDoc(name, description, extra string) string {
	return "---\nname: " + name + "\ndescription: " + description + "\n" + extra + "---\nInstructions.\n"
}

func TestLoadRolesSourcesAndVerification(t *testing.T) {
	project, user, plugin := t.TempDir(), t.TempDir(), t.TempDir()
	writeRole(t, plugin, "overview.md", roleDoc("explore", "plugin", ""))
	writeRole(t, plugin, "addon.md", roleDoc("addon", "plugin", ""))
	writeRole(t, plugin, "planner.md", roleDoc("plan", "plugin", ""))
	writeRole(t, user, "overview.md", roleDoc("explore", "user", ""))
	writeRole(t, user, "addon.md", roleDoc("addon", "user", ""))
	writeRole(t, project, "overview/ROLE.md", roleDoc("explore", "project", "model: custom\nmode: strict\nmax_turns: 6\nallowed-tools: []\ndeny: [bash]\nbackground-write: true\n"))
	roles, errs := LoadRoles(project, user, plugin, false)
	if len(errs) != 0 || len(roles) != 4 || roles["plan"].Description == "plugin" || roles["addon"].Description != "user" || roles["general"].Allow != nil {
		t.Fatalf("role sources = %+v, errors = %v", roles, errs)
	}
	want := Role{Name: "explore", Description: "project", Body: "Instructions.\n", Model: "custom", Mode: "strict", MaxTurns: 6, Allow: []string{}, Deny: []string{"bash"}, BackgroundWrite: true}
	if got := roles["explore"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("role = %+v", got)
	}
	if _, ok := roles["verify"]; ok {
		t.Fatal("verification role enabled by default")
	}
	roles, errs = LoadRoles("", user, plugin, true)
	if len(errs) != 0 || roles["explore"].Description != "user" || roles["verify"].Body == "" {
		t.Fatalf("untrusted project or verification gate failed: roles = %+v, errors = %v", roles, errs)
	}
}

func TestLoadRolesSkipsBadDefinitions(t *testing.T) {
	project, user := t.TempDir(), t.TempDir()
	writeRole(t, user, "recover.md", roleDoc("recover", "user", ""))
	writeRole(t, project, "duplicate-a.md", roleDoc("recover", "first", ""))
	writeRole(t, project, "duplicate-b.md", roleDoc("recover", "second", ""))
	writeRole(t, project, "bad-mode.md", roleDoc("mode", "bad", "mode: unknown\n"))
	writeRole(t, project, "bad-name.md", roleDoc("../escape", "bad", ""))
	writeRole(t, project, "bad-limit.md", roleDoc("bad-limit", "bad", "max-turns: -10\n"))
	writeRole(t, project, "bad-types.md", roleDoc("bad-types", "bad", "allow: [true]\n"))
	writeRole(t, project, "bad-alias.md", roleDoc("bad-alias", "bad", "max-turns: 10\nmax_turns: 20\n"))
	writeRole(t, project, "large.md", strings.Repeat("X", maxRoleBytes+1))
	if err := os.Symlink(filepath.Join(user, "recover.md"), filepath.Join(project, "symlink.md")); err != nil {
		t.Fatal(err)
	}
	roles, errs := LoadRoles(project, user, "", false)
	if len(errs) != 8 || len(roles) != 4 || roles["recover"].Description != "user" {
		t.Fatalf("roles = %+v, errors = %v", roles, errs)
	}
}
