package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"eicode/internal/llm"
	"eicode/internal/perm"
	"eicode/internal/tool"
)

func TestApprovalRejectsUnsupportedReply(t *testing.T) {
	cwd := t.TempDir()
	t.Setenv("PATH", cwd+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(cwd, "sudo"), []byte("#!/bin/sh\necho harmless-fixture\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	a := approvalAgent(t, cwd, newTestEngine(t, cwd), "bash", `{"command":"sudo fixture"}`)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var completed bool
	for ev := range a.Run(ctx, userMsg("approve fixture"), RunOpts{}) {
		switch ev.Kind {
		case EventApprovalAsk:
			if ev.ApprovalOptions != perm.OptionsOnceOnly {
				t.Fatalf("expected one-time options: %+v", ev)
			}
			a.ReplyApproval(ev.ApprovalID, true, true, "")
			a.ReplyApproval(ev.ApprovalID, false, false, "")
		case EventToolEnd:
			completed = true
			if !ev.IsError || ev.PermRuleID != "rejection.user" {
				t.Fatalf("unsupported approval ran or consumed the request: %+v", ev)
			}
		}
	}
	if !completed {
		t.Fatal("no tool result")
	}
}

func TestApprovalSaveFailureDoesNotRunWithoutNewConsent(t *testing.T) {
	for _, allowOnce := range []bool{false, true} {
		name := "reject"
		if allowOnce {
			name = "allow-once"
		}
		t.Run(name, func(t *testing.T) {
			cwd := t.TempDir()
			// The destination is a directory, so saving the local rule must fail.
			engine, err := perm.New(cwd, perm.Paths{Local: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			a := approvalAgent(t, cwd, engine, "bash", `{"command":"touch consent.txt"}`)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var asks int
			var choices []string
			var result string
			file := filepath.Join(cwd, "consent.txt")
			for ev := range a.Run(ctx, userMsg("approve fixture"), RunOpts{}) {
				switch ev.Kind {
				case EventApprovalAsk:
					asks++
					if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("file created before consent: %v", err)
					}
					if asks == 1 {
						a.ReplyApproval(ev.ApprovalID, true, true, "")
					} else {
						if ev.ApprovalOptions != perm.OptionsOnceOnly {
							t.Fatalf("retry should not offer persistence: %+v", ev)
						}
						a.ReplyApproval(ev.ApprovalID, allowOnce, false, "")
					}
				case EventApprovalDone:
					choices = append(choices, ev.ApprovalChoice)
				case EventToolEnd:
					result = ev.PermRuleID
				}
			}
			wantChoice, wantResult := "reject", "rejection.user"
			if allowOnce {
				wantChoice, wantResult = "once", "approval.once"
			}
			if asks != 2 || len(choices) != 2 || choices[0] != "save_failed" || choices[1] != wantChoice || result != wantResult {
				t.Fatalf("asks=%d choices=%v result=%q", asks, choices, result)
			}
			_, err = os.Stat(file)
			if (allowOnce && err != nil) || (!allowOnce && !errors.Is(err, os.ErrNotExist)) {
				t.Fatalf("file state after %s: %v", name, err)
			}
		})
	}
}

func approvalAgent(t *testing.T, cwd string, engine *perm.Engine, name, args string) *Agent {
	t.Helper()
	tools, err := tool.Builtin(cwd)
	if err != nil {
		t.Fatal(err)
	}
	fp := &fakeProvider{rounds: [][]llm.Event{
		{doneMsg(useBlock("call1", name, args))},
		{doneMsg(llm.Block{Kind: llm.BlockText, Text: "done"})},
	}}
	return New(fp, tools, engine)
}
