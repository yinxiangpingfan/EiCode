---
id: eicode-prompts
type: module-design
status: active
title: 内置提示词
parent: eicode-arch
---

## 职责

`internal/prompts` 是内置模型文案的唯一维护入口：稳定系统提示词（按模块优先级拼接）、工具说明与参数说明、运行时补充消息文案（Plan 节奏提醒、git 变更、触顶收尾）、会话级上下文文案（AGENTS.md 指令块、记忆索引块）、自动记忆提取与会话摘要提示词、环境快照的 `<env>` 文本模板、工具结果中内置的错误、状态及恢复提示。文案随二进制编译，没有运行时加载或覆盖。

## 稳定系统提示词

- 六模块按优先级升序拼接：身份(100) → 行为(200) → 工具使用(300) → 代码规范(400) → 安全边界(500) → 输出风格(600)；间隔 100，新模块按优先级表插位，`System()` 输出字节级恒定。
- **与模式无关**：Plan/Build 差异不进系统提示词（走运行时补充消息），这是前缀缓存「可缓存通道」的核心不变式。
- **双重强化**：专用工具优先于 bash、先读后改、edit 唯一匹配自纠等关键规则同时写在「行为/工具使用」模块与对应工具 description 里，覆盖模型默认偏好（参照 Claude Code 泄露版 / opencode / pi 的先例；文案英文，与工具描述一致）。

## 运行时补充消息（system-reminder）

- `Reminder(text)` 统一包裹：`<system-reminder>` 标签 + 固定抬头（声明非用户输入、不直接回复）。
- 注入时机与持久化归 `eicode-agent`；本包只维护文案：Plan 完整/精简指令（节奏见 agent SPEC）、git 变更补发文本、触顶收尾指令、上下文压缩边界提示（提醒如需文件细节请先 `read` 重新读取，勿凭摘要脑补）。

## 会话级上下文（Request.Prefix）

- `ContextInstructions(body)` 包裹展开后的 `AGENTS.md` 指令正文：抬头声明来源、优先级（项目级覆盖用户级；用户当前请求最高）与边界（不授予工具权限）；正文由 `eicode-instructions` 渲染，含 `<instructions_problems>`（被拒引用）与 `<instructions_truncated>`（预算截断）。
- `ContextMemoryIndex(project, user, omitted)` 包裹两个作用域的 `MEMORY.md` 索引：抬头声明它是背景参考而非指令、不覆盖指令与用户请求、按需读取条目正文；`ContextMemoryOmitted(n)` 是索引超预算的省略提示。索引内容由 `eicode-memory` 生成。

## 自动记忆提取提示词

- `MemoryExtractSystem` / `MemoryExtractUser(notesList, conversation, trusted)`：一次独立、无工具的请求，模型只输出 JSON 变更数组；四类 type 独自决定作用域，`feedback` 可跨项目但须保留适用条件，未信任项目不发 project/reference 变更，没值得记的就返回 `[]`，禁止存凭证/日志/大段代码。

## 会话摘要提示词

- `SessionSummarySystem` / `SessionSummaryUser(text)`：为会话列表生成短标题与一段语义摘要，固定「Title: … + 空行 + 摘要」形状；`ParseSessionSummary` 容忍围栏与无前缀（首行当标题，否则全文当摘要）。只发过滤凭证后的有界正文。

## 上下文压缩提示词

- 维护 `eicode-compact` 使用的摘要 Prompt：首尾两次明确禁止调用工具、要求先输出 `<analysis>` 草稿再输出 9 段固定结构的 `<summary>`（含第 6 段「全部用户消息」原文保留指令），以及单条/单消息超限落盘的短预览提示文案。`CompactUserPrompt(transcript, focus)` 在九段结构之后、转录之前插入可选的 `<focus>` 块(手动 `/compact <说明>`):要求在九段内对与说明相关的部分给更多细节,不得编造转录里没有的内容,第 6 段仍逐条原文;空说明不产生该块,请求与无参字节一致。`CompactUserPrompt(transcript, focus)` 在九段结构之后、转录之前插入可选的 `<focus>` 块（手动 `/compact <说明>`）：要求在九段内对与说明相关的部分给更多细节，不得编造转录里没有的内容，第 6 段仍逐条原文；空说明不产生该块，请求与无参字节一致。

## MCP 与 codemode

- `codemode` 工具描述:怎么写脚本、怎么在脚本里发现工具、输出与失败语义、限制;字节级稳定,不含任何工具名单。
- 系统提示词末尾的 `<mcp_servers>` 段只列 server(命名空间 + 一句话简介),工具名由模型在脚本里现查;server 新增/移除的补充消息只告知变化的 server。
- 脚本结果(`Script completed/failed`、耗时、输出、`Script error:`)、参数预检说明、嵌套调用被拒的文案都由本包维护。

## 环境快照

- `EnvBlock(...)` 渲染 `<env>` 块（cwd、git 分支/HEAD/脏状态、平台、日期），字段数据由 `internal/envsnap` 采集——本包只渲染不探测。

## 边界

该包只保存文案与纯函数，不依赖其他业务模块（envsnap 依赖本包，方向不可倒置）。Agent 决定指令的选择、组合与注入时机；工具层负责参数 schema 的结构、校验、权限和执行。提供给模型的说明不构成执行权限。用户输入、模型输出、文件或命令的原始结果，以及仅用于界面或日志的文案，不属于内置提示词。
