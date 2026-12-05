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
cmd/eicode ──> internal/config, internal/logx, internal/llm/<adapters>, internal/tool, internal/perm, internal/hook, internal/compact, internal/agent, internal/mcp, internal/codemode, internal/store, internal/tui, internal/instructions, internal/memory, internal/worktree, internal/skill
internal/command ──> 标准库(仅经 Env 控制接口触达外部能力)
internal/tui ──> internal/command(斜杠命令解析与分发)、internal/agent(事件与会话入口)、internal/compact(仅 token 估算)、internal/perm(档位/信任/规则来源快照)、internal/store、internal/llm(仅类型)、internal/skill(发现与详情)
internal/agent ──> internal/llm、internal/tool、internal/perm、internal/hook、internal/compact、internal/logx、internal/prompts、internal/skill(加载快照)
internal/skill ──> 标准库、YAML 与 JSON Schema 校验库
internal/store ──> internal/llm、internal/logx、internal/compact(仅决策记录类型)
internal/compact ──> internal/llm、internal/prompts、internal/logx
internal/perm ──> internal/tool(仅受限校验导出)、internal/prompts
internal/hook ──> internal/perm(仅导出的 glob 匹配)、internal/prompts、internal/logx
internal/tool ──> internal/llm(仅类型)、internal/prompts、goja（目录型 Skill 脚本）
internal/instructions ──> 标准库(工作树根与信任由 cmd 传入)
internal/memory ──> internal/llm(Provider/Request)、internal/tool(Tool 类型,按需读取工具)、internal/prompts、internal/logx
internal/mcp ──> go-sdk/mcp、internal/config(类型)、internal/tool(Tool 类型与参数预检)、internal/logx
internal/codemode ──> goja、internal/tool(Tool/NestedCaller/参数预检)、internal/prompts
internal/worktree ──> 标准库、gopkg.in/yaml.v3、internal/filelock、internal/logx
internal/llm/<adapters> ──> internal/llm(接口与 SSE 解析)、internal/config(类型)、internal/logx
```

斜杠命令的方向铁律:`internal/command` 只依赖标准库,所有 `/` 输入的解析、分发与发现(帮助/Tab/状态栏提示)都在这里且只有这一份注册表;静态命令定义与校验由 `internal/command` 持有。TUI 通过 `Actions` 连接既有控制器，并将 Skill 目录注册进同一注册表。

MCP 与 codemode 的方向铁律:agent/tui/perm/store 不 import mcp/codemode。cmd 是唯一同时认识它们的地方——工具目录、server 摘要、嵌套调用执行入口、权限元信息都由 cmd 用适配器注入;TUI 只认 `MCPController` 接口,agent 只认 `MCPSource`/`ToolExecutor`,codemode 只认 `Catalog` 与 ctx 里的 `tool.NestedCaller`。

指令与记忆的方向铁律:agent/tui 不 import instructions/memory——TUI 只认 `ContextController`/`SessionController`/`TurnObserver`,agent 只认 `ContextSource`(每请求前现取 `[]llm.Message`),全部由 cmd 的 `contextSource` 适配;记忆的 `memory` 工具经 `Registry.Register` 挂进工具表,tool 包不认识 memory。

Skill 的边界：cmd 把当前工作树与信任状态映射到 `eicode-skill` 的目录；Agent 装配当前会话的激活状态、单轮白名单与审批。Skill 内容通过请求前缀投递，不改写历史，也不进入稳定系统提示词。脚本运行时通过 Agent 的嵌套入口调用工具，不直接接触宿主环境。

Hook 的方向铁律:hook 不 import agent/tui/mcp/codemode。agent 直接持有引擎(与 perm 相同)并触发循环内的事件;cmd 构造引擎、触发进程起止事件、经 TUI 的 `SetSessionHook` 回调接收会话开始,并以 `HookController`(运行记录推送与 `/hooks` 快照)把状态交给 TUI;TUI 不 import hook。

Worktree 的方向铁律:`internal/worktree` 不 import agent/tui/perm/hook/store/memory/instructions/command;TUI 只认 `WorktreeController` 接口;进出 Worktree 绝不调用 `os.Chdir`,全部由 `cmd/eicode` 的协调器通过显式 `SetCwd`/`Rebind` 联动切换运行时组件。

依赖方向铁律:**TUI 不 import 具体适配器**,由 `cmd/eicode` 按 `config.provider` 装配——新增后端只动 `internal/llm/` 且不改 TUI。

## 统一 LLM 接口(internal/llm)

```go
type Provider interface {
    Name() string
    Stream(ctx context.Context, req Request) (<-chan Event, error)
}
// Request{ Model; History []Message; Thinking *ThinkingOpts; Tools []ToolDef; System string; CacheKey string }
// Message{ Role; Origin; Blocks []Block };Block = Thinking{Text,Signature,Redacted} | Text{Text}
//          | ToolUse{ID,Name,Input} | ToolResult{ToolID,Name,Content,IsError}
// ToolResult 以 user 消息块表示(anthropic 语义原生;openai 系适配器转 role:"tool"/function_call_output)
// Origin(env/reminder)标记系统注入消息,仅持久化与展示用,不参与协议编码
// Event{ Kind: ThinkingDelta|TextDelta|Done|Error; Text; Usage; Err }
// Usage{ InputTokens, OutputTokens, CachedTokens uint64; ElapsedMS int64 } —— 附在 Done 上
```

- 事件流是唯一对上层暴露的协议形态;适配器负责把各家 SSE 事件映射为上述四种。
- 助手回复在适配器内聚合为 `Message`,随 Done 一并交付(供会话存储与下轮上下文);**流式工具调用参数碎片同样在适配器内聚合,拼完随 Done 交付**,不新增事件种类。
- 多轮上下文重建按**思考块三段式政策**(源码级对齐 pi,推翻早期「思考块不入历史」):anthropic 带签名 thinking 块全量原样回传,无签名(流中断)降级为文本块,redacted_thinking 原样;openaichat 剔除思考文本,但 DeepSeek 端点(URL 识别)工具轮 assistant 消息补 `reasoning_content:""` 空字段(缺失会 400);openairesponses 剔除明文思考,回传 encrypted reasoning item(`include:["reasoning.encrypted_content"]`,剥 `rs_` id,无内容跳过)。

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
max_model_calls: 100    # 每次用户请求的模型调用上限(正整数)
context_window: 0       # 可选:覆写模型上下文窗口(0 = 查内置表,未知默认 200k)
max_output_tokens: 0    # 可选:覆写模型最大输出上限(0 = 查内置表,未知默认 32k)
session_summary:        # 会话列表的后台语义摘要(默认开启;与自动记忆开关无关)
  enabled: true
```

- 位置 `~/.eicode/config.yaml`,`--config` 可覆盖;`EICODE_API_KEY` 环境变量覆盖 api_key。
- 校验:provider 枚举合法、model/base_url/api_key 非空、max_model_calls 为正整数,否则带清晰报错退出。
- MCP server 列表:`mcp.servers` 按名称映射,字段与校验见 `eicode-mcp`;另有项目级 `<项目>/.eicode/mcp.yaml`(同样的结构,同名整项覆盖用户级),只在 `/trust` 信任项目后参与(信任标记与 permissions 共用,见 `eicode-perm`)。
- Hook 规则文件:用户级 `~/.eicode/hooks.yaml` 与项目级 `<项目>/.eicode/hooks.yaml` 两层,项目级只在 `/trust` 信任项目后参与;结构与校验见 `eicode-hook`。

## 存储(internal/store)

```
~/.eicode/
  config.yaml
  AGENTS.md             # 用户级手写指令(eicode-instructions)
  hooks.yaml            # 用户级 hook 规则(eicode-hook)
  worktree.yaml         # 用户级 Worktree 初始化与清理配置(eicode-worktree)
  memory.yaml           # 自动记忆开关与版本(eicode-memory)
  memory/               # 用户级自动记忆:user、feedback(每条一个 .md + MEMORY.md 索引)
  mcp-auth.json          # MCP 的 OAuth 令牌与动态注册结果(0600,按 server 分条,自动刷新)
  logs/eicode.log        # 使用日志(info,全局):启动/会话/每轮耗时与 tokens/错误摘要
  logs/dev.log           # 开发日志(全局):HTTP 摘要、SSE 原始事件;级别 log.dev 控制
  projects/<项目标识>/<session-<hhmmss>-<rand>.jsonl   # 按项目分组,对齐 Claude Code 先例
  projects/<项目标识>/<session-…>.meta.json            # 派生的会话索引(列表不扫正文;可重建)
  projects/<项目标识>/tool-results/         # 超过 50KB 的工具结果完整落盘(对齐 Claude Code/Cursor),只读工具可读
  (系统临时目录)/eicode/images/             # 工具结果里图片的临时副本(供用户打开;图片本体内联在会话文件里)
<工作树根>/
  AGENTS.md             # 项目级手写指令(受 /trust 门槛)
  .eicode/memory/       # 项目级自动记忆:project、reference(项目可 .gitignore 或提交)
  .eicode/hooks.yaml    # 项目级 hook 规则(受 /trust 门槛,eicode-hook)
  .eicode/worktree.yaml # 项目级 Worktree 初始化与清理配置(post_create 受 /trust 门槛,eicode-worktree)
  .eicode/worktrees/    # 托管 Git Worktree 目录与 .meta 元数据/锁(经 .git/info/exclude 忽略,不改 .gitignore)
```

- 会话文件首行 `meta`(session id、时间、cwd、provider、model、版本),之后每轮一行:`user 文本 + assistant blocks + usage + 耗时 + 错误(如有)`。会话文件即使用记录。容错回放、单写入者和会话元数据合并见 `eicode-store`。记忆文件的跨进程提交与清空见 `eicode-memory`。
- 日志按大小轮转(10MB × 3);TUI 模式一律写文件。
- 恢复策略:启动加载**当前项目**最近有内容的会话。没有归档或执行 `/new` 时先进入草稿，首次发送才保存用户输入与环境快照。`/resume` 跳过确认无输入的归档，见 `eicode-store`。项目标识取 Git 工作树根(`ProjectKey`),从仓库内任意子目录启动与仓库根共用会话目录、信任标记与项目级配置;非字母数字字符替换为 `-`(如 `/Users/x/foo` → `-Users-x-foo`),子目录的旧归档在通过所属工作树核验后继续可用，原文件保持原位。日志目录不分项目。

## TUI(internal/tui,go-tui)

GSX 描述全屏布局，go-tui 主线程处理键鼠、Agent 增量及视口渲染；会话存储与协议适配不在 TUI 层。输入、滚动和排版缓存的契约见 `eicode-tui`。

## 工具与循环拓扑

- `internal/tool` 统一 Tool 接口与注册层:Registry.Execute 三步链(参数 JSON 对象 → Validate 无副作用预检 → Execute),错误文案即工具结果回灌;edit 唯一匹配语义;结果 50KB 截断;详见其 SPEC。
- `internal/agent` ReAct 循环:流式 → 归一化结束信号判定 → 见 ToolUse 分批执行(连续 CanParallel 并发、不可并行独占,结果按原 tool_use 顺序回灌)→ 回灌再请求,直到无工具调用/触顶/取消/截止/请求或协议错误;对 TUI 只暴露事件 channel。每次用户请求有模型调用上限(默认 100,`max_model_calls` 可调),触顶最后一轮无工具文字收尾。派发前每工具先过 `internal/perm` 权限引擎,再过 `internal/hook`:perm 拒绝回灌、询问挂起(ApprovalAsk/Done 事件 + ReplyApproval)、放行执行(plan 档受限 bash走专用入口);hook 的 pre_tool_use 规则在 perm 硬拒绝之后、审批之前运行,只能拒绝(`hook.<id>` 作为 ruleId 回灌);判定 ruleId+原因随工具记录落 JSONL。子 Agent 使用独立 Agent 实例。`eicode-subagent` 负责执行生命周期、任务留档与通知；Provider 复用，工具工作目录、审批路由和 Hook 消息队列按任务隔离。一般 Fork 可复用父请求的稳定前缀；更严格的工具规则优先于缓存复用。
- `internal/perm` 权限引擎:档位(plan/default/strict/yolo)、三层规则(含目录信任门槛)、危险命令两级集、工作区硬沙箱、审批判定链——契约见其 SPEC。
- **Hook 规则引擎**(`internal/hook`):YAML 规则「事件 + 条件 + 动作」,嵌入会话开始、用户轮起止、每次模型请求前后、工具执行前后、压缩完成与进程起止;拒绝只收紧、fail-open;注入经补充消息通道在请求边界投递;详见其 SPEC。
- **MCP 与 codemode**:`internal/mcp` 为每个 server 持一个长生命周期客户端对象(配置、工具目录、凭据、会话句柄;stdio 是子进程,新版 HTTP 没有会话只是句柄),启动后台连接、断开惰性重连;`internal/codemode` 在 goja 里跑模型写的 JavaScript,`tools.<name>(args)` 经 ctx 里的 `tool.NestedCaller` 回到 agent 的判定与审批路径(与直接调用同一条),工具调用在脚本与宿主之间往返、不经过模型,只有脚本输出回灌。远端工具的参数按服务端 `inputSchema` 在发送前预检,错误附完整签名。
- 工具命名对齐 Claude Code(read/write/edit/glob/grep/bash)。内置系统指令、工具说明与回灌文案由 `eicode-prompts` 统一维护；指令选择、工具权限和执行留在各自的模块。

## 提示词分层与缓存拓扑

请求前缀按「越稳定越靠前」分两个通道:

- **可缓存通道**:稳定系统提示词(六模块按优先级拼接,与模式无关)+ 会话级 `<mcp_servers>` 段(首个请求前按当时已就绪的 MCP server 生成一次,会话内恒定,`/new` 重建;排在稳定模块之后,跨会话只有相同的前缀部分复用缓存)+ 工具表(内置工具声明不随模式裁剪、描述字节级一致;配置了 MCP server 时多一个 `codemode` 工具,`exposure: direct` 的远端工具随目录就绪注册)。
- **对话通道**(追加式增长):环境快照消息(会话首条,`internal/envsnap` 采集,`<env>` 块;会话内不变)→ 对话历史 → 运行时补充消息(agent 注入的 `<system-reminder>`,user 角色持久入历史:Plan 节奏提醒、git 变更补发、MCP server 新增/移除、触顶收尾)。
- **会话级前缀**通过 `Request.Prefix` 在 `<env>` 之后依次提供 `AGENTS.md` 指令和 `MEMORY.md` 索引。使用会话快照维持请求前缀稳定，信任、开关和清空可以改变后续请求中的可见内容。生命周期见 `eicode-instructions` 与 `eicode-memory`。
- **缓存落地**:anthropic 请求顶层 `cache_control`(自动模式);openai 两协议附 `prompt_cache_key`=会话 id;DeepSeek 端点另按 `prompt_cache_hit_tokens` 读缓存命中。模式切换不重建缓存;MCP server 的新增/移除经补充消息告知(系统提示词段在会话内不变)。
- **上下文管理与压缩**(`internal/compact`,详见 `eicode-compact`):每次 API 请求前按序执行两层——**L1 预防层**(单条工具结果 >50KB 由工具层写盘仅留头 2KB+尾 1KB 短预览与路径;单条消息内全部 `tool_result` 合计 >100KB 时按体积降序依次写盘——**决策冻结模式**:原始历史永不修改,按原始消息和块位置冻结替换决策,随轮次落盘并在恢复会话时复用,已冻结结果的请求内容保持字节一致,有利于复用 Prompt Cache)→ **L2 兜底层**(按上次真实 `InputTokens` + 新增消息估算,达 `contextWindow - min(maxOutput, 32k) - 20k` 或遇 API 超限错误时触发;关闭 Tools 与 Thinking 调主模型生成 `<analysis>` 草稿 + 9 段 `<summary>`,丢弃草稿)。压缩后上下文按 `<env>` → 9 段摘要 → 边界提示 → 最多 5 个成功读取的历史文件快照 → 保留近期原文(10k token 或至少 5 条消息,手动 `/compact` 与自动统一)→ 后续新消息拼装;会话 JSONL 追加式记录 `compact` 节点不删旧历史,TUI 渲染压缩分割线;自动压缩连续失败 3 次熔断。

评估手段:usage 缓存字段(输入总量已含命中,另列缓存读/写)+ `docs/prompt-eval-scenarios.md` 人工场景手册。

## 决策记录

- **权限判定链顺序即语义**(2026-11,调研 opencode v2/ZCode/Claude Code/Codex/Gemini CLI 后定稿):plan 档 bash 白名单前置终局(审批不能解除只读)→ 内置危险 deny 集(yolo 也不越过)→ 工作区硬沙箱 → 三层 deny → 危险单次确认 → 档位闸门基线 → ask → allow → 基线兜底。理由:ZCode yolo 无视 deny 是其争议点,opencode「always 永不覆盖 deny」是行业共识;plan 下非白名单直接拒绝(白名单/拒绝派:ZCode、Gemini、eicode),不走 Claude Code 的询问/分类器路线。
- **三层权限文件 + 信任门槛**(Claude Code 式):local > project > user;项目内两层首次生效前需 `/trust` 确认,防恶意 repo 预置 allow 提权;「始终允许」= 显式信任动作,写入 local 并落信任标记。无会话级内存记忆。
- **路径沙箱是参数级硬边界,不是 OS 沙箱**:cwd+temp 双默认根 + extra_roots 配置扩根;越界直接拒绝不弹审批(「永久允许」不用于路径);bash 不受路径检查,由档位询问兜底;OS 级沙箱(Seatbelt/landlock)列为后续层。
- **SSE 而非整段返回**:需求明定;三家适配器都以流式实现,不做非流式回退。
- **思考块回传三段式**(推翻原「思考块不入历史」):anthropic 全回传(带签名)、无签名降级文本、redacted 原样;openaichat 剔除+DeepSeek 空字段补丁;openairesponses 回传 encrypted reasoning。依据:Anthropic 官方工具循环硬性要求 + pi/opencode 源码级先例(漏传即 400)。
- **工具调用拼完随 Done 交付,不新增流式事件**:工具参数量小,聚合延迟无感;事件契约保持四种。
- **会话 JSONL 兼作使用记录**:对齐 Claude Code/Codex 先例,避免第三套记账。
- **TUI 隔离于协议与 Provider**:TUI 只消费 agent 事件,事件流模型是唯一契约。
- **先确认响应完整，再派发工具**：`eicode-llm` 负责识别协议完成标记和结束信号；`eicode-agent` 只调度完整且可接受的工具调用。网络 EOF 本身不是完成信号，不能触发执行。
- **取消保存而非丢弃**(推翻早期「中断不落盘」):取消后停止派发新工作,但已完成工具结果、已接收正文与终止原因照常落盘;未启动/无确定结果的调用不记为成功,调用与结果始终配对。依据:半段计划与已完成写入对用户有真实价值。
- **Plan 受限 Bash 是命令白名单,不是沙箱**:校验整条命令(词法切分+逐段白名单)后才直接 exec 可信可执行文件,不再过 `bash -c`;拒绝重定向/替换/展开/脚本/测试。越权拒绝按原调用 ID 回灌错误,不终止循环、不弹审批。
- go-tui 选型:声明式 GSX、响应式 State、channel Watcher 与 SSE 事件流天然契合。
- **MCP 工具经 codemode 脚本调用,不走 ToolSearch 延迟加载**(2026-11,调研 pi / OpenCode / Codex / Claude Code 后定稿):模型只需被告知有哪些 server(系统提示词段 + 变化提醒),工具名与签名在脚本里现查(`describeNamespace`/`describeTool`/`searchTools`);一段脚本内的多次调用只有一次模型往返,大结果在脚本里过滤后才进上下文。放弃的方案:ToolSearch(名字进 reminder、`tool_search` 提升 schema)——多一次「先搜索」往返,大结果整份进上下文。保留 `exposure: direct` 作为按 server 的直连逃生口。
- **脚本引擎选 goja**(纯 Go,无 cgo):实测 async/await、Promise 桥接、并发调用、`Interrupt` 超时都通;代价是二进制约 +11.5 MB、没有堆内存上限(用超时、64 次调用上限、输出截断兜底)与新语法覆盖不如 QuickJS。否决 buke/quickjs-go(自述 not ready for production、需 C 工具链)。
- **MCP 客户端用官方 go-sdk v1.8.0,双代兼容**:2026-07-28 新版取消了 initialize 握手与 Mcp-Session-Id(每请求 `_meta` 自报版本,`server/discover` 可选),SDK 的 `Connect` 先 discover 再回退 initialize,旧版服务端在弃用期内仍兼容;eicode 不自己写 JSON-RPC。
- **MCP 工具的权限基线**:default/strict 一律询问(服务端自报的 readOnlyHint 不可信,只用于 plan 档分类放行);`auto_approve` 是配置里按 server 的显式放行,排在显式 deny/ask 规则之后;`codemode` 是通道工具不单独询问,内部每次调用逐次判定;规则支持 `mcp__<server>__*` 工具名通配。
- **启动过程永不弹浏览器**:SDK 传输层遇 401 会调用 OAuth 的 Authorize,eicode 包装成只在 `/mcp login` 发起的那次连接放行,其余归为「需要登录」。
- **项目级 mcp.yaml 复用权限的信任门槛**:`command` 就是任意代码,只该由显式 `/trust` 或重启(已信任)触发;「始终允许」审批虽然也落信任标记,但不顺带加载它。
- **两层上下文管理与压缩**(2026-11,调研 pi / OpenCode / Claude Code / ZCode 后定稿):先做 L1(工具结果落盘短预览 + 单消息 100KB 合计预算)与 L2(9 段结构化 LLM 摘要 + 边界提示 + 最多 5 个成功读取的历史文件快照 + 保留 10k/5 条近期原文),暂不引入 L1.5 Microcompact 以保前缀缓存稳定;触发水位采用固定预留 `contextWindow - min(maxOutput, 32k) - 20k`(未知模型默认 200k/32k),避免固定百分比在 1M 大窗口下浪费上下文;独立检查点的坐标与容错由 `eicode-store` 定义，TUI 保留完整转录。
- **L1 采用决策冻结而非历史改写**:按可回放序列中的消息与块下标冻结决定,重复 `tool_use_id` 不共用决策。替换预览(含写盘失败时的截断)和不替换决策均可冻结,以可选 `l1_decisions` 随 `turn` 追加,恢复后不因压缩移位或磁盘状态变化而重新决定。旧轮次没有该字段时照常读取,没有已保存决策的位置按当前规则首次判定。
- **手写指令与记忆索引独立于系统提示词与转录**。`Request.Prefix` 保持内置指令的字节稳定，并允许打开会话时刷新工作树指令和记忆索引，存储与压缩共享同一历史坐标。
- **项目以 Git 工作树为单位**。同一工作树的子目录共用项目配置与项目级上下文。会话归属以实际工作树验证；外部手工创建的独立 worktree 分别信任，而由 EiCode 在主仓库 `.eicode/worktrees/` 内托管并从主仓库会话切入的 Worktree 继承主仓库信任锚点（`ProjectDir(mainKey)/trusted`），同时会话归档与项目级自动记忆锚定主仓库不变。
- **自动记忆:type 独自决定作用域,长期 feedback 可跨项目**:用户要求「纠正反馈跟人走」,故 `user`/`feedback` 存用户级、`project`/`reference` 存项目级,不做「项目专属 feedback」的额外作用域——改为要求正文保留适用条件,避免把仓库约定误当通用规则。项目记忆放进仓库 `<工作树根>/.eicode/memory/`(用户选择,可团队共享),EiCode 不改 `.gitignore`、不提交。索引而非正文注入(200 行/25 KiB),正文经只读 `memory` 工具按需读取。去重交给模型，程序负责字段校验、作用域路由与并发提交校验（见 `eicode-memory`）。
- **斜杠命令统一注册,未知命令也发给模型**(2026-11,用户定稿):所有 `/` 输入经 `internal/command` 一份注册表解析与分发,帮助、Tab 补全与状态栏提示由它派生,避免硬编码列表与分发脱节(旧实现里 `/skip` 就没进提示)。未注册名称与参数语法错误先在界面提示再**原样**作为用户消息发送——拼错的命令不丢输入,用户也能聊 `/plan` 这个词;`//` 转义把开头的绝对路径或同名正文交给模型。Tab 只在命令名末尾触发,多候选时 Enter 只填入不提交,防止切档/信任/退出被一次回车误触。`/compact [说明]` 的说明只附进本次摘要请求:压缩是有损的一次性动作,说明是「这次重点看什么」而非长期指令,不进历史也不影响自动压缩。
- **容错续聊保留会话 ID**。对话继续追加在原归档，独占写入下记录恢复边界和新的可回放序列坐标。TUI 可以查看原本的转录，模型只接收安全的投影，meta sidecar 继续提供列表展示字段。
- **Hook 规则引擎只收紧、fail-open、Codex 式投递**(2026-12,调研 Claude Code / Codex / Gemini CLI / pi 后定稿):hook 只能拒绝、不能放行或解除审批(Gemini 的 `decision: ask` 能改写策略判定,否决),拒绝排在 perm 硬拒绝之后、审批之前;拒绝原因取规则里的静态 `reason`(Claude Code 的退出码 2 + stdout 动态原因否决,脚本偶然退出 2 就误拒);hook 失败一律放行并提示(Claude Code 的 `onFailure: block` 否决:hook 的 bug 不该挡住工具,提示让用户知道策略没生效);`command` 动作可标 `inject: true`,stdout 与 `inject` 文本都在下一个安全点(当前请求及其工具批次之后)以 system-reminder 注入并持久化(Codex 式;Claude Code 的 fire-and-forget 与 asyncRewake 否决);异步同样受超时约束、每会话 8 个并发、退出最多等 1 秒(pi 移除超时的做法否决);`once` 不允许用在拦截事件上(跑一次后策略失效);条件用带括号的表达式(`&&` 优先于 `||`,推翻最初「all/any 二选一不混用」的想法);模型可控文本进模板时强制单引号转义并拒绝占位符紧邻引号(否则 `'{{x}}'` 的开引号会抵消转义)。
- **Git Worktree 仓库内零污染托管与无 `os.Chdir` 切换**(2026-12,用户定稿):托管目录落在 `<main_repo>/.eicode/worktrees/<name>` 并通过 `.git/info/exclude` 忽略(绝不改 `.gitignore`),元数据与 `flock` 锁外置在 `.meta/` 下保证新建 Worktree `git status` 天然干净;禁止嵌套与非 Git 拷贝模拟;所有目录绑定组件(`tool`/`perm`/`hook`/`contextSource`/`agent`)通过显式 `SetCwd`/`Rebind` 切换而非 `os.Chdir`;会话 JSONL 挂在主仓库通过 append-only `type:"worktree"` 记录驱动 `--resume`/`/resume` 恢复;显式 `/worktree exit` 与模型 `exit_worktree(action="remove")` 遇未提交改动或新提交时强制经 TUI 单键确认,而 `exit_worktree(action="keep")` 直接保留目录与分支并切回主仓库;`/exit` 干净自动删、有改动静默保留;启动惰性清理须同时满足超时、无锁、干净、无新提交四条件(见 `eicode-worktree`)。
