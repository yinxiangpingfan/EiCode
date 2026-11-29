package main

import (
	"eicode/internal/instructions"
	"eicode/internal/llm"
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
	trusted    func() bool  // 可覆盖的信任判定(测试用);nil 时用 engine.Trusted()
}

func newContextSource(projectKey string, engine *perm.Engine) *contextSource {
	c := &contextSource{projectKey: projectKey, engine: engine}
	if root, err := store.Root(); err == nil {
		c.userDir = root
	}
	return c
}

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

// Context 组装请求前缀:指令块(→ 记忆索引,后续接入)。没有内容时返回 nil。
func (c *contextSource) Context() []llm.Message {
	b := instructions.LoadDirs(c.projectKey, c.userDir, c.isTrusted())
	if text := prompts.ContextInstructions(b.Render()); text != "" {
		return []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: text}}}}
	}
	return nil
}
