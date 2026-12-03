package main

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"eicode/internal/instructions"
	"eicode/internal/llm"
	"eicode/internal/memory"
	"eicode/internal/perm"
	"eicode/internal/prompts"
	"eicode/internal/store"
)

// contextSource assembles request-only context from session snapshots.
type contextSource struct {
	projectKey string
	engine     *perm.Engine
	userDir    string
	mem        *memory.Store
	extractor  *memory.Extractor
	trusted    func() bool // overrides the engine in tests

	mu                        sync.Mutex
	instructionsRoot          string // AGENTS.md 读取根目录（进出 Worktree 时切换，memory 始终锚定 projectKey）
	userRules, projectRules   *instructions.Bundle
	userNotes, projectNotes   []memory.Note
	userLoaded, projectLoaded bool
}

func newContextSource(projectKey string, engine *perm.Engine) *contextSource {
	c := &contextSource{projectKey: projectKey, instructionsRoot: projectKey, engine: engine}
	if root, err := store.Root(); err == nil {
		c.userDir = root
		c.mem = memory.New(root, projectKey)
	}
	return c
}

// SetInstructionsRoot 切换项目级 AGENTS.md 读取根并清空 projectRules 缓存；
// 保留用户级指令（userRules）与锚定主仓库的自动记忆（mem）。
func (c *contextSource) SetInstructionsRoot(root string) {
	if root == "" {
		root = c.projectKey
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.instructionsRoot == root {
		return
	}
	c.instructionsRoot = root
	c.projectRules = nil
}

// NewSession refreshes both instruction sources and the enabled memory indexes.
func (c *contextSource) NewSession() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.userRules, c.projectRules = nil, nil
	c.userNotes, c.projectNotes = nil, nil
	c.userLoaded, c.projectLoaded = false, false
	c.loadSnapshot(c.isTrusted(), c.MemoryEnabled())
}

func (c *contextSource) isTrusted() bool {
	if c.trusted != nil {
		return c.trusted()
	}
	return c.engine != nil && c.engine.Trusted()
}

// HasProjectInstructions 报告当前指令根目录存在 AGENTS.md(不论是否信任);供启动提示。
func (c *contextSource) HasProjectInstructions() bool {
	c.mu.Lock()
	root := c.instructionsRoot
	c.mu.Unlock()
	if root == "" {
		root = c.projectKey
	}
	return instructions.HasProjectFile(root)
}

// MemoryEnabled 自动记忆开关。
func (c *contextSource) MemoryEnabled() bool { return c.mem != nil && c.mem.Enabled() }

// MemorySetEnabled 开关自动记忆;关闭时同时让提取器丢弃未处理轮次。
func (c *contextSource) MemorySetEnabled(on bool) error {
	if c.mem == nil {
		return errors.New("记忆未装配")
	}
	if err := c.mem.SetEnabled(on); err != nil {
		return err
	}
	if c.extractor != nil {
		c.extractor.Reset()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.userNotes, c.projectNotes = nil, nil
	c.userLoaded, c.projectLoaded = false, false
	return nil
}

func (c *contextSource) memoryScopes(scope string) ([]memory.Scope, error) {
	if c.mem == nil {
		return nil, errors.New("记忆未装配")
	}
	if (scope == "project" || scope == "all") && !c.isTrusted() {
		return nil, errors.New("项目尚未信任，使用 /trust 后可清空项目记忆")
	}
	switch scope {
	case "all":
		return []memory.Scope{memory.ScopeProject, memory.ScopeUser}, nil
	case "user":
		return []memory.Scope{memory.ScopeUser}, nil
	case "project":
		return []memory.Scope{memory.ScopeProject}, nil
	default:
		return nil, fmt.Errorf("作用域 %q 不合法", scope)
	}
}

func (c *contextSource) MemoryClearTarget(scope string) (string, error) {
	scopes, err := c.memoryScopes(scope)
	if err != nil {
		return "", err
	}
	dirs := make([]string, 0, len(scopes))
	for _, sc := range scopes {
		dirs = append(dirs, c.mem.Dir(sc))
	}
	return strings.Join(dirs, "、"), nil
}

// MemoryClear 清空目标笔记并使在途提取作废。
func (c *contextSource) MemoryClear(scope string) (string, error) {
	scopes, err := c.memoryScopes(scope)
	if err != nil {
		return "", err
	}
	if c.extractor != nil {
		c.extractor.Reset()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var dirs []string
	for _, sc := range scopes {
		if err := c.mem.Clear(sc); err != nil {
			return strings.Join(dirs, "、"), err
		}
		dirs = append(dirs, c.mem.Dir(sc))
		if sc == memory.ScopeProject {
			c.projectNotes, c.projectLoaded = nil, true
		} else {
			c.userNotes, c.userLoaded = nil, true
		}
	}
	return strings.Join(dirs, "、"), nil
}

// MemoryReport /memory 报告:开关、两个作用域的目录、条目与路径。
func (c *contextSource) MemoryReport() string {
	if c.mem == nil {
		return "记忆未装配"
	}
	var sb strings.Builder
	state := "开启"
	if !c.mem.Enabled() {
		state = "关闭"
	}
	fmt.Fprintf(&sb, "自动记忆:%s(后台每 %d 轮提取一次,只发送用户与助手正文)\n", state, memory.Trigger)
	for _, sc := range []memory.Scope{memory.ScopeProject, memory.ScopeUser} {
		dir := c.mem.Dir(sc)
		if dir == "" {
			continue
		}
		if sc == memory.ScopeProject && !c.isTrusted() {
			fmt.Fprintf(&sb, "\n[项目级 %s] 未信任,未读取\n", dir)
			continue
		}
		notes, problems := c.mem.Notes(sc)
		fmt.Fprintf(&sb, "\n[%s级 %s] %d 条\n", map[memory.Scope]string{memory.ScopeProject: "项目", memory.ScopeUser: "用户"}[sc], dir, len(notes))
		for _, n := range notes {
			fmt.Fprintf(&sb, "- %s (%s) %s\n", n.Name, n.Type, strings.ReplaceAll(n.Description, "\n", " "))
		}
		for _, p := range problems {
			fmt.Fprintf(&sb, "! %s\n", p)
		}
	}
	return sb.String()
}

// loadSnapshot is called with mu held. Project context can first load when trust is granted.
func (c *contextSource) loadSnapshot(trusted, enabled bool) {
	if c.userRules == nil {
		c.userRules = instructions.LoadDirs("", c.userDir, false)
	}
	if trusted && c.projectRules == nil {
		root := c.instructionsRoot
		if root == "" {
			root = c.projectKey
		}
		c.projectRules = instructions.LoadDirs(root, "", true)
	}
	if !enabled {
		return
	}
	if !c.userLoaded {
		c.userNotes, _ = c.mem.Notes(memory.ScopeUser)
		c.userLoaded = true
	}
	if trusted && !c.projectLoaded {
		c.projectNotes, _ = c.mem.Notes(memory.ScopeProject)
		c.projectLoaded = true
	}
}

func (c *contextSource) index(trusted bool) (project, user string, omitted int) {
	var notes []memory.Note
	if trusted {
		notes = c.projectNotes
	}
	return memory.CombinedIndex(notes, c.userNotes, memory.MaxIndexLines, memory.MaxIndexBytes)
}

// canReadMemory restricts the tool to notes advertised in the active request prefix.
func (c *contextSource) canReadMemory(scope memory.Scope, name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	trusted := c.isTrusted()
	if !c.MemoryEnabled() || (scope == memory.ScopeProject && !trusted) {
		return false
	}
	project, user, _ := c.index(trusted)
	var notes []memory.Note
	var lines int
	switch scope {
	case memory.ScopeProject:
		notes, lines = c.projectNotes, strings.Count(project, "\n")
	case memory.ScopeUser:
		notes, lines = c.userNotes, strings.Count(user, "\n")
	}
	for _, n := range notes[:min(lines, len(notes))] {
		if n.Name == name {
			return true
		}
	}
	return false
}

// Context returns the instruction and memory messages in request order.
func (c *contextSource) Context() []llm.Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	trusted, enabled := c.isTrusted(), c.MemoryEnabled()
	c.loadSnapshot(trusted, enabled)
	var out []llm.Message
	appendText := func(text string) {
		if text != "" {
			out = append(out, llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: text}}})
		}
	}
	var projectRules *instructions.Bundle
	if trusted {
		projectRules = c.projectRules
	}
	appendText(prompts.ContextInstructions(instructions.Combine(projectRules, c.userRules).Render()))
	if enabled {
		project, user, omitted := c.index(trusted)
		if project != "" || user != "" || omitted > 0 {
			hint := ""
			if omitted > 0 {
				hint = prompts.ContextMemoryOmitted(omitted)
			}
			appendText(prompts.ContextMemoryIndex(project, user, hint))
		}
	}
	return out
}
