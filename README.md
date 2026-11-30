# EiCode

终端里的 AI 编程助手(类 Claude Code),Go 开发。当前阶段:纯对话 TUI——多轮会话、SSE 流式输出、思考过程展示,支持三种大模型协议,配置文件切换。

## 快速开始

```bash
go generate ./...   # 生成 GSX 模板代码(首次/模板变更后)
go build -o eicode ./cmd/eicode

mkdir -p ~/.eicode
cat > ~/.eicode/config.yaml <<'EOF'
provider: anthropic            # anthropic | openai | openai-responses
model: claude-sonnet-4-20250514
base_url: https://api.anthropic.com
api_key: sk-ant-...            # 也可用环境变量 EICODE_API_KEY
thinking:
  enabled: true
  budget_tokens: 4096
log:
  dev: info                    # off | info | debug
EOF

./eicode
```

### 配置说明

| 字段 | 说明 |
|---|---|
| `provider` | `anthropic`(Messages API)/ `openai`(旧版 Chat Completions)/ `openai-responses`(新版 Responses API) |
| `model` / `base_url` / `api_key` | 模型名、API 地址(可指向兼容网关)、密钥 |
| `thinking.enabled` | 思考模式;anthropic 用 `budget_tokens`,openai-responses 折算 effort,openai 兼容生态按 `reasoning_content` 展示 |
| `log.dev` | 开发日志级别(`~/.eicode/logs/dev.log`);使用日志固定 info(`eicode.log`) |

### MCP server

`mcp.servers` 按名称声明外部 MCP server,启动后在后台连接(stdio 拉起子进程,http 走 Streamable HTTP,新旧两版协议都支持):

```yaml
mcp:
  servers:
    grafana:                      # 名称即工具名前缀:mcp__grafana__<tool>
      type: stdio                 # stdio | http
      command: npx
      args: ["-y", "mcp-grafana"]
      env: { GRAFANA_TOKEN: "${GRAFANA_TOKEN}" }   # 继承当前环境后覆盖;${VAR} 从环境展开,未定义则启动报错
      description: "查指标和仪表盘"                  # 可选:一句话简介(未填时取 server 自报说明的首行)
    context7:
      type: http
      url: https://mcp.context7.com/mcp
      headers: { Authorization: "Bearer ${CTX7_TOKEN}" }   # 未写 Authorization 的 http server 遇 401 走 OAuth
      exposure: direct            # 可选:工具直接声明给模型(像内置工具一样调用);缺省 codemode
      auto_approve: true          # 可选:default 档免审批(deny 规则仍生效,strict 仍询问)
    slow:
      type: stdio
      command: java
      args: ["-jar", "slow-mcp.jar"]
      startup_timeout: 60s        # 可选:连接 + 列工具,缺省 30s
      timeout: 300s               # 可选:单次工具调用,缺省 120s
    off:
      type: stdio
      command: some-mcp
      enabled: false
```

- OAuth 登录的 token 存 `~/.eicode/mcp-auth.json`(0600),自动刷新;启动过程不会弹浏览器,`/mcp login <server>` 才开始登录。
- 缺省(`exposure: codemode`)MCP 工具**不进入模型的工具列表**:模型通过 `codemode` 工具写一段 JavaScript 调用它们——`await tools.mcp__<server>__<tool>({ ...args })` 恒返回 `{ text, images }`,工具名与参数在脚本里用 `describeNamespace("mcp__<server>")`、`describeTool`、`searchTools` 现查;MCP 工具返回的截图、图表用 `image(img)` 交给模型(每张另存临时副本,结果里给路径;每张 ≤5 MB、每次结果 ≤20 张且 ≤16 MB),`exposure: direct` 的工具应答里的图片直接给模型;每次调用都过权限引擎(default 档询问,`auto_approve` 的 server 免问)。转录区里一次 `codemode` 调用显示为一行,展开可看脚本与每次内部调用。系统提示词末尾的 `<mcp_servers>` 段列出可用的 server,之后新增的会以提醒消息告知。
- `exposure: direct` 的 server 把工具直接声明给模型(带完整参数 schema),适合只有一两个工具的 server。
- 项目级声明:`<项目>/.eicode/mcp.yaml`(同样的 `mcp.servers`),与用户级合并、同名时项目级整项覆盖;只在 `/trust` 信任项目后生效(防止恶意仓库借 `command` 执行任意命令)。未信任时启动提示,`/trust` 后立即在后台连接。

### 界面操作

- `Enter` 发送 · `Ctrl+J` 换行 · `Ctrl+C` 中断流式/退出
- 点击工具行查看参数和结果；点击思考行或按 `Ctrl+T` 展开/折叠思考
- 滚轮或 `Page Up` / `Page Down` 翻阅聊天；滚回底部继续跟随生成
- 斜杠命令统一由命令注册中心管理:输入 `/help` 列出全部命令,`/help <命令>` 看单项用法;命令名不区分大小写、支持别名,输入时按 `Tab` 补全(多个候选时 `↑`/`↓` 选择、`Enter` 填入、`Esc` 关闭)。未注册的命令和参数错误会先在界面提示,再原样发给模型;以 `//` 开头可把 `/Users/...` 这类路径或与命令同名的正文原样发送
- `/new`(或 `/clear`)新会话 · `/resume [序号|ID]` 恢复 · `/rename <标题>` · `/exit` 退出
- `/plan` 进入 Plan · `/build` 退出 · `/mode <plan|default|strict|yolo>` 切档 · `/permissions` 查看权限 · `/trust` 信任项目
- `/compact [说明]` 手动压缩上下文(说明用于引导本次摘要重点) · `/memory` 自动记忆 · `/mcp [login|logout <server>]`
- 完整命令清单见 [docs/slash-commands.md](docs/slash-commands.md)

## 数据落盘(均在 `~/.eicode/`)

- `projects/<项目路径编码>/session-*.jsonl` — 会话记录,按项目分组,每轮含 usage(model、tokens、耗时);会话文件即使用记录
- `projects/<项目路径编码>/tool-results/` — 超过 50 KB 的工具结果把完整输出存在这里,回灌保留头尾并给出路径(模型可用 read 分页续读,TUI 展开工具行可看完整内容);只读工具可访问该目录,写工具不可
- `logs/eicode.log` — 使用日志;`logs/dev.log` — 开发日志(HTTP/SSE 细节,级别可调)

## 开发

```bash
go generate ./...   # go-tui GSX 代码生成
go test ./...
```

内置提示词统一维护在 [`internal/prompts`](internal/prompts)：`system.go` 管理 Build、Plan 和收尾指令，`tools.go` 管理工具与参数说明，`feedback.go` 管理回传给模型的错误、状态及续读提示。修改后重新构建即可生效，不需要额外配置文件。

MCP 客户端在 [`internal/mcp`](internal/mcp):每个 server 一个长生命周期客户端,断开后在下一次调用时惰性重连;脚本运行时在 [`internal/codemode`](internal/codemode)(goja 解释器,模型写的 JS 只能通过 `tools.*` 调用 MCP 工具)。

架构与各模块契约见 `architecture.md` 与 `internal/*/SPEC.md`。
