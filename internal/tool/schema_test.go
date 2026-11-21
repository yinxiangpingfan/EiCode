package tool

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"eicode/internal/prompts"
)

func TestBuiltinToolParameterHelp(t *testing.T) {
	registry, _ := mustRegistry(t)
	want := []struct {
		name     string
		types    map[string]string
		required []string
	}{
		{"read", map[string]string{"path": "string", "offset": "integer", "limit": "integer"}, []string{"path"}},
		{"write", map[string]string{"path": "string", "content": "string"}, []string{"path", "content"}},
		{"edit", map[string]string{"path": "string", "old_text": "string", "new_text": "string"}, []string{"path", "old_text", "new_text"}},
		{"glob", map[string]string{"pattern": "string"}, []string{"pattern"}},
		{"grep", map[string]string{"pattern": "string", "path": "string"}, []string{"pattern"}},
		{"bash", map[string]string{"command": "string", "timeout_ms": "integer"}, []string{"command"}},
	}
	defs := registry.SpecsFor(ModeBuild)
	if len(defs) != len(want) {
		t.Fatalf("expected %d built-in tools, got %d", len(want), len(defs))
	}
	for i, spec := range want {
		def := defs[i]
		if def.Name != spec.name || strings.TrimSpace(def.Description) == "" {
			t.Fatalf("expected description for %s at index %d, got %+v", spec.name, i, def)
		}
		var schema struct {
			Type                 string                   `json:"type"`
			Properties           map[string]parameterSpec `json:"properties"`
			Required             []string                 `json:"required"`
			AdditionalProperties *bool                    `json:"additionalProperties"`
		}
		if err := json.Unmarshal(def.Schema, &schema); err != nil {
			t.Fatalf("%s: %v", def.Name, err)
		}
		if schema.Type != "object" || schema.AdditionalProperties == nil || *schema.AdditionalProperties || !slices.Equal(schema.Required, spec.required) || len(schema.Properties) != len(spec.types) {
			t.Fatalf("%s: unexpected object schema: %s", def.Name, def.Schema)
		}
		for name, kind := range spec.types {
			prop := schema.Properties[name]
			if prop.Type != kind || strings.TrimSpace(prop.Description) == "" {
				t.Errorf("%s.%s: expected %s with help, got %+v", def.Name, name, kind, prop)
			}
		}
		if def.Name == "glob" && schema.Properties["pattern"].Description != prompts.GlobPattern {
			t.Errorf("glob examples with quotes did not survive JSON encoding: %s", def.Schema)
		}
	}
}
