package main

import (
	"errors"
	"fmt"
	"strings"

	"eicode/internal/instructions"
	"eicode/internal/llm"
	"eicode/internal/memory"
	"eicode/internal/perm"
	"eicode/internal/prompts"
	"eicode/internal/store"
)

// contextSource 实现 agent.ContextSource:每个模型请求前组装会话级前缀——
// AGENTS.md 指令块(项目级在前、用户级在后;项目级受 /trust 门槛)与记忆索引。
// 内容只在请求里出现,不进历史、不参与压缩;续聊读到的是磁盘最新版。
type contextSource struct {
	projectKey string       // 工作树根(store.ProjectKey)
	engine     *perm.Engine // 信任状态来源(可为 nil:视为未信任)
	userDir    string       // 用户数据目录(~/.eicode),空 = 用户级指令不加载
	mem        *memory.Store
	extractor  *memory.Extractor // 可为 nil(未启用提取)
	trusted    func() bool       // 可覆盖的信任判定(测试用);nil 时用 engine.Trusted()
}

func newContextSource(projectKey string, engine *perm.Engine) *contextSource {
	c := &contextSource{projectKey: projectKey, engine: engine}
	if root, err := store.Root(); err == nil {
		c.userDir = root
		c.mem = memory.New(root, projectKey)
	}
	return c
}

// SetMemoryStore 注入记忆仓库(测试或非标准布局)。
func (c *contextSource) SetMemoryStore(s *memory.Store) { c.mem = s }

func (c *contextSource) isTrusted() bool {
	if c.trusted != nil {
		return c.trusted()
	}
	return c.engine != nil && c.engine.Trusted()
}

// HasProjectInstructions 报告工作树根存在 AGENTS.md(不论是否信任);供启动提示。
func (c *contextSource) HasProjectInstructions() bool {
	return instructions.HasProjectFile(c.projectKey)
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
	if !on && c.extractor != nil {
		c.extractor.Reset()
	}
	return nil
}

// MemoryClear 清空作用域;清空后提取器丢弃未处理轮次(不补采清空前的历史)。
func (c *contextSource) MemoryClear(scope string) (string, error) {
	if c.mem == nil {
		return "", errors.New("记忆未装配")
	}
	var descs []string
	clear := func(sc memory.Scope) error {
		dir := c.mem.Dir(sc)
		if dir == "" {
			return nil
		}
		if err := c.mem.Clear(sc); err != nil {
			return err
		}
		descs = append(descs, dir)
		return nil
	}
	switch scope {
	case "all":
		if err := clear(memory.ScopeProject); err != nil {
			return "", err
		}
		if err := clear(memory.ScopeUser); err != nil {
			return "", err
		}
	case "user":
		if err := clear(memory.ScopeUser); err != nil {
			return "", err
		}
	case "project":
		if err := clear(memory.ScopeProject); err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("作用域 %q 不合法", scope)
	}
	if c.extractor != nil {
		c.extractor.Reset()
	}
	return strings.Join(descs, ", "), nil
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

// Context 组装请求前缀:指令块 → 记忆索引。没有内容时返回 nil。
func (c *contextSource) Context() []llm.Message {
	var out []llm.Message
	b := instructions.LoadDirs(c.projectKey, c.userDir, c.isTrusted())
	if text := prompts.ContextInstructions(b.Render()); text != "" {
		out = append(out, llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: text}}})
	}
	if text := c.memoryIndex(); text != "" {
		out = append(out, llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: text}}})
	}
	return out
}

// memoryIndex 两个作用域的索引(项目级需已信任),两级合计受同一预算;关闭时为空。
func (c *contextSource) memoryIndex() string {
	if c.mem == nil || !c.mem.Enabled() {
		return ""
	}
	userNotes, _ := c.mem.Notes(memory.ScopeUser)
	var projNotes []memory.Note
	if c.isTrusted() {
		projNotes, _ = c.mem.Notes(memory.ScopeProject)
	}
	projBody, userBody, omitted := memory.CombinedIndex(projNotes, userNotes, memory.MaxIndexLines, memory.MaxIndexBytes)
	hint := ""
	if omitted > 0 {
		hint = prompts.ContextMemoryOmitted(omitted)
	}
	return prompts.ContextMemoryIndex(projBody, userBody, hint)
}
