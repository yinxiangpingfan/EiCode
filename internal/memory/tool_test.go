package memory

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"eicode/internal/tool"
)

func TestMemoryToolChecksScopeAndNameAuthorization(t *testing.T) {
	s := newStore(t)
	writeMemoryFixture(t, filepath.Join(s.Dir(ScopeUser), "shared.md"), Note{Name: "shared", Type: TypeUser, Body: "user body"}.Render())
	writeMemoryFixture(t, filepath.Join(s.Dir(ScopeProject), "shared.md"), Note{Name: "shared", Type: TypeProject, Body: "project body"}.Render())
	writeMemoryFixture(t, filepath.Join(s.Dir(ScopeProject), "hidden.md"), Note{Name: "hidden", Type: TypeReference, Body: "hidden body"}.Render())

	if got := executeMemoryTool(t, NewTool(s, nil), `{"name":"shared"}`); !strings.Contains(got, "[memory:user | user | shared]") || !strings.Contains(got, "user body") {
		t.Fatalf("default scope: %q", got)
	}
	for _, raw := range []string{`{"scope":"project","name":"shared"}`, `{"name":"hidden"}`} {
		if got := executeMemoryTool(t, NewTool(s, nil), raw); !strings.Contains(got, "No memory note") {
			t.Fatalf("default allowed project for %s: %q", raw, got)
		}
	}

	var trusted, userIndexed bool
	var calls []Scope
	reader := NewTool(s, func(scope Scope, name string) bool {
		calls = append(calls, scope)
		return name == "shared" && (scope == ScopeUser && userIndexed || scope == ScopeProject && trusted)
	})
	for _, tc := range []struct {
		name        string
		args        string
		trusted     bool
		userIndexed bool
		want        string
		calls       []Scope
	}{
		{"project denied", `{"scope":"project","name":"shared"}`, false, true, "No memory note", []Scope{ScopeProject}},
		{"user first", `{"name":"shared"}`, true, true, "user body", []Scope{ScopeUser}},
		{"fallback denied", `{"name":"shared"}`, false, false, "No memory note", []Scope{ScopeUser, ScopeProject}},
		{"fallback allowed", `{"name":"shared"}`, true, false, "[memory:project | project | shared]", []Scope{ScopeUser, ScopeProject}},
		{"name not indexed", `{"scope":"project","name":"hidden"}`, true, true, "No memory note", []Scope{ScopeProject}},
		{"explicit user denied", `{"scope":"user","name":"shared"}`, true, false, "No memory note", []Scope{ScopeUser}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trusted, userIndexed = tc.trusted, tc.userIndexed
			calls = nil
			got := executeMemoryTool(t, reader, tc.args)
			if !strings.Contains(got, tc.want) || !slices.Equal(calls, tc.calls) {
				t.Fatalf("output=%q calls=%v, want substring %q and calls %v", got, calls, tc.want, tc.calls)
			}
		})
	}
}

func TestMemoryToolChecksEnabledAtExecution(t *testing.T) {
	s := newStore(t)
	writeMemoryFixture(t, filepath.Join(s.Dir(ScopeUser), "note.md"), Note{Name: "note", Type: TypeUser, Body: "body"}.Render())
	const args = `{"name":"note"}`
	reader := NewTool(s, func(Scope, string) bool {
		if err := s.SetEnabled(false); err != nil {
			t.Fatal(err)
		}
		return true
	})
	if got := executeMemoryTool(t, reader, args); !strings.Contains(got, "disabled") {
		t.Fatalf("disabled during authorization: %q", got)
	}
	reject := NewTool(s, func(Scope, string) bool {
		t.Fatal("disabled tool ran authorization")
		return true
	})
	if got := executeMemoryTool(t, reject, args); !strings.Contains(got, "disabled") {
		t.Fatalf("disabled at execution: %q", got)
	}
}

func TestMemoryToolRejectsInvalidScopeAtExecution(t *testing.T) {
	reader := NewTool(newStore(t), func(Scope, string) bool {
		t.Fatal("invalid call ran authorization")
		return true
	})
	if _, err := reader.Execute(context.Background(), json.RawMessage(`{"scope":"other","name":"note"}`)); err == nil {
		t.Fatal("invalid scope accepted at execution")
	}
}

func executeMemoryTool(t *testing.T, reader tool.Tool, raw string) string {
	t.Helper()
	out, err := reader.Execute(context.Background(), json.RawMessage(raw))
	if err != nil {
		t.Fatal(err)
	}
	return out.Content
}
