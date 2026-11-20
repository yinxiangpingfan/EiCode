//go:build unix

package tool

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBashTimeoutStopsChildProcess(t *testing.T) {
	r, cwd := mustRegistry(t)
	start := time.Now()
	res := run(t, r, "bash", `{"command":"(echo child-ready; sleep 2; echo alive > child-survived) & wait","timeout_ms":1000}`)
	if res.IsError || !strings.HasPrefix(res.Content, "child-ready\n") || !strings.Contains(res.Content, "[timeout:") {
		t.Fatalf("expected a running child to hit the timeout, got %+v", res)
	}
	time.Sleep(time.Until(start.Add(2500 * time.Millisecond)))
	if _, err := os.Stat(filepath.Join(cwd, "child-survived")); !os.IsNotExist(err) {
		t.Fatalf("child wrote after timeout or could not check marker: %v", err)
	}
}
