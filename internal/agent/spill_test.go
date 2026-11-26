package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"eicode/internal/llm"
	"eicode/internal/tool"
)

func TestSpilledToolResultCarriesPath(t *testing.T) {
	cwd := t.TempDir()
	r := tool.NewRegistry(cwd)
	r.SetSpillDir(t.TempDir())
	err := r.Register(tool.Tool{
		Name: "big", Description: "big", Schema: json.RawMessage(`{"type":"object"}`),
		Validate: func(json.RawMessage) error { return nil },
		Execute: func(context.Context, json.RawMessage) (tool.Output, error) {
			return tool.Output{Content: strings.Repeat("y", tool.MaxResultBytes+10)}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	fp := &fakeProvider{rounds: [][]llm.Event{
		{doneMsg(useBlock("t1", "big", `{}`))},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "done"})},
	}}
	a := New(fp, r, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var end, final Event
	for ev := range a.Run(ctx, userMsg("go"), RunOpts{}) {
		if ev.Kind == EventToolEnd {
			end = ev
		}
		if ev.Kind == EventTurnDone {
			final = ev
		}
	}
	if end.Spill == "" || !strings.Contains(end.ToolOutput, "is saved to "+end.Spill) {
		t.Fatalf("事件应带落盘路径: %+v", end)
	}
	var persisted string
	for _, m := range final.History {
		for _, b := range m.Blocks {
			if b.ToolResult != nil && b.ToolResult.Name == "big" {
				persisted = b.ToolResult.Spill
			}
		}
	}
	if persisted != end.Spill {
		t.Fatalf("ToolResult 应带落盘路径进入历史: %q vs %q", persisted, end.Spill)
	}
}
