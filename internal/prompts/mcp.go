package prompts

import (
	"fmt"
	"strings"
)

// MCPServer 系统提示词段里的一行:命名空间(mcp__<server>)与一句话简介(可为空)。
type MCPServer struct {
	Name    string
	Summary string
}

// McpServersSection 系统提示词末尾的 <mcp_servers> 段:只列 server,不列工具——
// 工具名与签名由模型在 codemode 脚本里现查。会话首个请求前生成一次,会话内恒定。
func McpServersSection(servers []MCPServer) string {
	if len(servers) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n<mcp_servers>\n")
	b.WriteString("MCP servers whose tools are not declared as tools. Call their tools from codemode scripts with await tools.mcp__<server>__<tool>({ ...args }); list a server's tools and instructions with await describeNamespace(\"mcp__<server>\").\n")
	for _, s := range servers {
		if summary := strings.TrimSpace(s.Summary); summary != "" {
			fmt.Fprintf(&b, "- %s: %s\n", s.Name, summary)
		} else {
			fmt.Fprintf(&b, "- %s\n", s.Name)
		}
	}
	b.WriteString("</mcp_servers>")
	return b.String()
}

// NoticeMcpServersChanged server 集合变化的补充消息:新增(含简介补全)与移除各一行。
func NoticeMcpServersChanged(added, removed []string) string {
	var parts []string
	if len(added) > 0 {
		parts = append(parts, "MCP servers now available to codemode: "+strings.Join(added, ", ")+
			". List a server's tools with await describeNamespace(\"<server>\") inside a codemode script.")
	}
	if len(removed) > 0 {
		parts = append(parts, "MCP servers no longer available: "+strings.Join(removed, ", ")+
			". Their tools must not be called; discover alternatives with describeNamespace or searchTools.")
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " ")
}
