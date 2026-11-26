---
id: eicode-agent
parent: eicode-arch
type: module-design
title: Agent 循环
status: active
depends-on: [eicode-prompts]
---

# Agent 循环(internal/agent)

ReAct 循环与工具执行调度;对 TUI 只暴露事件 channel,不暴露 Provider。

## 边界

- 拥有：Run 循环（档位、轮数预算、终止语义）、工具分批调度与权限判定接入（`eicode-perm` 引擎:拒绝回灌/询问挂起/放行执行）、审批询问与应答路由、复合工具内部嵌套调用的判定/审批/执行与记录、对 TUI 的事件契约、系统提示词（稳定模块 + 会话级 MCP server 段）与运行时补充消息的注入（Plan 节奏、git 变更探测与补发、MCP server 变化、触顶收尾）。
- 依赖：llm(Provider/消息类型/结束信号)、tool(Registry 与 NestedCaller)、logx、`eicode-prompts`(内置模型文案)、`eicode-envsnap`(环境采集与 git 探测)。不依赖 mcp/codemode:MCP server 摘要经 `MCPSource`、嵌套调用的执行入口经 `ToolExecutor` 由 cmd 注入。
- 不做：权限判定语义(在 perm 引擎)、子 agent 委派、上下文压缩、MCP 连接与脚本执行(在 mcp/codemode)。

## 循环语义

- `Run(ctx, history, RunOpts{Mode(perm 档位,缺省 default), MaxModelCalls, PlanTurns, CacheKey, GitWatch})` 开始时固定档位与预算(默认 100,配置 `max_model_calls`);一轮 = 一次 LLM 请求及其工具结果回灌。PlanTurns 为 Plan 模式内(含本轮)的用户轮次(1 起);CacheKey 为会话 id,随每个请求发送;GitWatch 开启 git 变更探测。
- **停止判定**：完整响应没有工具调用则正常完成。显式结束与工具调用同时出现，或 `eicode-llm` 判定流截断，均报协议错误：不执行该批工具，也不把异常响应放入续聊历史。预算内最后一次请求不带工具并附收尾指令；若仍返回调用，只保留正文，不执行或保存这些调用，也不再请求。正常提前结束不追加总结轮。
- **取消/截止**：传播到模型流与正在运行的工具；停止派发新批次，等待运行中的工具返回可确认结果后发终止事件。未启动的调用补「未启动」错误结果；工具中断的实时事件和历史结果均不标为成功。已进入文件写等系统调用的操作可能完成，不回滚。未完成的模型流只保存已收到的正文作为普通助手消息，不保存部分思考或工具参数。
- **系统指令与补充消息**(分层不变式,见架构「提示词分层与缓存拓扑」):`Request.System` = `prompts.System()`(与模式、轮次、环境无关的稳定模块)+ 会话级 `<mcp_servers>` 段——首个请求前按当时已就绪的 codemode server 生成一次,会话内恒定,`NewSession()`(TUI 的 `/new`)后重建;都不写入持久化历史。其余会话级差异经 `<system-reminder>` 补充消息注入,user 角色带 Origin=reminder,**持久入历史**(追加式,不破坏前缀缓存):
  - 轮首注入(紧随本轮用户输入):Plan 节奏提醒(第 1 轮完整,此后每第 5 轮即 6/11…重复完整,其余精简,按 PlanTurns);git 变更补发(探测当前状态对比 Agent 上次已知基线,首次探测/`SetGitBaseline` 只建基线;变化才注入,并更新基线);MCP server 变化(对比已告知的 server→简介:新增、简介补全、移除,只告知变化的 server,系统提示词段不动)。
  - 触顶收尾:预算内末次请求且曾用工具时,历史末尾注入收尾补充消息且不带工具(不再拼入 System;从未用工具或预算为 1 的首次请求不附)。
  - 环境快照(envsnap 生成,Origin=env)由 cmd 层在会话缺快照时写入历史首条,agent 原样携带不改动。

## 嵌套调用

复合工具(如 `eicode-codemode`)执行期间经 ctx 里的 `tool.NestedCaller` 调用其它工具:runner 把调用器放进工具执行的 ctx,每次嵌套调用与直接调用走同一条判定链——deny 回灌、ask 挂起等审批(审批卡与直接调用相同,外层工具行保持运行中)、allow 执行——最后交给 cmd 注入的 `ToolExecutor`。没有执行入口时调用以「不可用」失败。每次调用的名字、参数、结果、判定证据与耗时记入 `ToolResult.Calls`(随 `ToolEnd` 事件给 TUI、随会话落盘);`codemode` 的脚本源码随 `ToolEnd.ToolScript` 交付。`summarizeToolArgs` 对 codemode 用脚本首行作参数摘要。

## 调度

同一助手消息内的 ToolUse 按模型给出的次序分批:连续 `CanParallel=true` 的调用并发成批,不可并行的调用独占一批;上一批完成后才开始下一批(`R R W W R R W` → 两读并发 → 写 → 写 → 两读并发 → 写)。无论完成顺序,结果一律按原 tool_use 顺序回灌(anthropic 顺序要求)。

## 事件契约(对 TUI)

八种:User(轮首用户消息,供非 TUI 消费者;TUI 已自行渲染,不重复)、ThinkingDelta/TextDelta(透传)、ToolStart/ToolEnd(带 ToolID:并行时各行独立更新;Start 带原始参数及摘要,End 带多行结果、结果摘要、是否错误、耗时及**权限证据 ruleId/原因**;End 另带 `ToolScript`(codemode 脚本)、`ToolCalls`(嵌套调用记录,含每次带回的图片数)、`Spill`(超限结果的落盘路径)与 `ToolImages`(工具结果里的图片,随 ToolResult.Images 进模型))、ApprovalAsk/ApprovalDone(权限询问:agent 挂起该工具等应答;Done 带 once/always/reject/cancel/save_failed)、TurnDone(唯一终止事件:最终消息 + `Turn` 本轮新增消息切片 + 完整 History + 整轮累计 Usage + 终止原因 End,请求/协议错误附 Err)。channel 必关;消费者须消费到关闭,失联时事件被丢弃以避免 goroutine 泄漏。

成功的 `edit` 差异随 `ToolEnd` 交给 TUI，并随对应的 `ToolResult` 保留以便回看。它与回灌给模型的结果文字分开，协议约束见 `eicode-llm`。

## 不变式

- 终止原因区分:正常完成 / 触顶 / 取消 / 截止 / 请求错误 / 协议错误;无论原因 channel 均关闭,取消轮照常产出可落盘的 Turn。
- 工具执行错误(含未知工具、权限拒绝、审批拒绝)是 tool_result 回灌,不是终止;只有请求/协议级错误才终止整轮。权限询问(Ask)挂起该工具(select 应答/ctx 取消,取消=rejection.cancel),同批其余照常;拒绝级联同轮其余挂起询问;不支持的应答不消耗待审批请求。选择「始终允许」后,仅在写入本地规则、重新加载且当前调用重新判定为放行时才报告成功并执行;未生效时提示失败,重新等待本次允许或拒绝,若重新判定已拒绝则直接回灌错误。引擎缺失(测试装配)时直接执行。工具声明不随模式裁剪(字节级一致),Plan 限制由执行层强制——拒绝回灌即模式反馈。
- Usage 按 LLM 请求轮次累计后随 TurnDone 交付(含 CacheWriteTokens);Turn 切片从本轮用户输入起算(含注入的补充消息,随 Turn 落盘)。

## 测试

- 脚本化 provider 覆盖确定性契约:注入节奏(第 1/6 轮完整、其余精简)、收尾改走补充消息、git 基线对比与补发、CacheKey 透传、edit 多重匹配的错误回灌与自纠、env 快照原样携带。
- **真实模型场景** `live_eval_test.go` 默认跳过,`EICODE_LIVE=1` 开启(读 `~/.eicode/config.yaml` 或 `EICODE_CONFIG`):验证先读后改、多重匹配的行为选择。会计费,不进常规 `go test`。
- 行为与缓存的完整验收场景见 `docs/prompt-eval-scenarios.md`。
