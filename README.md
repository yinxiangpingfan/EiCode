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

### 界面操作

- `Enter` 发送 · `Ctrl+J` 换行 · `Ctrl+C` 中断流式/退出
- 点击工具行查看参数和结果；点击思考行或按 `Ctrl+T` 展开/折叠思考
- 滚轮或 `Page Up` / `Page Down` 翻阅聊天；滚回底部继续跟随生成
- `/new` 新会话 · `/exit` 退出

## 数据落盘(均在 `~/.eicode/`)

- `projects/<项目路径编码>/session-*.jsonl` — 会话记录,按项目分组,每轮含 usage(model、tokens、耗时);会话文件即使用记录
- `logs/eicode.log` — 使用日志;`logs/dev.log` — 开发日志(HTTP/SSE 细节,级别可调)

## 开发

```bash
go generate ./...   # go-tui GSX 代码生成
go test ./...
```

内置提示词统一维护在 [`internal/prompts`](internal/prompts)：`system.go` 管理 Build、Plan 和收尾指令，`tools.go` 管理工具与参数说明，`feedback.go` 管理回传给模型的错误、状态及续读提示。修改后重新构建即可生效，不需要额外配置文件。

架构与各模块契约见 `architecture.md` 与 `internal/*/SPEC.md`。
