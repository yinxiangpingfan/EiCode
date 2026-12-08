# EiCode

EiCode 是用 Go 编写的终端 AI 编程助手。它可以在当前项目中搜索代码、修改文件和运行命令，并在终端里实时展示模型回复和工具执行结果。你可以先用 Plan 模式浏览代码和拟定方案，确认后再发消息让模型实施。

![EiCode 终端界面：会话标题、模型回复与底部状态栏](docs/assets/tui.png)

## 主要功能

- **流式对话与工具调用**：支持 Anthropic Messages、OpenAI Chat Completions 和 OpenAI Responses。模型可在一次任务中多次调用工具，并根据结果继续执行。
- **会话与记忆**：对话按项目保存在本地，可以恢复历史会话。长会话会将大段工具输出单独存盘，并在接近模型上下文上限时压缩较早的对话。自动记忆可把用户偏好和项目知识留给后续会话使用。
- **MCP 工具扩展**：支持 stdio 和 Streamable HTTP。默认使用 Code Mode，模型可以在一段 JavaScript 中按需发现工具、发起多次调用并筛选结果。每次调用都经过权限检查。
- **Skill 与子任务**：可以用 Markdown 定义可复用的工作流程。主 Agent 可以把代码探索或审查委派给子 Agent，子任务使用独立上下文，可以在后台并行运行，也可以用 Git Worktree 隔离文件改动。

## 快速开始

需要 **Go 1.26.3 或更新版本**和 Git。从源码构建：

```bash
git clone https://github.com/yinxiangpingfan/EiCode.git
cd EiCode
go build -o eicode ./cmd/eicode
```

创建 `~/.eicode` 目录，在 `~/.eicode/config.yaml` 中填入模型设置。下面以 OpenAI Responses 为例，请使用 API 账号可调用的模型：

```yaml
provider: openai-responses
model: gpt-4.1-mini
base_url: https://api.openai.com
```

在 Bash 或 Zsh 中输入模型 API Key 并启动。终端不会回显输入的 Key。

```bash
printf 'Model API key: '
read -rs EICODE_API_KEY
printf '\n'
export EICODE_API_KEY
./eicode
```

EiCode 使用启动时所在的目录确定工作区。要在另一个项目里使用，请先进入该项目目录，然后通过绝对路径运行 `eicode`。可以先输入 `/plan`，再问「这个项目的入口在哪里？该怎么运行？」

### 模型配置

| `provider` | API 协议 | 官方 `base_url` |
| --- | --- | --- |
| `anthropic` | Anthropic Messages | `https://api.anthropic.com` |
| `openai` | OpenAI Chat Completions | `https://api.openai.com` |
| `openai-responses` | OpenAI Responses | `https://api.openai.com` |

使用兼容网关时，请填写网关提供的 API 基址。EiCode 会拼接请求路径，例如 `/v1/responses`。也可以在本地配置填写 `api_key`，但不要把含密钥的配置提交到 Git。`EICODE_API_KEY` 优先于配置文件中的值；启动参数 `--config <路径>` 可指定其他配置文件。

### 常用操作

| 操作 | 用途 |
| --- | --- |
| `Enter` / `Ctrl+J` / `Ctrl+C` | 发送、换行、中断或退出 |
| `/plan` / `/build` | 进入只读规划模式、返回普通模式 |
| `/new` / `/resume` | 创建新会话、查看或恢复历史会话 |
| `/compact` / `/memory` | 手动压缩上下文、管理跨会话记忆 |
| `/mcp` / `/skill` / `/tasks` | 查看 MCP 连接、管理 Skill、查看子任务 |
| `/wt enter <名称>` | 创建或进入隔离的 Git Worktree |

输入 `/help` 可查看全部命令，输入 `/help <命令>` 可查看单项用法。更多示例见[斜杠命令文档](docs/slash-commands.md)。

### 接入 MCP

在 `~/.eicode/config.yaml` 中加入 `mcp.servers`。下面演示 HTTP 服务的写法：

```yaml
mcp:
  servers:
    context7:
      type: http
      url: https://mcp.context7.com/mcp
```

启动后可用 `/mcp` 查看连接状态。stdio 服务使用 `type: stdio`，并填写启动命令 `command` 和所需的 `args`。如果 HTTP 服务要求 OAuth 登录，可以用 `/mcp login <名称>` 发起授权。具体字段和项目级配置见 [MCP 模块文档](internal/mcp/SPEC.md)。

项目级 MCP 配置、Hook 与 Skill 需要信任后才能加载。只有在确认项目配置来源可信时才用 `/trust`，因为配置可以启动本地进程。审批 Shell 命令前请检查命令内容，EiCode 的工具权限不提供操作系统级沙箱。

## 本地数据

会话与工具输出默认保存在 `~/.eicode/projects/`，运行日志保存在 `~/.eicode/logs/`。已信任项目的自动记忆可保存在仓库的 `.eicode/memory/` 下。分享这些文件前，请先检查其中是否含有模型交互记录和项目数据。

## 开发与设计

```bash
go test ./...
```

终端界面由 [go-tui](https://github.com/grindlemire/go-tui) 渲染。修改 `internal/tui/chat.gsx` 后，请运行 `go generate ./...` 更新已提交的生成代码。MCP Code Mode 使用 [Goja](https://github.com/dop251/goja) 执行脚本。

[架构设计](architecture.md)说明模型适配、Agent 循环与终端界面如何配合。上下文管理、工具权限与子任务执行的细节见[上下文压缩](internal/compact/SPEC.md)、[权限引擎](internal/perm/SPEC.md)和[子 Agent](internal/subagent/SPEC.md)文档。项目的设计也参考了 MewCode Coding Agent 的课程资料。
