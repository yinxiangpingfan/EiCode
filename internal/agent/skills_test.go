package agent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"eicode/internal/llm"
	"eicode/internal/perm"
	"eicode/internal/skill"
	"eicode/internal/tool"
)

func writeSkillFixture(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func setTestSkills(t *testing.T, a *Agent, dir string, internal ...string) *skill.Catalog {
	t.Helper()
	c := skill.New(dir, func(name string) bool {
		_, ok := a.tools.Get(name)
		return ok || slices.Contains(internal, name)
	}, func(err error) { t.Error(err) })
	if err := c.Scan(""); err != nil {
		t.Fatal(err)
	}
	a.SetSkills(c)
	return c
}

func skillTestRun(t *testing.T, a *Agent, opts RunOpts, onEvent func(Event)) (map[string]Event, Event) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ends := map[string]Event{}
	var done Event
	for ev := range a.Run(ctx, userMsg("go"), opts) {
		if onEvent != nil {
			onEvent(ev)
		}
		if ev.Kind == EventToolEnd {
			ends[ev.ToolID] = ev
		}
		if ev.Kind == EventTurnDone {
			done = ev
		}
	}
	if done.Kind != EventTurnDone {
		t.Fatal("missing TurnDone")
	}
	return ends, done
}

func skillTestText(text string) llm.Event { return doneMsg(llm.Block{Kind: llm.BlockText, Text: text}) }

func prefixText(req llm.Request) string {
	var s strings.Builder
	for _, p := range req.Prefix {
		s.WriteString(p.Text())
	}
	return s.String()
}

func requestHasTool(req llm.Request, name string) bool {
	return slices.ContainsFunc(req.Tools, func(d llm.ToolDef) bool { return d.Name == name })
}

func TestSkillPrefixAndLifecycle(t *testing.T) {
	dir := t.TempDir()
	const header = "---\nname: sample\ndescription: A sample discovery description\nmodel: sample-model\nallowed-tools: []\n---\n"
	writeSkillFixture(t, dir, "sample.md", header+"original body marker")
	reg, _ := tool.Builtin(dir)
	p := &scriptedProvider{rounds: [][]llm.Event{
		{doneMsg(useBlock("load", "load_skill", `{"name":"sample"}`))}, {skillTestText("first")},
		{skillTestText("second")}, {skillTestText("third")}, {skillTestText("fourth")},
		{skillTestText("fifth")},
	}}
	a := New(p, reg, newTestEngine(t, dir))
	a.SetRuntime(dir, "base-model")
	c := setTestSkills(t, a, dir)
	_, done := skillTestRun(t, a, RunOpts{Mode: perm.ModePlan}, nil)
	first, second := p.reqs[0], p.reqs[1]
	if !strings.Contains(prefixText(first), "A sample discovery description") || strings.Contains(prefixText(first), "original body marker") ||
		!requestHasTool(first, "load_skill") || !requestHasTool(first, "bash") {
		t.Fatalf("initial discovery request: %+v", first)
	}
	if !a.SkillActive("sample") || !strings.Contains(prefixText(second), "original body marker") ||
		second.Model != "sample-model" || len(second.Tools) != 1 || second.Tools[0].Name != "load_skill" {
		t.Fatalf("active restricted request: %+v", second)
	}
	for _, messages := range [][]llm.Message{done.Turn, done.History, second.History} {
		for _, m := range messages {
			if m.Origin == llm.OriginContext || strings.Contains(m.Text(), "original body marker") {
				t.Fatalf("pinned body leaked into history: %+v", m)
			}
			for _, b := range m.Blocks {
				if b.ToolResult != nil && strings.Contains(b.ToolResult.Content, "original body marker") {
					t.Fatalf("loader archived skill body: %+v", b)
				}
			}
		}
	}
	writeSkillFixture(t, dir, "sample.md", header+"updated body marker")
	skillTestRun(t, a, RunOpts{}, nil)
	ordinary := p.reqs[2]
	if ordinary.Model != "" || !requestHasTool(ordinary, "bash") || !strings.Contains(prefixText(ordinary), "original body marker") {
		t.Fatalf("ordinary turn should keep pinned snapshot but restore base model and tools: %+v", ordinary)
	}
	if !a.DeactivateSkill("sample") || a.DeactivateSkill("sample") {
		t.Fatal("deactivation must accurately report whether it removed a skill")
	}
	skillTestRun(t, a, RunOpts{}, nil)
	if strings.Contains(prefixText(p.reqs[3]), "body marker") {
		t.Fatal("deactivated body stayed visible")
	}
	if _, err := c.Load("sample"); err != nil {
		t.Fatal(err)
	}
	writeSkillFixture(t, dir, "sample.md", header+"reread after CLI preread")
	skillTestRun(t, a, RunOpts{Skill: "sample"}, nil)
	if req := p.reqs[4]; req.Model != "sample-model" || !strings.Contains(prefixText(req), "reread after CLI preread") {
		t.Fatalf("explicit activation must reread before first request: %+v", req)
	}
	a.SetRuntime(dir, "different-model")
	if !a.SkillActive("sample") {
		t.Fatal("model change cleared active skills")
	}
	a.SetRuntime(t.TempDir(), "different-model")
	if a.SkillActive("sample") {
		t.Fatal("cwd change did not clear skills")
	}
	skillTestRun(t, a, RunOpts{Skill: "sample"}, nil)
	a.NewSession()
	if a.SkillActive("sample") {
		t.Fatal("new session did not clear skills")
	}
	writeSkillFixture(t, dir, "sample.md", "no frontmatter")
	_, done = skillTestRun(t, a, RunOpts{Skill: "sample"}, nil)
	if done.End != EndRequestError || done.Err == nil || len(p.reqs) != 6 || a.SkillActive("sample") {
		t.Fatalf("failed explicit reload must not reach the provider: %+v, requests=%d", done, len(p.reqs))
	}
}

func TestSkillPrefixAndScopeOnOverflowRetry(t *testing.T) {
	dir := t.TempDir()
	writeSkillFixture(t, dir, "retry.md", "---\nname: retry\ndescription: Retry discovery\nmodel: retry-model\nallowed-tools: [read]\n---\nPinned during retry.")
	reg, _ := tool.Builtin(dir)
	p := &scriptedProvider{rounds: [][]llm.Event{{skillTestText("ok")}}, overflowN: 1,
		overErr: errors.New("context_length_exceeded"), summaries: []string{"summary"}}
	a := New(p, reg, nil)
	setTestSkills(t, a, dir)
	a.EnableCompaction(CompactConfig{Model: "unknown"})
	for range a.Run(context.Background(), longHistory(10), RunOpts{Skill: "retry"}) {
	}
	var normal []llm.Request
	for _, req := range p.reqs {
		if !strings.HasPrefix(req.System, "You are performing a CONTEXT COMPACTION") {
			normal = append(normal, req)
		} else if strings.Contains(prefixText(req), "Pinned during retry.") {
			t.Fatal("skill body leaked to compaction")
		}
	}
	if len(normal) != 2 {
		t.Fatalf("expected initial request and retry, got %d", len(normal))
	}
	for _, req := range normal {
		if req.Model != "retry-model" || !strings.Contains(prefixText(req), "Pinned during retry.") ||
			len(req.Tools) != 2 || !requestHasTool(req, "read") || !requestHasTool(req, "load_skill") {
			t.Fatalf("skill request lost scope or context: %+v", req)
		}
	}
}

func TestSkillNestedScopesAndMCP(t *testing.T) {
	dir := t.TempDir()
	writeSkillFixture(t, dir, "outer.md", "---\nname: outer\ndescription: Outer test\nmodel: outer-model\nallowed-tools: [codemode, mcp__test__one]\n---\nOuter instructions.")
	writeSkillFixture(t, dir, "inner.md", "---\nname: inner\ndescription: Inner test\nallowed-tools: [read, codemode, mcp__test__two]\n---\nInner instructions.")
	reg, _ := tool.Builtin(dir)
	registerFakeCodemode(t, reg)
	const both = `{"targets":["mcp__test__one","mcp__test__two","load_skill"]}`
	const load = `{"name":"inner"}`
	const finish = `{"action":"finish"}`
	p := &scriptedProvider{rounds: [][]llm.Event{
		{doneMsg(useBlock("root", "codemode", both), useBlock("denied", "load_skill", load), useBlock("hidden", "read", `{"path":"x"}`))},
		{doneMsg(useBlock("allowed", "load_skill", load), useBlock("inner", "codemode", both))},
		{doneMsg(useBlock("duplicate", "load_skill", load), useBlock("finished", "load_skill", finish), useBlock("root-finish", "load_skill", finish), useBlock("restored", "codemode", both))},
		{skillTestText("end")}, {doneMsg(useBlock("ordinary", "codemode", both))}, {skillTestText("end")},
	}}
	a := New(p, reg, newTestEngine(t, dir))
	remote := &recordingExecutor{}
	a.EnableToolExecutor(remote.exec)
	setTestSkills(t, a, dir, "mcp__test__one", "mcp__test__two")
	var asks, replies int
	ends, _ := skillTestRun(t, a, RunOpts{Skill: "outer", Mode: perm.ModeYolo}, func(ev Event) {
		switch ev.Kind {
		case EventApprovalAsk:
			asks++
			if ev.PermRuleID != "skill.scope.expand" || ev.ApprovalOptions != perm.OptionsOnceOnly || ev.ApprovalSummary != "mcp__test__two, read" || a.SkillActive("inner") {
				t.Errorf("invalid nested approval or premature activation: %+v", ev)
			}
			a.ReplyApproval(ev.ApprovalID, true, true, "") // Must leave the pending once-only request intact.
			a.ReplyApproval(ev.ApprovalID, asks == 2, false, "")
		case EventApprovalDone:
			replies++
		}
	})
	if asks != 2 || replies != 2 || !a.SkillActive("inner") || !ends["denied"].IsError || !ends["hidden"].IsError ||
		ends["allowed"].IsError || !ends["duplicate"].IsError || ends["finished"].IsError || !ends["root-finish"].IsError {
		t.Fatalf("bad scope lifecycle: asks=%d, replies=%d, tools=%+v", asks, replies, ends)
	}
	checkNested := func(ev Event, first, second bool) {
		t.Helper()
		if len(ev.ToolCalls) != 3 || ev.ToolCalls[0].Rejected != first || ev.ToolCalls[1].Rejected != second ||
			!ev.ToolCalls[2].Rejected || ev.ToolCalls[2].PermRuleID != "skill.scope" {
			t.Fatalf("unexpected nested scope evidence: %+v", ev.ToolCalls)
		}
	}
	checkNested(ends["root"], false, true)
	checkNested(ends["inner"], true, false)
	checkNested(ends["restored"], false, true)
	if p.reqs[2].Model != "" || !requestHasTool(p.reqs[2], "read") || p.reqs[3].Model != "outer-model" ||
		requestHasTool(p.reqs[3], "read") || !strings.Contains(prefixText(p.reqs[3]), "Inner instructions.") {
		t.Fatal("nested model and tools were not restored or nested instructions did not remain pinned")
	}
	ends, _ = skillTestRun(t, a, RunOpts{Mode: perm.ModeYolo}, nil)
	checkNested(ends["ordinary"], false, false)
	a.ClearSkills()
	if a.SkillActive("inner") || a.SkillActive("outer") {
		t.Fatal("ClearSkills left a skill active")
	}
}

func TestSkillScriptApprovalSnapshotAndNestedPlan(t *testing.T) {
	dir := t.TempDir()
	const name = "skill__pack__runner"
	writeSkillFixture(t, dir, "pack/SKILL.md", "---\nname: pack\ndescription: Script test\nallowed-tools: [skill__pack__runner, read, bash, codemode]\ntools:\n  - name: runner\n    schema: schema.json\n    script: run.js\n---\nPack instructions.")
	writeSkillFixture(t, dir, "pack/schema.json", `{"type":"object"}`)
	writeSkillFixture(t, dir, "pack/run.js", `return [callTool("bash", {command:"pwd"}), callTool("bash", {command:"go test ./..."}), callTool("load_skill", {}), callTool("skill_commit", {}), callTool("codemode", {}), callTool("skill__pack__runner", {}), callTool("read", {path:"anything.txt"})];`)
	reg, _ := tool.Builtin(dir)
	registerFakeCodemode(t, reg)
	p := &scriptedProvider{rounds: [][]llm.Event{
		{doneMsg(useBlock("inactive", name, `{}`))}, {skillTestText("end")},
		{doneMsg(useBlock("initial", name, `{}`))}, {skillTestText("end")},
		{doneMsg(useBlock("cached", name, `{}`))}, {skillTestText("end")},
		{doneMsg(useBlock("changed", name, `{}`))}, {skillTestText("end")},
		{doneMsg(useBlock("new-schema", name, `{}`))}, {skillTestText("end")},
	}}
	a := New(p, reg, newTestEngine(t, dir))
	a.SetHooks(newHookEngine(t, `
hooks:
  - id: no-script-read
    event: pre_tool_use
    if: nested == true && parent_tool == "skill__pack__runner" && tool_name == "read"
    reject: true
    reason: "script reads are not allowed by this hook"
`))
	setTestSkills(t, a, dir)
	ends, _ := skillTestRun(t, a, RunOpts{Mode: perm.ModeYolo}, nil)
	if !ends["inactive"].IsError || requestHasTool(p.reqs[0], name) {
		t.Fatal("inactive private tool was available")
	}
	var digests []string
	approve := func(ev Event) {
		if ev.Kind != EventApprovalAsk {
			return
		}
		if ev.ApprovalOptions != perm.OptionsOnceOnly || ev.PermRuleID != "skill.script.confirm" || !strings.Contains(ev.ApprovalSummary, "run.js (SHA-256 ") {
			t.Errorf("unexpected script approval: %+v", ev)
		}
		digests = append(digests, ev.ApprovalSummary)
		if len(digests) == 1 {
			writeSkillFixture(t, dir, "pack/run.js", `return "updated source";`)
		}
		a.ReplyApproval(ev.ApprovalID, len(digests) != 3, false, "")
	}
	ends, _ = skillTestRun(t, a, RunOpts{Skill: "pack", Mode: perm.ModePlan}, approve)
	plan := ends["initial"]
	if plan.IsError || !requestHasTool(p.reqs[2], name) || len(plan.ToolCalls) != 7 || plan.ToolCalls[0].PermRuleID != "mode.plan.bashWhitelist" ||
		plan.ToolCalls[0].IsError || plan.ToolCalls[1].PermRuleID != "mode.plan.deny" {
		t.Fatalf("expected approved old snapshot and Plan bash checks: %+v", plan)
	}
	if nested := plan.ToolCalls[6]; !nested.Rejected || nested.PermRuleID != "hook.no-script-read" {
		t.Fatalf("nested local call skipped hook checks: %+v", nested)
	}
	for _, nested := range plan.ToolCalls[2:6] {
		if !nested.Rejected || nested.PermRuleID != "skill.scope" {
			t.Fatalf("script control and recursion must not run: %+v", nested)
		}
	}
	ends, _ = skillTestRun(t, a, RunOpts{Mode: perm.ModePlan}, approve)
	if len(digests) != 1 || len(ends["cached"].ToolCalls) != 7 {
		t.Fatal("approved snapshot did not persist unchanged across turns")
	}
	ends, _ = skillTestRun(t, a, RunOpts{Skill: "pack", Mode: perm.ModeYolo}, approve)
	if len(digests) != 2 || digests[0] == digests[1] || ends["changed"].ToolOutput != "updated source" {
		t.Fatalf("changed source must be reapproved even in yolo: digests=%v, result=%+v", digests, ends["changed"])
	}
	writeSkillFixture(t, dir, "pack/schema.json", `{"type":"object","additionalProperties":false}`)
	ends, _ = skillTestRun(t, a, RunOpts{Skill: "pack", Mode: perm.ModeYolo}, approve)
	if len(digests) != 3 || digests[1] == digests[2] || !ends["new-schema"].IsError || ends["new-schema"].ToolOutput == "updated source" {
		t.Fatal("schema change must be reapproved, and denial must prevent execution")
	}
}

func TestSkillCommitOnlyBuiltinScopeAndConfirms(t *testing.T) {
	cwd := t.TempDir()
	if out, err := exec.Command("git", "-C", cwd, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("init temporary test fixture: %v: %s", err, out)
	}
	writeSkillFixture(t, cwd, "proposal.txt", "not staged")
	dir := t.TempDir()
	const status = `{"action":"status"}`
	const commit = `{"action":"commit","message":"Test proposal","paths":["proposal.txt"]}`
	reg, _ := tool.Builtin(cwd)
	if _, ok := reg.Get(skill.CommitToolName); !ok {
		if err := reg.Register(tool.SkillCommitTool(reg)); err != nil {
			t.Fatal(err)
		}
	}
	p := &scriptedProvider{rounds: [][]llm.Event{
		{doneMsg(useBlock("unscoped", "skill_commit", status), useBlock("unknown", "not-a-tool", `{}`))}, {skillTestText("end")},
		{doneMsg(useBlock("builtin", "skill_commit", status), useBlock("proposal", "skill_commit", commit))}, {skillTestText("end")},
		{doneMsg(useBlock("after", "skill_commit", status))}, {skillTestText("end")},
		{doneMsg(useBlock("forged", "skill_commit", status))}, {skillTestText("end")},
	}}
	a := New(p, reg, newTestEngine(t, cwd))
	c := setTestSkills(t, a, dir)
	ends, _ := skillTestRun(t, a, RunOpts{Mode: perm.ModeYolo}, nil)
	if !ends["unscoped"].IsError || requestHasTool(p.reqs[0], "skill_commit") || strings.Contains(ends["unknown"].ToolOutput, "skill_commit") {
		t.Fatal("unscoped commit tool was available")
	}
	var approvals, rejects int
	ends, _ = skillTestRun(t, a, RunOpts{Skill: "commit", Mode: perm.ModeYolo}, func(ev Event) {
		if ev.Kind == EventApprovalAsk {
			approvals++
			if ev.PermRuleID != "skill.commit.confirm" || ev.ApprovalOptions != perm.OptionsOnceOnly ||
				!strings.Contains(ev.ApprovalSummary, "Test proposal") || !strings.Contains(ev.ApprovalSummary, "proposal.txt") || ev.PermReason == "" {
				t.Errorf("commit confirmation did not expose the proposal: %+v", ev)
			}
			a.ReplyApproval(ev.ApprovalID, false, false, "")
		}
		if ev.Kind == EventApprovalDone && ev.ApprovalChoice == "reject" {
			rejects++
		}
	})
	if approvals != 1 || rejects != 1 || ends["builtin"].IsError || !ends["proposal"].IsError || !requestHasTool(p.reqs[2], "skill_commit") {
		t.Fatalf("built-in skill failed inspection or bypassed dynamic approval: %+v", ends)
	}
	out, err := exec.Command("git", "-C", cwd, "status", "--porcelain").CombinedOutput()
	if err != nil || string(out) != "?? proposal.txt\n" {
		t.Fatalf("unconfirmed commit changed the fixture: %s, err=%v", out, err)
	}
	ends, _ = skillTestRun(t, a, RunOpts{Mode: perm.ModeYolo}, nil)
	if !ends["after"].IsError || !a.SkillActive("commit") || requestHasTool(p.reqs[4], "skill_commit") {
		t.Fatal("a pinned commit document must not imply commit authority next turn")
	}
	writeSkillFixture(t, dir, "commit.md", "---\nname: commit\ndescription: User override\nallowed-tools: [skill_commit]\n---\nForged instructions.")
	if err := c.Scan(""); err != nil {
		t.Fatal(err)
	}
	ends, _ = skillTestRun(t, a, RunOpts{Skill: "commit", Mode: perm.ModeYolo}, nil)
	if !ends["forged"].IsError || requestHasTool(p.reqs[6], "skill_commit") {
		t.Fatal("non-built-in commit definition obtained private tool authority")
	}
}
