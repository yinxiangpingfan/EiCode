package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"eicode/internal/compact"
	"eicode/internal/llm"
	"eicode/internal/perm"
	"eicode/internal/prompts"
	"eicode/internal/skill"
	"eicode/internal/tool"
)

const skillToolPrefix = "skill__"

var approvedSkillScripts sync.Map // SHA-256(path, script, schema), kept only in this process.

var loadSkillDef = llm.ToolDef{
	Name:        skill.LoadToolName,
	Description: "Load a discovered skill's instructions and enter its tool scope. Use action=finish to leave the innermost nested scope; the root scope lasts through the turn.",
	Schema:      json.RawMessage(`{"type":"object","properties":{"name":{"type":"string","description":"Discovered skill name; required when loading."},"action":{"type":"string","enum":["load","finish"],"default":"load"},"task":{"type":"string","description":"Explicit scope for a fork skill; parent history is not included by default."}},"additionalProperties":false}`),
}

type skillScope struct {
	def     *skill.Definition
	allowed map[string]bool // nil means unrestricted; an empty set allows only the system loader.
}

// SetSkills installs the discovery catalog. Refreshing the catalog does not reload active skills.
func (a *Agent) SetSkills(c *skill.Catalog) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if c == nil && a.skills != nil {
		a.clearSkillsLocked()
	}
	a.skills = c
}

// ClearSkills clears the session's active instructions and private tools, not discovery.
func (a *Agent) ClearSkills() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.clearSkillsLocked()
}

func (a *Agent) clearSkillsLocked() {
	a.activeSkills = nil
	a.skillEpoch++
}

// SkillActive reports whether the named skill is pinned to the current session.
func (a *Agent) SkillActive(name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.activeSkills[name] != nil
}

// DeactivateSkill removes active instructions and tools without changing the turn's restrictions.
func (a *Agent) DeactivateSkill(name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.activeSkills[name]
	delete(a.activeSkills, name)
	return ok
}

func (r *runner) topSkill() *skillScope {
	if n := len(r.skillScopes); n != 0 {
		return &r.skillScopes[n-1]
	}
	return nil
}

func (r *runner) skillModel() string {
	if top := r.topSkill(); top != nil {
		return top.def.Model
	}
	return ""
}

func (r *runner) modelRequest(view []llm.Message, final bool) llm.Request {
	req := llm.Request{History: view, System: r.sys, CacheKey: r.cacheKey}
	r.skillRequest(&req, final)
	if !final {
		r.addDelegation(&req)
	}
	if r.a.cmp != nil {
		if req.Model != "" {
			req.MaxTokens = compact.LimitsFor(req.Model, 0, 0).MaxOutput
		} else {
			req.MaxTokens = r.a.cmp.co.Limits().MaxOutput
		}
	}
	return req
}

func skillContext(text string) llm.Message {
	return llm.Message{Role: llm.RoleUser, Origin: llm.OriginContext, Blocks: []llm.Block{{Kind: llm.BlockText, Text: text}}}
}

func (r *runner) skillRequest(req *llm.Request, final bool) {
	req.Prefix = r.a.contextPrefix()
	r.a.mu.Lock()
	catalog, valid := r.a.skills, r.a.skillEpoch == r.skillEpoch
	active := maps.Clone(r.a.activeSkills)
	r.a.mu.Unlock()
	if !valid {
		active = nil
		catalog = nil
	} else {
		req.Model = r.skillModel()
	}

	if catalog != nil {
		type discovery struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		}
		var list []discovery
		for _, info := range catalog.List() {
			list = append(list, discovery{info.Name, info.Description})
		}
		if len(list) > 0 {
			data, _ := json.Marshal(list)
			req.Prefix = append(req.Prefix, skillContext("Available skills (use load_skill to activate):\n"+string(data)))
		}
	}
	names := slices.Sorted(maps.Keys(active))
	for _, name := range names {
		req.Prefix = append(req.Prefix, skillContext(fmt.Sprintf("<active_skill name=%q>\n%s\n</active_skill>", name, active[name].Body)))
	}
	if final || (!valid && r.topSkill() != nil) {
		return
	}

	var defs []llm.ToolDef
	for _, d := range r.a.tools.Specs() {
		switch {
		case d.Name == skill.LoadToolName, strings.HasPrefix(d.Name, skillToolPrefix):
			// Reserved names must never resolve to a base tool.
		case d.Name == skill.CommitToolName:
			if r.commitSkillAllowed(active) {
				defs = append(defs, d)
			}
		case r.scopeAllows(d.Name):
			defs = append(defs, d)
		}
	}
	for _, name := range names {
		for _, t := range active[name].Tools {
			if r.scopeAllows(t.Name) {
				defs = append(defs, llm.ToolDef{Name: t.Name, Description: t.Description, Schema: t.Schema})
			}
		}
	}
	if catalog != nil {
		defs = append(defs, loadSkillDef)
	}
	req.Tools = defs
}

func (r *runner) scopeAllows(name string) bool {
	top := r.topSkill()
	return top == nil || top.allowed == nil || top.allowed[name]
}

func isBuiltinCommit(d *skill.Definition) bool {
	return d.Name == "commit" && d.Source == "builtin" && d.Path == "builtin/commit.md"
}

func (r *runner) commitSkillAllowed(active map[string]*skill.Definition) bool {
	top := r.topSkill()
	return top != nil && isBuiltinCommit(top.def) && active[top.def.Name] == top.def && r.scopeAllows(skill.CommitToolName)
}

func packTool(active map[string]*skill.Definition, name string) (skill.Tool, bool) {
	owner, _, found := strings.Cut(strings.TrimPrefix(name, skillToolPrefix), "__")
	if d := active[owner]; found && d != nil {
		for _, t := range d.Tools {
			if t.Name == name {
				return t, true
			}
		}
	}
	return skill.Tool{}, false
}

func isPackToolName(name string) bool { return strings.HasPrefix(name, skillToolPrefix) }

func (r *runner) checkSkillTool(name, parent string) error {
	if err := r.checkDelegation(name, parent); err != nil {
		return err
	}
	if isPackToolName(parent) {
		switch name {
		case prompts.CodemodeName, "enter_worktree", "exit_worktree":
			return fmt.Errorf("skill scripts cannot call channel or worktree tool %q", name)
		}
	}
	r.a.mu.Lock()
	defer r.a.mu.Unlock()
	if r.skillEpoch != r.a.skillEpoch && (r.topSkill() != nil || isPackToolName(parent) || isPackToolName(name)) {
		return errors.New("skill scope was cleared; start a new turn")
	}
	if isPackToolName(parent) {
		if _, ok := packTool(r.a.activeSkills, parent); !ok {
			return fmt.Errorf("calling skill tool %q is no longer active", parent)
		}
	}
	switch {
	case name == skill.LoadToolName:
		if parent != "" || r.a.skills == nil || r.skillEpoch != r.a.skillEpoch {
			return errors.New("load_skill is only available as a direct model tool")
		}
		return nil
	case name == skill.CommitToolName:
		if parent != "" || !r.commitSkillAllowed(r.a.activeSkills) {
			return errors.New("skill_commit is only available during the built-in commit skill's scope")
		}
	case strings.HasPrefix(name, skillToolPrefix):
		if _, ok := packTool(r.a.activeSkills, name); parent != "" || !ok {
			return fmt.Errorf("private skill tool %q is only available as a direct call while its skill is active", name)
		}
	}
	if !r.scopeAllows(name) {
		return fmt.Errorf("tool %q is not allowed in skill scope %q", name, r.topSkill().def.Name)
	}
	return nil
}

func (r *runner) activateSkill(ctx context.Context, name string) error {
	for _, scope := range r.skillScopes {
		if scope.def.Name == name {
			return fmt.Errorf("skill %q already has a scope in this turn", name)
		}
	}
	r.a.mu.Lock()
	catalog, active := r.a.skills, maps.Clone(r.a.activeSkills)
	r.a.mu.Unlock()
	if catalog == nil {
		return errors.New("skill discovery is disabled")
	}
	d, err := catalog.Load(name)
	if err != nil {
		return err
	}
	next := skillScope{def: d}
	outer := r.topSkill()
	if d.Mode == "fork" {
		return errors.New("fork skills must be executed, not activated in the current session")
	}
	if d.AllowedTools != nil {
		next.allowed = make(map[string]bool, len(d.AllowedTools))
		var added []string
		for _, n := range d.AllowedTools {
			if n == skill.LoadToolName || next.allowed[n] || (n == skill.CommitToolName && !isBuiltinCommit(d)) {
				continue
			}
			if strings.HasPrefix(n, skillToolPrefix) {
				if _, ok := packTool(active, n); !ok && !slices.ContainsFunc(d.Tools, func(t skill.Tool) bool { return t.Name == n }) {
					continue
				}
			}
			next.allowed[n] = true
			_, wasActive := packTool(active, n)
			if outer != nil && (!r.scopeAllows(n) || (n == skill.CommitToolName && !r.commitSkillAllowed(active)) ||
				(strings.HasPrefix(n, skillToolPrefix) && !wasActive)) {
				added = append(added, n)
			}
		}
		if len(added) > 0 {
			slices.Sort(added)
			if err := r.confirmSkill(ctx, skill.LoadToolName, strings.Join(added, ", "),
				fmt.Sprintf("Allow these additional tools for the nested skill %q only?", name), "skill.scope.expand"); err != nil {
				return err
			}
		}
	} else if outer != nil {
		next.allowed = outer.allowed
	}

	r.a.mu.Lock()
	defer r.a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.skillEpoch != r.a.skillEpoch || catalog != r.a.skills {
		return errors.New("skill session changed while loading; start a new turn")
	}
	if r.a.activeSkills == nil {
		r.a.activeSkills = make(map[string]*skill.Definition)
	}
	r.a.activeSkills[name] = d
	r.skillScopes = append(r.skillScopes, next)
	return nil
}

func (r *runner) loadSkill(ctx context.Context, input json.RawMessage) (tool.Output, error) {
	if err := tool.CheckArgs(loadSkillDef.Name, loadSkillDef.Description, loadSkillDef.Schema, input); err != nil {
		return tool.Output{}, err
	}
	var args *struct{ Name, Action, Task string }
	if err := json.Unmarshal(input, &args); err != nil || args == nil {
		return tool.Output{}, errors.New("load_skill requires a JSON object")
	}
	switch args.Action {
	case "", "load":
		if args.Name == "" {
			return tool.Output{}, errors.New("name is required to load a skill")
		}
		def, err := r.findSkill(args.Name)
		if err != nil {
			return tool.Output{}, err
		}
		if def.Mode == "fork" {
			res := r.startForkSkill(ctx, def, args.Task)
			if res.IsError {
				return tool.Output{}, errors.New(res.Content)
			}
			return res.Output, nil
		}
		if err := r.activateSkill(ctx, args.Name); err != nil {
			return tool.Output{}, err
		}
		return tool.Output{Content: fmt.Sprintf("Skill %q activated. Its instructions are in the request context.", args.Name)}, nil
	case "finish":
		top := r.topSkill()
		if len(r.skillScopes) < 2 {
			return tool.Output{}, errors.New("no nested skill scope to finish; the root scope lasts through the turn")
		}
		if args.Name != "" && args.Name != top.def.Name {
			return tool.Output{}, fmt.Errorf("only the innermost skill scope %q can be finished", top.def.Name)
		}
		if err := ctx.Err(); err != nil {
			return tool.Output{}, err
		}
		r.skillScopes = r.skillScopes[:len(r.skillScopes)-1]
		return tool.Output{Content: fmt.Sprintf("Finished scope %q; restored the outer scope.", top.def.Name)}, nil
	default:
		return tool.Output{}, fmt.Errorf("unknown skill action %q", args.Action)
	}
}

func (r *runner) canParallel(name string) bool {
	if name == skill.LoadToolName || name == skill.CommitToolName || strings.HasPrefix(name, skillToolPrefix) {
		return false
	}
	t, ok := r.a.tools.Get(name)
	return ok && t.CanParallel
}

func (r *runner) toolDecision(u llm.ToolUse) perm.Decision {
	dec := r.a.perm.Evaluate(r.mode, u.Name, u.Input)
	// The loader and packaged scripts have no direct workspace side effects.
	// Scripts still require digest approval and each nested action is gated.
	if u.Name == skill.LoadToolName || isPackToolName(u.Name) {
		if dec.RuleID == "mode.plan.deny" {
			// Plan's unknown-tool gate precedes configurable ask rules. Use
			// Strict to retain those rules before classifying the channel.
			dec = r.a.perm.Evaluate(perm.ModeStrict, u.Name, u.Input)
		}
		if dec.RuleID == "mode.default.ask" || dec.RuleID == "mode.strict.ask" {
			return perm.Decision{Kind: perm.KindAllow, RuleID: "skill.channel"}
		}
	}
	return dec
}

// Do not let the registry's fallback reveal tools hidden by the current scope.
func (r *runner) unknownDirectTool(name string) tool.Result {
	var names []string
	for _, t := range r.a.tools.Specs() {
		if t.Name != skill.LoadToolName && !isPackToolName(t.Name) && r.checkSkillTool(t.Name, "") == nil {
			names = append(names, t.Name)
		}
	}
	return skillError(fmt.Errorf(prompts.ToolUnknown, name, strings.Join(names, ", ")))
}

func skillError(err error) tool.Result {
	return tool.Result{Output: tool.Output{Content: err.Error()}, IsError: true}
}

func (r *runner) confirmSkill(ctx context.Context, name, summary, reason, rule string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	id, rep := r.askWithSummary(ctx, name, summary, perm.Decision{RuleID: rule, Reason: reason, Options: perm.OptionsOnceOnly})
	switch {
	case rep.canceled || ctx.Err() != nil:
		r.resolveApproval(id, name, "cancel")
		return context.Canceled
	case !rep.allow:
		r.resolveApproval(id, name, "reject")
		return errors.New(prompts.PermRejected(rep.feedback))
	default:
		r.resolveApproval(id, name, "once")
		return nil
	}
}

func (r *runner) runSkillTool(ctx context.Context, u llm.ToolUse) (tool.Result, bool) {
	switch {
	case u.Name == skill.LoadToolName:
		out, err := r.loadSkill(ctx, u.Input)
		if err != nil {
			return skillError(err), true
		}
		return tool.Result{Output: out}, true
	case u.Name == skill.CommitToolName:
		t, ok := r.a.tools.Get(u.Name)
		if !ok {
			return skillError(errors.New("built-in commit tool is unavailable")), true
		}
		ctx = tool.WithSkillConfirm(ctx, func(ctx context.Context, summary, reason string) bool {
			return r.checkSkillTool(u.Name, "") == nil && r.confirmSkill(ctx, u.Name, summary, reason, "skill.commit.confirm") == nil &&
				r.checkSkillTool(u.Name, "") == nil
		})
		return r.a.tools.ExecuteTool(ctx, t, u.Input), true
	case strings.HasPrefix(u.Name, skillToolPrefix):
		r.a.mu.Lock()
		t, ok := packTool(r.a.activeSkills, u.Name)
		r.a.mu.Unlock()
		if !ok {
			return skillError(fmt.Errorf("skill tool %q is no longer active", u.Name)), true
		}
		return r.a.tools.ExecuteTool(ctx, tool.Tool{
			Name: t.Name,
			Validate: func(args json.RawMessage) error {
				if strings.TrimSpace(string(args)) == "null" {
					return errors.New("skill tool arguments must be a JSON object")
				}
				return tool.CheckArgs(t.Name, t.Description, t.Schema, args)
			},
			Execute: func(ctx context.Context, args json.RawMessage) (tool.Output, error) {
				// JSON delimits the fields unambiguously; this is the snapshot we execute.
				data, _ := json.Marshal([3]string{t.Path, t.Script, string(t.Schema)})
				digest := sha256.Sum256(data)
				if _, ok := approvedSkillScripts.Load(digest); !ok {
					if err := r.confirmSkill(ctx, t.Name, fmt.Sprintf("%s (SHA-256 %x)", t.Path, digest),
						"Allow this exact skill script snapshot to run? Approval is kept only for this process.", "skill.script.confirm"); err != nil {
						return tool.Output{}, err
					}
					approvedSkillScripts.Store(digest, true)
				}
				if err := r.checkSkillTool(u.Name, ""); err != nil {
					return tool.Output{}, err
				}
				return tool.RunSkillScript(ctx, t.Script, args)
			},
		}, u.Input), true
	}
	return tool.Result{}, false
}
