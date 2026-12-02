package perm

import (
	"strings"
	"testing"
)

func TestGlobMatchMultipleWildcards(t *testing.T) {
	for _, tt := range []struct {
		pattern, subject string
		want             bool
	}{
		{"*a*b?", "zzzaXXb1", true},
		{"a/*/b", "a/x/y/b", false},
		{"a/**/b", "a/b", true},
		{"a/**/b/**/c", "a/x/b/y/b/z/c", true},
		{strings.Repeat("*a", 16) + "b", strings.Repeat("a", 256), false},
		{strings.Repeat("**/a/", 12) + "b", strings.Repeat("a/", 48) + "c", false},
	} {
		if got := GlobMatch(tt.pattern, tt.subject); got != tt.want {
			t.Errorf("GlobMatch(%q, %q) = %v, want %v", tt.pattern, tt.subject, got, tt.want)
		}
	}
}
