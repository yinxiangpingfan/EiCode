package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"eicode/internal/agent"
	"eicode/internal/codemode"
	"eicode/internal/config"
	"eicode/internal/logx"
	"eicode/internal/mcp"
	"eicode/internal/perm"
	"eicode/internal/tool"
)

// MCP 装配适配器:cmd 是唯一同时认识 mcp、codemode、agent、perm、tool 的地方。

// codemodeCatalog 把已就绪的 codemode server 目录交给 codemode 运行时(每次调用现取)。
type codemodeCatalog struct{ m *mcp.Manager }

func (c codemodeCatalog) Servers() []codemode.Server {
	var out []codemode.Server
	for _, info := range c.m.Servers() {
		if info.Exposure == config.ExposureDirect {
			continue
		}
		s := codemode.Server{Name: info.Name, Description: info.Description, Instructions: info.Instructions}
		for _, t := range info.Tools {
			s.Tools = append(s.Tools, codemode.Tool{Name: mcp.ToolName(info.Name, t.Name), Description: t.Description, InputSchema: t.InputSchema})
		}
		out = append(out, s)
	}
	return out
}

// codemodeSource 系统提示词段与 reminder 用的摘要:命名空间 mcp__<server> + 一句话简介。
type codemodeSource struct{ m *mcp.Manager }

func (c codemodeSource) Servers() []agent.MCPServer {
	var out []agent.MCPServer
	for _, info := range c.m.Servers() {
		if info.Exposure == config.ExposureDirect {
			continue
		}
		out = append(out, agent.MCPServer{Name: "mcp__" + mcp.Identifier(info.Name), Summary: info.Summary()})
	}
	return out
}

// mcpExecutor codemode 脚本里的嵌套调用:由 eicode 侧工具名反查 server 与原名后调用。
func mcpExecutor(m *mcp.Manager) agent.ToolExecutor {
	return func(ctx context.Context, name string, args json.RawMessage) (tool.Result, error) {
		server, toolName, ok := m.Resolve(name)
		if !ok {
			return tool.Result{}, fmt.Errorf("tool %s is not available: unknown MCP tool", name)
		}
		res, err := m.Call(ctx, server, toolName, args)
		if err != nil {
			return tool.Result{}, err
		}
		return tool.Result{Output: tool.Output{Content: res.Text, Images: res.Images}, IsError: res.IsError}, nil
	}
}

// syncDirectTools 返回目录变化回调:exposure: direct 的 server 就绪或工具变化时,
// 把它的工具重新注册进 Registry(先注销该 server 旧的,再注册新的),消失的工具一并注销。
func syncDirectTools(r *tool.Registry, m *mcp.Manager) func(name string, info *mcp.ServerInfo) {
	return func(name string, info *mcp.ServerInfo) {
		if info.Exposure != config.ExposureDirect {
			return
		}
		prefix := "mcp__" + mcp.Identifier(name) + "__"
		for _, existing := range r.Tools() {
			if strings.HasPrefix(existing.Name, prefix) {
				r.Unregister(existing.Name)
			}
		}
		for _, t := range m.Tools(info) {
			if err := r.Register(t); err != nil {
				logx.Dev().Info("注册 direct MCP 工具失败", "tool", t.Name, "err", err.Error())
			}
		}
	}
}

// permToolMeta 权限引擎的元信息查询:只读标注、所属 server、auto_approve。
func permToolMeta(m *mcp.Manager) func(string) (perm.ToolMeta, bool) {
	return func(name string) (perm.ToolMeta, bool) {
		readOnly, server, auto, ok := m.ToolMeta(name)
		return perm.ToolMeta{ReadOnly: readOnly, Server: server, AutoApprove: auto}, ok
	}
}

// hasCodemode 是否有走 codemode 的 server:决定是否注册 codemode 工具(没配 MCP 时工具表字节级不变)。
func hasCodemode(specs []mcp.Spec) bool {
	for _, s := range specs {
		if s.Enabled && s.Exposure != config.ExposureDirect {
			return true
		}
	}
	return false
}

// ---- 项目级 <项目>/.eicode/mcp.yaml:仅在项目已信任时参与 ----

// projectMCPPath 项目级 MCP 声明文件。
func projectMCPPath(cwd string) string { return filepath.Join(cwd, ".eicode", "mcp.yaml") }

// projectTrusted 项目是否已信任(信任标记存在);权限引擎缺失时视为未信任。
func projectTrusted(engine *perm.Engine) bool { return engine != nil && engine.Trusted() }

// ProjectPending 是否存在尚未生效的项目级 MCP 声明(文件存在但项目未信任)。
func (a mcpAdapter) ProjectPending() bool {
	return !projectTrusted(a.engine) && fileExists(a.project)
}

// TrustProject 项目刚被信任后加载项目级声明:同名整项覆盖用户级,新 server 在后台连接。
// 返回处理的 server 数。
func (a mcpAdapter) TrustProject(_ context.Context) (int, error) {
	if !projectTrusted(a.engine) {
		return 0, errors.New("项目尚未信任")
	}
	pm, err := config.LoadMCPServers(a.project)
	if err != nil || pm == nil {
		return 0, err
	}
	return a.m.Upsert(mcp.SpecsOf(pm)), nil
}

func fileExists(p string) bool {
	if p == "" {
		return false
	}
	_, err := os.Stat(p)
	return err == nil
}
