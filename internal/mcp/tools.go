package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"eicode/internal/tool"
)

// Tools 把一个 server 的目录包成可直接注册的 tool.Tool(exposure: direct 用):
// Validate 按服务端 schema 预检参数,Execute 走 Call(惰性重连、超时)。
// 元数据取自服务端标注:ReadOnly=readOnlyHint、Destructive=destructiveHint(缺省 true)、
// 只有只读标注的工具可并发;Plan 取 ReadOnly(只读标注的工具在 plan 档可用)。
func (m *Manager) Tools(info *ServerInfo) []tool.Tool {
	out := make([]tool.Tool, 0, len(info.Tools))
	for _, ti := range info.Tools {
		name := ToolName(info.Name, ti.Name)
		toolName := ti.Name
		desc := ti.Description
		if d := strings.TrimSpace(desc); d != "" {
			desc = d
		}
		schema := ti.InputSchema
		out = append(out, tool.Tool{
			Name: name, Description: desc, Schema: schema,
			CanParallel: ti.ReadOnly, ReadOnly: ti.ReadOnly, Destructive: ti.Destructive, Plan: ti.ReadOnly,
			Validate: func(args json.RawMessage) error {
				return tool.CheckArgs(name, desc, schema, args)
			},
			Execute: func(ctx context.Context, args json.RawMessage) (tool.Output, error) {
				res, err := m.Call(ctx, info.Name, toolName, args)
				if err != nil {
					return tool.Output{}, err // 未能执行(传输/协议错误):错误文案即回灌
				}
				if res.IsError {
					return tool.Output{Content: res.Text, Images: res.Images}, errors.New(res.Text) // 工具自报错误:原文与图片回灌并标为错误
				}
				return tool.Output{Content: res.Text, Images: res.Images}, nil
			},
		})
	}
	return out
}

// Resolve 由 eicode 侧工具名(mcp__<server>__<tool>,可能带截断哈希后缀)反查所属 server
// 与 server 侧原名;目录变化后可能查不到。
func (m *Manager) Resolve(name string) (server, toolName string, ok bool) {
	for _, info := range m.Servers() {
		for _, ti := range info.Tools {
			if ToolName(info.Name, ti.Name) == name {
				return info.Name, ti.Name, true
			}
		}
	}
	return "", "", false
}

// ToolMeta 工具的权限元信息:只读标注、所属 server、server 是否 auto_approve。
func (m *Manager) ToolMeta(name string) (readOnly bool, server string, autoApprove bool, ok bool) {
	sv, _, found := m.Resolve(name)
	if !found {
		return false, "", false, false
	}
	auto := false
	for _, s := range m.servers {
		if s.spec.Name == sv {
			auto = s.spec.AutoApprove
		}
	}
	return m.toolReadOnly(sv, name), sv, auto, true
}

func (m *Manager) toolReadOnly(server, name string) bool {
	for _, info := range m.Servers() {
		if info.Name != server {
			continue
		}
		for _, ti := range info.Tools {
			if ToolName(info.Name, ti.Name) == name {
				return ti.ReadOnly
			}
		}
	}
	return false
}
