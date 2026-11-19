---
id: eicode-arch
parent: eicode
type: architecture-design
title: EiCode 架构设计
status: draft
---

# EiCode 架构设计

单二进制 `eicode`。启动:加载配置 → 初始化双通道日志 → 恢复最近会话 → 启动 TUI。运行主链路:输入提交 → Provider 以 SSE 流式请求 → 归一化事件经 channel 推给 TUI → 响应式渲染;完成后该轮连同 usage 追加进会话 JSONL。

## 模块图

```
cmd/eicode ──> internal/config, internal/logx, internal/llm, internal/store, internal/tui
internal/tui ──> internal/llm(仅类型)、internal/store
internal/llm/<adapters> ──> internal/llm(接口与 SSE 解析)、internal/config(类型)、internal/logx
```

依赖方向铁律:**TUI 不 import 具体适配器**,由 `cmd/eicode` 按 `config.provider` 装配——新增后端只动 `internal/llm/` 且不改 TUI。

## 统一 LLM 接口(internal/llm)

```go
type Provider interface {
    Name() string
    Stream(ctx context.Context, req Request) (<-chan Event, error)
}
// Request{ Model string; History []Message; Thinking *ThinkingOpts }
// Message{ Role; Blocks []Block },Block = Thinking{Text} | Text{Text},顺序保留
// Event{ Kind: ThinkingDelta|TextDelta|Done|Error; Text; Usage; Err }
// Usage{ InputTokens, OutputTokens, CachedTokens uint64; ElapsedMS int64 } —— 附在 Done 上
```

- 事件流是唯一对上层暴露的协议形态;适配器负责把各家 SSE 事件映射为上述四种。
- 助手回复在适配器内聚合为 `Message`,随 Done 一并交付(供会话存储与下轮上下文)。
- 多轮上下文重建:**思考块不入历史**(纯对话下三家均允许剔除,anthropic thinking 块仅 tool-use 场景要求回传)。

## 三适配器要点(internal/llm/{anthropic,openaichat,openairesponses})

| | anthropic | openaichat(旧) | openairesponses(新) |
|---|---|---|---|
| 端点 | `POST {base}/v1/messages` | `POST {base}/v1/chat/completions` | `POST {base}/v1/responses` |
| 认证 | `x-api-key` + `anthropic-version: 2023-06-01` | `Authorization: Bearer` | `Authorization: Bearer` |
| 思考 | body `thinking:{type:enabled,budget_tokens}`;`thinking_delta` 事件 | `delta.reasoning_content`(DeepSeek 系兼容站) | `reasoning:{effort,summary}`;`reasoning_summary_text.delta` |
| 正文 | `content_block_delta` → `text_delta` | `delta.content` | `output_text.delta` |
| 用量 | `message_start`/`message_delta` 里的 usage | 末 chunk(需 `stream_options.include_usage`) | `response.completed` 里的 usage |
| thinking→effort 映射 | budget_tokens 原生 | 不支持,忽略 | budget 档位折算 low/medium/high |

共用一个极简 SSE 行解析器(`data:` 行聚合,空行分发),放 `internal/llm/sse.go`。

## 配置(internal/config)

```yaml
provider: anthropic      # anthropic | openai | openai-responses
model: claude-sonnet-4-20250514
base_url: https://api.anthropic.com
api_key: sk-ant-...
thinking:
  enabled: true
  budget_tokens: 4096
log:
  dev: info              # off | info | debug
```

- 位置 `~/.eicode/config.yaml`,`--config` 可覆盖;`EICODE_API_KEY` 环境变量覆盖 api_key。
- 校验:provider 枚举合法、model/base_url/api_key 非空,否则带清晰报错退出。

## 存储(internal/store)

```
~/.eicode/
  config.yaml
  logs/eicode.log        # 使用日志(info,全局):启动/会话/每轮耗时与 tokens/错误摘要
  logs/dev.log           # 开发日志(全局):HTTP 摘要、SSE 原始事件;级别 log.dev 控制
  projects/<cwd编码>/<session-<hhmmss>-<rand>.jsonl   # 按项目分组,对齐 Claude Code 先例
```

- 会话文件首行 `meta`(session id、时间、cwd、provider、model、版本),之后每轮一行:`user 文本 + assistant blocks + usage + 耗时 + 错误(如有)`。会话文件即使用记录。
- 日志按大小轮转(10MB × 3);TUI 模式一律写文件。
- 恢复策略:启动加载**当前项目(cwd)**最近会话继续;`/new` 开新会话。cwd 编码规则:非字母数字字符替换为 `-`(如 `/Users/x/foo` → `-Users-x-foo`),日志目录不分项目。

## TUI(internal/tui,go-tui)

- GSX 模板 + `tui generate` 代码生成(`go:generate` 指令);构建含生成步骤。
- 布局:flex-col = 标题栏(EiCode · provider/model)/ 聊天滚动区(grow,ref+scrollOffset)/ 底部 `textarea`(Enter 提交、Shift/Alt+Enter 换行)+ 状态行(累计 tokens、轮耗时)。
- 流式:适配器事件 channel 经 `tui.Watch` 回调更新 `State`,正文用内置 `markdown` 组件绑定 `State[string]` 流式重渲染。
- 思考展示:流式期间暗色斜体展开;正文首字到达后折叠为「✻ 思考了 Ns」,keybind/点击可再展开。
- 命令:`/new` 新会话、`/exit`(或 Ctrl+C)退出;界面文案中文。

## 决策记录

- **SSE 而非整段返回**:需求明定;三家适配器都以流式实现,不做非流式回退。
- **思考块不入历史**:免去各家 thinking 回传/签名约束,纯对话语义不变。
- **会话 JSONL 兼作使用记录**:对齐 Claude Code/Codex 先例,避免第三套记账。
- **TUI 隔离于协议**:事件流模型是两者的唯一契约,TUI 可用任意 Provider 做冒烟。
- go-tui 选型:声明式 GSX、响应式 State、channel Watcher 与 SSE 事件流天然契合。
