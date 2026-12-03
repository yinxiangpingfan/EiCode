package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"eicode/internal/llm"
	"eicode/internal/perm"
	"eicode/internal/tool"
)

type recordingProvider struct {
	rounds [][]llm.Event
	idx    int
	reqs   []llm.Request
}

func (p *recordingProvider) Name() string { return "fake" }

func (p *recordingProvider) Stream(ctx context.Context, req llm.Request) (<-chan llm.Event, error) {
	p.reqs = append(p.reqs, req)
	if p.idx >= len(p.rounds) {
		return nil, context.Canceled
	}
	evs := p.rounds[p.idx]
	p.idx++
	ch := make(chan llm.Event, len(evs)+1)
	for _, e := range evs {
		ch <- e
	}
	close(ch)
	return ch, nil
}

func TestAgentEnqueueNoticeInjectsMidTurnAndNextTurn(t *testing.T) {
	dir := t.TempDir()
	reg := tool.NewRegistry(dir)
	var ag *Agent
	if err := reg.Register(tool.Tool{
		Name: "switch_ws",
		Validate: func(json.RawMessage) error {
			return nil
		},
		Execute: func(context.Context, json.RawMessage) (tool.Output, error) {
			ag.SetRuntime(dir+"/wt", "fake-model")
			ag.ResetGitWatch()
			ag.EnqueueNotice("Switched to worktree feat-a.")
			return tool.Output{Content: "ok"}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}

	prov := &recordingProvider{
		rounds: [][]llm.Event{
			{
				doneMsg(llm.Block{
					Kind:    llm.BlockToolUse,
					ToolUse: &llm.ToolUse{ID: "t1", Name: "switch_ws", Input: json.RawMessage(`{}`)},
				}),
			},
			{
				{Kind: llm.EventTextDelta, Text: "done"},
				doneMsg(llm.Block{Kind: llm.BlockText, Text: "done"}),
			},
		},
	}

	eng, err := perm.New(dir, perm.Paths{})
	if err != nil {
		t.Fatal(err)
	}
	ag = New(prov, reg, eng)
	ag.EnqueueNotice("Entered worktree before turn.")

	hist := []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "go"}}}}
	ch := ag.Run(context.Background(), hist, RunOpts{Mode: perm.ModeYolo})
	var doneEv Event
	for ev := range ch {
		if ev.Kind == EventTurnDone {
			doneEv = ev
		}
	}
	if doneEv.End != EndDone {
		t.Fatalf("End = %v, err=%v", doneEv.End, doneEv.Err)
	}
	if len(prov.reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(prov.reqs))
	}
	req1Has := false
	for _, m := range prov.reqs[0].History {
		if m.Origin == llm.OriginReminder && strings.Contains(m.Text(), "Entered worktree before turn.") {
			req1Has = true
		}
	}
	if !req1Has {
		t.Fatalf("request 1 missing pre-turn notice: %+v", prov.reqs[0].History)
	}
	req2Has := false
	for _, m := range prov.reqs[1].History {
		if m.Origin == llm.OriginReminder && strings.Contains(m.Text(), "Switched to worktree feat-a.") {
			req2Has = true
		}
	}
	if !req2Has {
		t.Fatalf("request 2 missing mid-turn notice: %+v", prov.reqs[1].History)
	}
}
