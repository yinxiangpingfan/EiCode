package compact

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"eicode/internal/llm"
)

func TestL1DecisionsRoundTripAfterHistoryShift(t *testing.T) {
	// The head slice splits a UTF-8 code point; the exact bytes must survive JSON.
	original := strings.Repeat("x", SpillHeadBytes-1) + "界" + strings.Repeat("y", 20<<10)
	kept := toolResultMsg("repeat-id", "read", original)
	kept.Blocks = append(kept.Blocks, toolResultMsg("repeat-id", "read", strings.Repeat("z", 4<<10)).Blocks...)
	before := New(nil, Config{})
	before.SetToolResultBudget(8 << 10)
	before.spill = SpillFunc(func(string, string) string { return "" })
	hist := []llm.Message{{Role: llm.RoleUser}, {Role: llm.RoleAssistant}, {Role: llm.RoleUser}, kept}
	want := before.ApplyL1(hist)[3]
	if want.Blocks[0].ToolResult.Content == original || want.Blocks[1].ToolResult.Content != kept.Blocks[1].ToolResult.Content {
		t.Fatal("expected one replacement and one skip for repeated tool IDs in the same message")
	}
	delta := before.PendingL1Decisions()
	if len(delta) != 2 {
		t.Fatalf("pending decisions = %d, want 2", len(delta))
	}
	persisted, err := json.Marshal(delta)
	if err != nil {
		t.Fatal(err)
	}
	var replay []L1Decision
	if err := json.Unmarshal(persisted, &replay); err != nil {
		t.Fatal(err)
	}

	after := New(nil, Config{})
	after.SetToolResultBudget(1 << 10) // Would spill the previously skipped block if reevaluated.
	writer := &memSpill{}
	after.spill = writer
	after.RestoreL1Decisions(replay)
	after.RestoreL1Decisions(replay) // Reading the same decisions twice is harmless.
	// A synthetic prefix now precedes the unchanged original message at raw index 3.
	got := after.ApplyL1At([]llm.Message{{Role: llm.RoleUser}, kept}, 2)[1]
	for i := range want.Blocks {
		if got.Blocks[i].ToolResult.Content != want.Blocks[i].ToolResult.Content {
			t.Fatalf("block %d lost its exact frozen content", i)
		}
	}
	if len(writer.paths) != 0 || len(after.PendingL1Decisions()) != 0 {
		t.Fatal("restoring decisions must not repeat spilling or enqueue a new delta")
	}
	if kept.Blocks[0].ToolResult.Content != original {
		t.Fatal("applying L1 modified the original tool output")
	}
}

func TestL1KeepsIdenticalResultOccurrencesIndependent(t *testing.T) {
	msg := toolResultMsg("", "read", strings.Repeat("x", 12<<10))
	co := New(nil, Config{})
	writer := &memSpill{}
	co.spill = writer
	co.SetToolResultBudget(8 << 10)
	out := co.ApplyL1([]llm.Message{msg, msg})
	a, b := out[0].Blocks[0].ToolResult.Content, out[1].Blocks[0].ToolResult.Content
	if len(writer.paths) != 2 || a == b {
		t.Fatal("two identical results at distinct positions must get distinct spill paths")
	}
	after := New(nil, Config{})
	after.SetToolResultBudget(8 << 10)
	reopenedWriter := &memSpill{}
	after.spill = reopenedWriter
	after.RestoreL1Decisions(co.PendingL1Decisions())
	if got := after.ApplyL1At([]llm.Message{msg}, 1)[0].Blocks[0].ToolResult.Content; got != b || len(reopenedWriter.paths) != 0 {
		t.Fatal("a retained identical result must keep its own original path after a history shift and restore")
	}
	if got := after.ApplyL1At([]llm.Message{{Role: llm.RoleUser}, msg}, -1)[1].Blocks[0].ToolResult.Content; got != a || len(reopenedWriter.paths) != 0 {
		t.Fatal("an extra synthetic prefix must not shift the retained message's raw position")
	}
}

func TestL1PendingSnapshotRetryAndAcknowledge(t *testing.T) {
	co := New(nil, Config{})
	co.SetToolResultBudget(8 << 10)
	msg := toolResultMsg("", "read", strings.Repeat("x", 12<<10))
	co.ApplyL1([]llm.Message{msg})
	first := co.PendingL1Decisions()
	if len(first) != 1 || len(first[0].Preview) == 0 {
		t.Fatal("expected one pending replacement")
	}
	changed := co.PendingL1Decisions()
	changed[0].Preview[0] ^= 1
	co.MarkL1DecisionsPersisted(changed)
	if got := co.PendingL1Decisions(); len(got) != 1 || !slices.Equal(got[0].Preview, first[0].Preview) {
		t.Fatal("pending snapshot is mutable, was lost without acknowledgement, or accepted a mismatched acknowledgement")
	}
	co.ApplyL1([]llm.Message{msg, msg})
	co.MarkL1DecisionsPersisted(first)
	co.MarkL1DecisionsPersisted(first)
	if got := co.PendingL1Decisions(); len(got) != 1 || got[0].Key == first[0].Key {
		t.Fatal("acknowledging a snapshot must leave newer decisions pending")
	}
	co.ResetL1Decisions()
	if len(co.PendingL1Decisions()) != 0 {
		t.Fatal("reset retained pending decisions")
	}
	co.SetToolResultBudget(16 << 10)
	if got := co.ApplyL1([]llm.Message{msg})[0].Blocks[0].ToolResult.Content; got != msg.Blocks[0].ToolResult.Content {
		t.Fatal("reset retained a persisted decision from a prior session")
	}
}

func TestL1ConcurrentApplyFreezesOnePreview(t *testing.T) {
	msg := toolResultMsg("", "read", strings.Repeat("x", 12<<10))
	co := New(nil, Config{})
	co.SetToolResultBudget(8 << 10)
	var writes atomic.Int32
	co.spill = SpillFunc(func(string, string) string {
		return "/spill/" + strconv.Itoa(int(writes.Add(1)))
	})
	const requests = 16
	start := make(chan struct{})
	views := make(chan string, requests)
	for range requests {
		go func() {
			<-start
			views <- co.ApplyL1([]llm.Message{msg})[0].Blocks[0].ToolResult.Content
		}()
	}
	close(start)
	want := <-views
	for range requests - 1 {
		if got := <-views; got != want {
			t.Fatal("concurrent applications returned different previews")
		}
	}
	if got := writes.Load(); got != 1 {
		t.Fatalf("spill calls = %d, want 1", got)
	}
}
