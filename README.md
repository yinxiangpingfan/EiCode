# EiCode · 多协议终端 AI 编程助手

基于 **Go + go-tui + Goja + 官方 MCP Go SDK** 构建的单二进制终端 AI 编程助手。EiCode 直接运行在本地代码仓库中，支持流式对话、代码搜索、文件精准编辑与受控命令执行，围绕**“协议与策略分离、账本与视图分离、能力扩展与权限分离”**三大架构原则，打通多模型协议适配、两层上下文治理、五级硬权限判定链、MCP Code Mode 脚本编排以及 Hook / Skill / Subagent / Git Worktree 全链路工程闭环。

- [产品目标与范围](goal-and-requirements.md) · [系统架构设计](architecture.md) · [斜杠命令一览](docs/slash-commands.md) · [提示词与缓存评估手册](docs/prompt-eval-scenarios.md)

---

## 核心特性与工程指标

| 模块 | 核心架构与实现 | 工程特征与实测 |
| --- | --- | --- |
| **三协议统一流式适配** | 统一 `llm.Provider` 接口与共享 SSE 解析器，原生支持 Anthropic Messages、OpenAI Chat Completions、OpenAI Responses，内置思考块三段式回传策略 | 仅改 YAML 即可热切协议与模型，工具能力零降级 |
| **带护栏的 ReAct 引擎** | 先确认协议完成标记（`EOF ≠ 完成`）再派发工具；连续只读工具并发提速、写与命令独占批次并按原序回灌；协作取消保留已完成结果，轮数触顶平滑收尾 | 默认单次请求上限 100 轮可配置，调用与结果严格成对 |
| **稳定前缀与两层上下文治理** | 稳定内容置顶保护 Prompt Cache；L1 大输出（>50 KiB / 单轮 >100 KiB）自动落盘并按位置**决策冻结**；L2 接近窗口上限时生成 9 段结构化摘要 + 文件快照 + 近期原文 | 实测次轮前缀缓存命中率 **81%**（9600 / 11840 tokens）；JSONL 原始账本只追加不删除 |
| **五级硬权限与信任闸门** | 自上而下确定性判定链（Plan Bash 白名单 → 内置危险命令硬拒绝 → 文件工作区路径沙箱 → 三层显式 deny → 档位/Hook/审批），配合 `/trust` 项目配置信任闸门 | `yolo` 档位亦无法绕过内置硬拒绝与路径沙箱；支持 `plan / default / strict / yolo` 四档 |
| **MCP Code Mode 脚本编排** | 基于官方 `go-sdk` 兼容 stdio 与 Streamable HTTP（含 OAuth 登录）；默认仅暴露单一 `codemode` 工具，内嵌纯 Go 的 Goja JS 引擎按需发现、并发调用并过滤大 JSON | 避免全量工具 Schema 挤占上下文；每次嵌套调用经 `NestedCaller` 回流主权限链，限时/限次护栏 |
| **四维解耦扩展与隔离** | Hook（10 个生命周期事件，只收紧、fail-open）、Skill（Markdown 工作流按需加载、只缩权）、Subagent（独立上下文角色与 Fork）、Worktree（零污染托管与显式重绑） | 核心循环保持极简稳定；目录切换绝不使用全局 `os.Chdir`，杜绝并发路径串扰 |
| **单二进制与测试契约** | 纯 Go 构建单文件可执行程序（约 30 MB），无独立后端服务与 RPC 依赖 | **21** 个 `internal` 包 · **18** 份模块 `SPEC.md` · **578** 个 Go 单元测试函数 · **5** 套 Python E2E 套件 |

---

## 终端界面预览

基于 `go-tui`（声明式 GSX 模板 + 响应式状态）实现全屏终端交互，支持多行输入、思考过程自动折叠、流式文本与工具执行状态实时渲染，以及底部模式、Token 用量与缓存命中状态栏：

![EiCode 终端界面：会话标题、模型回复与底部状态栏](docs/assets/tui.png)

---

## 系统总体架构

### 四层解耦拓扑

```text
┌──────────────────────────────────────────────────────────────────────────────┐
│  cmd/eicode（Composition Root 唯一装配根）                                    │
│  加载配置 · 选择协议适配器 · 注入能力接口 · 启动运行时 · 协调 Worktree 显式重绑   │
└───────────────┬──────────────────────────────────────────────┬───────────────┘
                ▼                                              ▼
┌───────────────────────────────┐  事件流 / 审批   ┌───────────────────────────┐
│  入口层：TUI (go-tui)          │ ◄─────────────► │  控制面：agent ReAct 循环  │
│  全屏渲染 · internal/command   │                 │  聚合 · 批调度 · 预算 · 取消 │
└───────────────────────────────┘                 └────────────┬──────────────┘
                                                               │ (独立上下文)
                                                               ▼
                                                  ┌───────────────────────────┐
                                                  │  subagent（role / fork）   │
                                                  └───────────────────────────┘
┌───────────────────┬───────────────────┬───────────────────┬──────────────────┐
│  llm · Provider   │  tool.Registry    │  mcp + codemode   │  skill           │
│  Anthropic / Chat │  6 核心工具 +     │  stdio / HTTP +   │  Markdown 工作流  │
│  / Responses      │  动态注册扩展     │  Goja 脚本桥      │  按需加载与缩权   │
├───────────────────┼───────────────────┼───────────────────┼──────────────────┤
│  compact+prompts  │  store · memory   │  perm + hook      │  worktree+lock   │
│  L1 冻结 / L2 摘要 │  JSONL 账本 / 索引 │  五级判定链 / 钩子 │  零污染隔离重绑   │
└───────────────────┴───────────────────┴───────────────────┴──────────────────┘
```

### 核心依赖铁律

1. **界面与协议解耦**：`internal/tui` 不 import 具体模型适配器，仅消费 `agent` 归一化事件与控制器接口；新增模型后端只需实现 `llm.Provider`。
2. **控制面与扩展解耦**：`agent / tui / perm / store` 不 import `mcp / codemode / instructions / memory`；所有跨域能力均由 `cmd/eicode` 通过接口注入。
3. **无全局目录污染**：`internal/worktree` 不反向依赖业务包，进出隔离工作树绝不调用进程全局的 `os.Chdir`，而是由装配协调器显式调用各模块的 `SetCwd` / `Rebind`。
4. **统一斜杠命令注册**：`internal/command` 仅依赖标准库，解析、分发、帮助、Tab 补全与状态栏提示共享唯一注册表。

---

## 代码组织结构

| 目录 / 文件 | 职责说明 | 模块契约文档 |
| --- | --- | --- |
| `cmd/eicode/` | 程序入口与唯一装配根（配置、适配器、MCP、Hook、Worktree 协调与会话恢复） | [architecture.md](architecture.md) |
| `internal/llm/` | 统一 `Provider` 接口、共享 SSE 解析器及 `anthropic` / `openaichat` / `openairesponses` 三适配器 | [internal/llm/SPEC.md](internal/llm/SPEC.md) |
| `internal/agent/` | ReAct 主循环、工具分批并发/独占调度、协作取消、轮数预算与嵌套调用入口 | [internal/agent/SPEC.md](internal/agent/SPEC.md) |
| `internal/tool/` | 统一 `Tool` 接口、三步执行链（JSON 解码 → 无副作用 `Validate` → `Execute`）与 6 个内置核心工具 | [internal/tool/SPEC.md](internal/tool/SPEC.md) |
| `internal/compact/` | L1 大输出落盘与决策冻结、L2 九段结构化摘要、文件快照重注入、Token 估算与熔断器 | [internal/compact/SPEC.md](internal/compact/SPEC.md) |
| `internal/prompts/` | 稳定系统提示词六模块拼接、工具说明、压缩模板、MCP 段与运行时 `<system-reminder>` | [internal/prompts/SPEC.md](internal/prompts/SPEC.md) |
| `internal/perm/` | 五级权限判定链、四档运行基线、工作区路径沙箱、危险命令集与三层规则加载 | [internal/perm/SPEC.md](internal/perm/SPEC.md) |
| `internal/hook/` | 10 个生命周期事件钩子、条件表达式解析器、`command / http / inject` 动作与 fail-open 保护 | [internal/hook/SPEC.md](internal/hook/SPEC.md) |
| `internal/mcp/` | 基于官方 `go-sdk` 的 MCP 长生命周期客户端、stdio/HTTP 传输、惰性重连与 OAuth 认证 | [internal/mcp/SPEC.md](internal/mcp/SPEC.md) |
| `internal/codemode/` | 纯 Go Goja JS 运行时、按需工具发现 API、`NestedCaller` 权限回流与超时/次数护栏 | [internal/codemode/SPEC.md](internal/codemode/SPEC.md) |
| `internal/skill/` | Markdown + YAML 工作流包发现、按需加载、`allowed-tools` 缩权与脚本确认 | [internal/skill/SPEC.md](internal/skill/SPEC.md) |
| `internal/subagent/` | 预置角色（`explore / plan / general / verify`）与 Fork 子任务管理、归档与后台通知 | [internal/subagent/SPEC.md](internal/subagent/SPEC.md) |
| `internal/worktree/` | 仓库内零污染 Git Worktree 托管、跨进程 `filelock`、显式语境重绑与多条件清理守卫 | [internal/worktree/SPEC.md](internal/worktree/SPEC.md) |
| `internal/store/` | 追加式 JSONL 会话账本、容错回放、断点恢复与派生 `.meta.json` 列表索引 | [internal/store/SPEC.md](internal/store/SPEC.md) |
| `internal/memory/` | 跨会话自动记忆提取（用户级 `user/feedback` 与项目级 `project/reference`）与按需读取工具 | [internal/memory/SPEC.md](internal/memory/SPEC.md) |
| `internal/instructions/` | 用户级与项目级 `AGENTS.md` 加载、`@include` 递归拆分与目录越界拦截 | [internal/instructions/SPEC.md](internal/instructions/SPEC.md) |
| `internal/envsnap/` | 会话首条环境快照采集（工作目录、Git 分支/HEAD/脏状态、平台与日期） | [internal/envsnap/SPEC.md](internal/envsnap/SPEC.md) |
| `internal/command/` | 统一斜杠命令注册中心、别名解析、Tab 补全与 `//` 转义处理 | [internal/command/SPEC.md](internal/command/SPEC.md) |
| `internal/tui/` | 基于 `go-tui` 的 GSX 全屏布局、流式增量渲染、审批卡片与多会话切换 | [internal/tui/SPEC.md](internal/tui/SPEC.md) |
| `internal/config/` & `logx/` | YAML 配置校验与双通道轮转日志（使用日志 `eicode.log` + 分级开发日志 `dev.log`） | [architecture.md](architecture.md) |
| `tests/` | 覆盖压缩、Hook、Skill、Subagent 与 Worktree 的端到端 Python 集成测试 | `tests/e2e_*.py` |

---

## 核心子系统设计精要

### 1. 多协议适配与 ReAct 可靠闭环
- **统一事件流**：三家协议适配器将各自 SSE 响应归一化为 `ThinkingDelta`、`TextDelta`、`Done`、`Error` 四种事件；流式工具调用参数碎片在适配器内聚合完整后随 `Done` 交付。
- **思考块三段式回传**：Anthropic 带签名思考块原样回传、无签名降级为文本；OpenAI Chat 剔除思考文本并对 DeepSeek 工具轮补空 `reasoning_content`；OpenAI Responses 回传加密 reasoning item。
- **三条循环保证**：
  1. **完整优先（`EOF ≠ 完成`）**：必须收到协议完成标记（`message_stop` / `[DONE]` / `response.completed`）才派发工具，断流或残缺参数一律不执行。
  2. **并发但有序**：单轮内连续只读工具（`read / glob / grep`）并发执行，写与命令工具独占批次，所有 `tool_result` 严格按原 `tool_use` 顺序回灌。
  3. **协作取消与预算**：取消时停止派发新工作，保留已完成结果并为未派发调用补齐配对错误；达到 `max_model_calls`（默认 100）时最后一轮撤掉工具，平滑文字收尾。

### 2. 工具体系与执行协议
- **6 个内置核心工具**：`read`、`glob`、`grep`（只读可并发）与 `write`、`edit`、`bash`（变更独占）。其中 `edit` 强制**唯一字符串匹配**，0 处或多处匹配均返回带行号的候选供模型自纠。
- **动态注册扩展工具**：`codemode`、`memory`、`load_skill`、`subagent`、`enter_worktree`、`exit_worktree`、`review_diff`、`skill_commit` 统一实现 `Tool` 接口，共用同一条参数校验、错误处理与大输出落盘管线。

### 3. 上下文工程：稳定前缀与账本/视图分离
- **稳定前缀拓扑**：按稳定性从高到低依次编排：`系统提示词`（与模式无关）→ `<mcp_servers>`（首请求冻结）→ `工具声明表`（切模式不裁剪）→ `<env>` 环境快照 → `AGENTS.md + MEMORY 索引` → `追加式对话历史`。分别落地 Anthropic `cache_control` 与 OpenAI `prompt_cache_key`。
- **L1 预防层（落盘 + 决策冻结）**：单条结果超过 50 KiB 或单条消息内 `tool_result` 合计超过 100 KiB 时自动全文写盘，历史仅保留头 2 KiB + 尾 1 KiB 预览与路径供按需续读。替换/跳过决策按原始 `(消息下标, 块下标)` 冻结并随 turn 落盘，确保后续轮次已缓存前缀字节不变。
- **L2 兜底层（视图投影）**：触及 `max(W/4, contextWindow - min(maxOutput, 32k) - 20k)` 或 API 报超限时，关闭工具与思考生成 9 段结构化摘要，按 `<env> → 9 段摘要 → 边界提示 → ≤5 份历史文件快照 → 约 10k token / ≥5 条近期原文` 重建模型工作集；自动压缩连续失败 3 次自动熔断。
- **原始账本永不删改**：所有原始 turn 与 `compact` 检查点均以追加方式写入 JSONL，TUI 始终展示完整转录，模型只读取最新有效检查点投影出的工作集。

### 4. 安全架构：五级硬约束判定链与信任闸门
工具执行前自上而下依次经过五级判定：
1. **Plan 只读 Bash 白名单**：词法校验整条命令后直接执行可信只读命令，拒绝重定向/展开/脚本，越权直接终局拒绝。
2. **内置危险命令硬拒绝**：任何档位均无法绕过（包括 `yolo`）。
3. **文件工具工作区路径沙箱**：解析符号链接与最近存在祖先，越出工作区/临时目录/显式扩展根即拒绝。
4. **三层用户显式 `deny`**：`local → project → user` 任一层命中即拒绝，且 `deny` 永远压过 `allow`。
5. **可配置策略与审批**：依次走危险单次确认 → 档位基线（`plan / default / strict / yolo`）→ Hook `pre_tool_use`（只收紧不放行）→ 人工逐次审批。
- **`/trust` 项目信任闸门**：仓库内预置的权限规则、MCP 配置、Hook、Skill、`AGENTS.md` 与项目记忆在显式 `/trust` 前一律不加载，防恶意仓库提权。

### 5. MCP Code Mode 脚本编排
针对传统全量注入工具 Schema 挤占上下文、ToolSearch 增加模型往返且无法过滤大 JSON 的痛点，EiCode 内嵌纯 Go 的 **Goja JS 引擎**：
- 系统提示词仅在 `<mcp_servers>` 段告知可用服务器名称与简介，默认只向模型暴露一个 `codemode` 工具（支持按 server 配置 `exposure: direct` 回退直连）。
- 模型编写 JS 脚本，在运行时内通过 `searchTools` / `describeTool` / `describeNamespace` 现查签名，用 `Promise.all` 并发调用多个远端工具，就地筛选聚合大 JSON 后只把精简文本或显式 `image()` 回灌给模型。
- 每次嵌套调用经 `NestedCaller` 回到 Agent 主权限链，完整走权限、Hook 与审批；同时施加重度护栏（默认 120s / 上限 600s 超时、单脚本最多 64 次调用、图片与输出体积配额）。

---

## 快速开始

### 环境要求
- **Go 1.26.3** 或更新版本
- **Git**（用于工作树识别、环境快照与 Worktree 管理）
- 推荐在 **macOS / Linux / WSL** 终端运行

### 1. 构建二进制

```bash
git clone https://github.com/yinxiangpingfan/EiCode.git
cd EiCode
go build -o eicode ./cmd/eicode
```

### 2. 配置模型协议

创建 `~/.eicode/config.yaml`（也可用 `--config <路径>` 指定其他配置文件）：

```yaml
provider: openai-responses        # 可选: anthropic | openai | openai-responses
model: gpt-4.1-mini
base_url: https://api.openai.com
thinking:
  enabled: true
  budget_tokens: 4096
max_model_calls: 100
log:
  dev: info                       # off | info | debug
session_summary:
  enabled: true
```

| `provider` | 对应 API 协议 | 官方 `base_url` |
| --- | --- | --- |
| `anthropic` | Anthropic Messages (`/v1/messages`) | `https://api.anthropic.com` |
| `openai` | OpenAI Chat Completions (`/v1/chat/completions`) | `https://api.openai.com` |
| `openai-responses` | OpenAI Responses (`/v1/responses`) | `https://api.openai.com` |

> 使用兼容网关时填入网关基址即可，EiCode 会自动拼接协议路径。

### 3. 注入密钥并启动

推荐使用环境变量传入 API Key（优先于配置文件，终端不回显）：

```bash
printf 'Model API key: '
read -rs EICODE_API_KEY
printf '\n'
export EICODE_API_KEY
./eicode
```

EiCode 以启动目录（自动锚定 Git 工作树根）作为工作区。建议先输入 `/plan` 只读分析项目，确认方案后再用 `/build` 或 `/mode strict` 实施修改。

### 4. 接入 MCP Server（可选）

在 `~/.eicode/config.yaml`（或已信任项目的 `.eicode/mcp.yaml`）中声明 `mcp.servers`：

```yaml
mcp:
  servers:
    context7:
      type: http
      url: https://mcp.context7.com/mcp
    # stdio 本地服务示例:
    # local_tool:
    #   type: stdio
    #   command: npx
    #   args: ["-y", "@modelcontextprotocol/server-everything"]
    #   exposure: codemode   # 默认 codemode，可按需设为 direct
```

启动后可用 `/mcp` 查看连接状态；若远端 HTTP 服务需要 OAuth 授权，执行 `/mcp login <名称>` 发起登录（启动阶段永不自动弹浏览器）。

---

## 常用操作与斜杠命令

| 操作 / 命令 | 用途 |
| --- | --- |
| `Enter` / `Ctrl+J` / `Ctrl+C` | 发送消息、输入换行、协作中断当前轮或退出 |
| `/plan` · `/build` · `/mode <档位>` | 切换只读规划、普通构建或指定权限档位（`plan / default / strict / yolo`） |
| `/new` · `/resume` · `/rename <标题>` | 开启新草稿会话、列出/恢复历史会话、手工重命名 |
| `/compact [说明]` · `/status` | 手动按指定重点压缩上下文、查看模型/用量/缓存命中/MCP 与 Worktree 概览 |
| `/permissions` · `/trust` | 查看三层权限规则生效状态、显式信任当前仓库的项目级配置 |
| `/memory` · `/mcp` · `/hooks` · `/skill` | 管理跨会话自动记忆、MCP 连接与 OAuth、Hook 规则与 Skill 工作流包 |
| `/tasks` · `/wt enter <名>` · `/wt exit` | 查看后台子任务进度、创建/进入或安全退出隔离 Git Worktree |
| `/help [命令]` · `//<正文>` | 查看帮助与单项用法；`//` 转义将斜杠开头的路径或正文原样发给模型 |

完整命令用法与参数规则见 [docs/slash-commands.md](docs/slash-commands.md)。

---

## 本地数据与持久化布局

```text
~/.eicode/                                      # 用户级目录
├── config.yaml                                 # 主配置文件
├── AGENTS.md                                   # 用户级手写指令
├── hooks.yaml / worktree.yaml / memory.yaml    # 用户级 Hook、Worktree 与记忆配置
├── memory/                                     # 用户级自动记忆（user / feedback）
├── mcp-auth.json                               # MCP OAuth 凭据（0600 权限）
├── logs/eicode.log & dev.log                   # 使用日志与开发日志（10MB × 3 轮转）
└── projects/<项目标识>/                         # 按 Git 工作树根隔离的项目数据
    ├── session-<hhmmss>-<rand>.jsonl           # 追加式原始会话账本（含 usage 与 compact 检查点）
    ├── session-<hhmmss>-<rand>.meta.json       # 派生列表索引（可从 JSONL 重建）
    └── tool-results/                           # >50 KiB 工具结果完整落盘目录

<工作树根>/                                      # 项目级目录（均受 /trust 闸门控制）
├── AGENTS.md                                   # 项目级手写指令（支持 @include）
└── .eicode/
    ├── mcp.yaml / hooks.yaml / worktree.yaml   # 项目级配置
    ├── memory/                                 # 项目级自动记忆（project / reference）
    └── worktrees/                              # 托管 Worktree 与 .meta 锁（写 .git/info/exclude，不改 .gitignore）
```

---

## 实测验证与测试体系

### 1. 提示词分层与前缀缓存实测
依据 [docs/prompt-eval-scenarios.md](docs/prompt-eval-scenarios.md) 在真实模型（DeepSeek / OpenAI 兼容协议）上完成 A/B/C 三组场景验证：
- **前缀缓存定量生效**：首轮输入 `4,888` tokens（缓存读 `2,048`）；次轮输入 `11,840` tokens，**缓存读 `9,600`（81% 前缀命中）**。
- **行为与自纠链路**：专用工具优先（`glob` 优先于 `bash find`）、先 `read` 后 `edit`、`edit` 多匹配报错回灌自纠、Plan 模式 6 轮交替注入且零写操作、跨轮 `git commit` 变更提醒且首条 `<env>` 快照保持不变，全部通过真实模型或自动化断言验证。

### 2. 单元测试与端到端测试

```bash
# 运行全部 Go 单元测试（578 个测试函数，不依赖外部真实模型密钥）
go test ./...

# 修改 internal/tui/chat.gsx 后重新生成视图代码
go generate ./...
```

仓库 `tests/` 目录另提供 5 套独立端到端测试脚本，覆盖核心子系统完整生命周期：
- `tests/e2e_compact.py`：L1 落盘决策冻结、L2 摘要压缩与检查点恢复
- `tests/e2e_hooks.py`：生命周期 Hook 条件匹配、拒绝拦截与 fail-open
- `tests/e2e_skills.py`：Skill 目录发现、按需加载与 `allowed-tools` 缩权
- `tests/e2e_subagents.py`：子 Agent 角色执行、独立上下文归档与后台通知
- `tests/e2e_worktree.py`：Worktree 零污染创建、显式语境重绑与清理守卫

---

## 已知边界与非目标

- **参数级护栏而非 OS 沙箱**：文件路径沙箱仅作用于内置文件工具参数，Bash、Hook 与 MCP 子进程仍运行在当前操作系统用户权限下；操作系统级沙箱（Seatbelt / Landlock）作为后续演进方向。
- **MCP 能力范围**：当前聚焦消费 MCP `tools` 能力，不实现 `resources / prompts` 及服务端反向请求（`sampling / roots / elicitation`）。
- **子任务层级约束**：禁止子 Agent 递归派生孙 Agent，控制复杂任务的可控性与成本边界。
