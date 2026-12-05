---
id: eicode-agent
parent: eicode-arch
type: module-design
title: Agent 循环
status: active
depends-on: [eicode-prompts, eicode-skill, eicode-subagent, eicode-worktree]
---

# Agent 循环(internal/agent)

ReAct 循环与工具执行调度;对 TUI 只暴露事件 channel,不暴露 Provider。

## 边界

- 拥有：Run 循环（档位、轮数预算、终止语义）、工具分批调度与权限判定接入（`eicode-perm` 引擎:拒绝回灌/询问挂起/放行执行）、审批询问与应答路由、复合工具内部嵌套调用的判定/审批/执行与记录、对 TUI 的事件契约、系统提示词（稳定模块 + 会话级 MCP server 段）与运行时补充消息的注入（Plan 节奏、git 变更探测与补发、MCP server 变化、触顶收尾）、会话级上下文来源（`ContextSource`,每请求前现取 → `Request.Prefix`）、每次请求前调用 `eicode-compact` 执行两层压缩流水线（**L1 只生成请求视图；L2 只压缩模型上下文，完整会话保留原始消息**）、API 上下文超限时的响应式紧急压缩重试、手动压缩入口（`Agent.Compact(ctx, history, focus, prefix…)`，`focus` 为 `/compact` 后的可选压缩说明，空则走默认摘要；说明只透传给本次摘要请求，不创建用户轮、不写入历史）、`eicode-hook` 的接入（引擎由 agent 持有：pre_tool_use 在权限硬拒绝之后、审批之前运行并可拒绝；post_tool_use、用户轮起止、每次请求前后、压缩完成的触发；注入投递队列在请求边界排空）。
- 依赖：llm(Provider/消息类型/结束信号)、tool(Registry 与 NestedCaller)、compact(两层压缩与熔断)、hook(规则引擎)、logx、`eicode-prompts`(内置模型文案)、`eicode-envsnap`(环境采集与 git 探测)。不依赖 mcp/codemode:MCP server 摘要经 `MCPSource`、嵌套调用的执行入口经 `ToolExecutor` 由 cmd 注入。
- 不做：权限判定语义(在 perm 引擎)、hook 规则的解析/求值/执行(在 `eicode-hook`)、任务调度与归档（在 `eicode-subagent`）、压缩算法与摘要策略细节(在 `eicode-compact`)、MCP 连接与脚本执行(在 mcp/codemode)。

## 上下文压缩接入

- store 保留完整转录。runner 从 `ModelHistory()` 继续，通过 `RunOpts.RawOffset` 将模型后缀映射到可回放序列的下标。`SyntheticPrefix` 标记 `<env>` 和替换消息的长度，L2 跳过已替换前缀。容错回放与坐标校验由 `eicode-store` 负责。
- **L1 冻结决策**：只有每次请求的 `view` 应用 L1 工具结果短预览，`Turn` 和 `hist` 不受 L1 改写。决策按结果在可回放序列中的消息与块下标标识，不随上下文压缩而移位。TUI 把待保存的决策快照随 `turn` 的可选 `l1_decisions` 字段保存，并在 `AppendTurn` 成功返回后才确认该批。续聊首个请求前加载已保存的决策，新会话清空旧决策。旧记录缺少该字段时照常回放，未冻结的结果按当前规则首次判定。
- **触发**：每次模型请求前执行 L1 → 估算（上次真实 `InputTokens` + 新增消息本地估算）→ 达阈值则 L2 自动压缩；API 报上下文超限错误时紧急压缩一次并重试同一请求（单次请求最多重试一次）；熔断后不再自动触发。
- **事件**：`EventCompactPending`（即将紧急压缩）、`EventCompact`（自动/超限压缩成功，`compact.Result` 携带替换消息与可回放序列的绝对 `KeptFrom`）、`EventCompactDone`（手动 `/compact` 的终止事件；成功时 `KeptFrom` 仍是模型视图下标，TUI 先映射到可回放序列下标）。上层画压缩分割线，并把检查点保存为独立 `compact` 记录。轮中压缩移出模型上下文的本轮消息仍计入 `TurnDone.Turn`。

## 循环语义

- `Run(ctx, history, RunOpts{Mode(perm 档位,缺省 default), MaxModelCalls, PlanTurns, CacheKey, GitWatch})` 开始时固定档位与预算(默认 100,配置 `max_model_calls`);一轮 = 一次 LLM 请求及其工具结果回灌。PlanTurns 为 Plan 模式内(含本轮)的用户轮次(1 起);CacheKey 为会话 id,随每个请求发送;GitWatch 开启 git 变更探测。
- **停止判定**：完整响应没有工具调用则正常完成。显式结束与工具调用同时出现，或 `eicode-llm` 判定流截断，均报协议错误：不执行该批工具，也不把异常响应放入续聊历史。预算内最后一次请求不带工具并附收尾指令；若仍返回调用，只保留正文，不执行或保存这些调用，也不再请求。正常提前结束不追加总结轮。
- **取消/截止**：传播到模型流与正在运行的工具；停止派发新批次，等待运行中的工具返回可确认结果后发终止事件。未启动的调用补「未启动」错误结果；工具中断的实时事件和历史结果均不标为成功。已进入文件写等系统调用的操作可能完成，不回滚。未完成的模型流只保存已收到的正文作为普通助手消息，不保存部分思考或工具参数。
- **系统指令与补充消息**(分层不变式,见架构「提示词分层与缓存拓扑」):`Request.System` = `prompts.System()`(与模式、轮次、环境无关的稳定模块)+ 会话级 `<mcp_servers>` 段——首个请求前按当时已就绪的 codemode server 生成一次,会话内恒定,`NewSession()`(TUI 的 `/new`)后重建;都不写入持久化历史。其余会话级差异经 `<system-reminder>` 补充消息注入,user 角色带 Origin=reminder,**持久入历史**(追加式,不破坏前缀缓存):
  - 轮首注入(紧随本轮用户输入):Plan 节奏提醒(第 1 轮完整,此后每第 5 轮即 6/11…重复完整,其余精简,按 PlanTurns);Git 状态补发;MCP server 变化(对比已告知的 server→简介:新增、简介补全、移除,只告知变化的 server,系统提示词段不动)。
  - 触顶收尾:预算内末次请求且曾用工具时,历史末尾注入收尾补充消息且不带工具(不再拼入 System;从未用工具或预算为 1 的首次请求不附)。
  - Git 以模型历史中最后出现的 Git 状态补充或环境快照为比较基线，包括追加在旧轮次之后的快照；恢复会话不重排历史。探测失败不补发也不更新基线。状态未知、补充无法解析或基线可能已被压缩替换时，下次有效探测补报当前状态；已有可用基线且状态相同则不重复。没有环境历史的独立调用沿用内存基线。`Origin=env` 消息由 `eicode-envsnap` 采集，Agent 不改写。
- cmd 的 `ContextSource` 在普通请求与超限重试前提供 `Request.Prefix`，适配器将其放在 `<env>` 之后。内容为 `eicode-instructions`、`eicode-memory` 管理的会话快照，独立于 `Turn`、L1、L2 和持久化。打开或切换会话时刷新快照，信任与记忆开关控制后续请求可见的内容。

## Skill 执行范围

- Agent 从注入的 `skill.Catalog` 构建发现列表；激活时重新读取，成功后固定正文与私有工具快照。每个主模型请求及其紧急重试以 `Request.Prefix` 携带发现与激活内容；正文不写入工具结果、历史或压缩摘要输入。停用、清空、会话切换与 cwd 变更清除对应的激活状态。
- `RunOpts.Skill` 在首次请求前建立根范围；直接模型工具 `load_skill` 独占批次，可建立根或嵌套范围。`finish` 只弹出最内层嵌套范围，不停用固定的指令；根到轮次终止才结束。顶部范围选择 `Request.Model`；未声明模型时使用 Provider 的默认模型。省略白名单则继承，显式列表决定本范围可用的名字；嵌套显式扩权逐次确认列出的新增名字，不写入权限配置。
- 声明与执行共同应用范围验证，包括嵌套的 MCP 调用；普通轮维持原有工具集合与权限规则，另提供已激活的私有工具与加载工具。仅当前内置 `commit` 范围可直接使用 `skill_commit`，具体提交经工具内一次性确认。包脚本首次执行前确认路径、源码与 schema 的进程内摘要，运行已批准的快照；脚本中的本地与远程调用仍经过范围、权限及 hook，不能嵌套调用脚本、加载器、提交或通道工具。

## 子 Agent 执行

- 主 Agent 用单一 `subagent` 工具按角色运行，或省略角色以父模型请求为基线启动后台 Fork。子任务不能再委派，也不能切换主会话的 Worktree。自动接收完成通知的续跑不能再委派。Fork 尽量复用父模型请求的前缀与模型；工具过滤、审批与工作树边界优先，不保证命中缓存。
- 子实例有自己的工具库、历史、权限沙箱及 Hook 运行状态。角色只可按清单并经用户确认临时扩大前台子任务的工具集。后台遇到单次审批要求直接拒绝。目录工具与嵌套请求适用相同的限制。
- `mode: fork` Skill 用该 Skill 的正文和任务创建子实例。默认不继承父历史；摘要或最近消息由定义显式选择。内置 `/review` 只开放读、搜索和有界的 Git 差异工具。前台结果回原调用，后台结果通过任务管理器通知；完整记录独立归档。

## Hook 接入

- 引擎由 agent 持有(`eicode-hook`),agent 负责循环内的七个触发点:`user_prompt_submit`(Run 开始,紧随用户输入)、`stop`(TurnDone 前,带终止原因)、`pre_model_request`(Request 组装完毕、调用 Provider 之前;`request_kind` 区分 normal/final/retry,触顶收尾与超限重试也触发)、`post_model_request`(Done 之后、派发工具之前)、`pre_tool_use`/`post_tool_use`、`post_compact`(压缩成功后)。`app_start`/`app_exit` 由 cmd 触发,`session_start` 由 TUI 经回调交给 cmd。
- **工具派发顺序**:perm.Evaluate → Deny 直接回灌(不触发 hook)→ `hook.Fire(pre_tool_use)` → 有 reject 则以 `hook.<id>` 作为 ruleId、拼接原因回灌错误结果,不弹审批 → 否则按 perm 判定(Ask 挂起、Allow 执行)。嵌套调用走同一路径,上下文带 `nested` 与 `parent_tool`。hook 超时或失败按放行处理(fail-open),运行记录随事件流交付。
- **注入投递**:hook Outcome 里的 reminder 进入投递队列,只在请求边界排空——工具结果追加完毕之后、下一次 `Provider.Stream` 之前——以 `<system-reminder>` user 消息(Origin=reminder)追加并随 Turn 落盘;`post_model_request` 的注入不会插在助手消息与 tool_result 之间。`stop`、`post_compact` 的注入排在下一轮轮首;首轮请求前等待在途的 `app_start`/`session_start` hook(最多到各自超时)。
- **运行记录**:每次 hook 运行以 `EventHook`(规则 id、事件、动作类型、耗时、ok/failed/denied、stdout/stderr 摘要)随事件流交付,TUI 画一行;拒绝证据经 `perm_rule`/`perm_reason` 随 ToolResult 落盘。ctx 取消时在途的同步 hook 一起取消,按失败处理。
- `stop` 在 TurnDone 之前以 35 秒上限同步跑(各动作仍受各自超时约束);被 hook 拒绝的调用也触发 `post_tool_use`,perm 硬拒绝的不触发;手动 `/compact` 成功后的 `post_compact` 没有轮次上下文,会话 id 与 token 字段为空。

## 嵌套调用

复合工具(如 `eicode-codemode`)执行期间经 ctx 里的 `tool.NestedCaller` 调用其它工具:runner 把调用器放进工具执行的 ctx,每次嵌套调用与直接调用走同一条判定链——deny 回灌、ask 挂起等审批(审批卡与直接调用相同,外层工具行保持运行中)、allow 执行——最后交给 cmd 注入的 `ToolExecutor`。没有执行入口时调用以「不可用」失败。每次调用的名字、参数、结果、判定证据与耗时记入 `ToolResult.Calls`(随 `ToolEnd` 事件给 TUI、随会话落盘);`codemode` 的脚本源码随 `ToolEnd.ToolScript` 交付。`summarizeToolArgs` 对 codemode 用脚本首行作参数摘要。

## 调度

同一助手消息内的 ToolUse 按模型给出的次序分批:连续 `CanParallel=true` 的调用并发成批,不可并行的调用独占一批;上一批完成后才开始下一批(`R R W W R R W` → 两读并发 → 写 → 写 → 两读并发 → 写)。无论完成顺序,结果一律按原 tool_use 顺序回灌(anthropic 顺序要求)。

## 事件契约(对 TUI)

十二种:User(轮首用户消息,供非 TUI 消费者;TUI 已自行渲染,不重复)、ThinkingDelta/TextDelta(透传)、ToolStart/ToolEnd(带 ToolID:并行时各行独立更新;Start 带原始参数及摘要,End 带多行结果、结果摘要、是否错误、耗时及**权限证据 ruleId/原因**;End 另带 `ToolScript`(codemode 脚本)、`ToolCalls`(嵌套调用记录,含每次带回的图片数)、`Spill`(超限结果的落盘路径)与 `ToolImages`(工具结果里的图片,随 ToolResult.Images 进模型))、ApprovalAsk/ApprovalDone(权限询问:agent 挂起该工具等应答;Done 带 once/always/reject/cancel/save_failed)、CompactPending(API 报上下文超限、即将紧急压缩的状态提示)、Compact(一次压缩完成:自动/响应式,随本轮事件流交付,带 Trigger/Summary/Messages/Dropped/KeptFrom,上层持久化并画分割线)、CompactDone(手动 `/compact` 的终止事件)、Hook(一次 hook 运行:规则 id、事件、动作类型、耗时、状态 ok/failed/denied 与输出摘要,供转录区画一行)、TurnDone(唯一终止事件:最终消息 + `Turn` 本轮新增消息切片 + 有效模型 History + 整轮累计 Usage + 终止原因 End,请求/协议错误附 Err)。channel 必关;消费者须消费到关闭,失联时事件被丢弃以避免 goroutine 泄漏。

`TurnDone.Turn` 是本轮完整原始消息，可追加到会话；`TurnDone.History` 是 L2 投影后的有效模型上下文，不能替代持久历史。两者均不含 L1 才生成的短预览。

成功的 `edit` 差异随 `ToolEnd` 交给 TUI，并随对应的 `ToolResult` 保留以便回看。它与回灌给模型的结果文字分开，协议约束见 `eicode-llm`。

## 不变式

- 终止原因区分:正常完成 / 触顶 / 取消 / 截止 / 请求错误 / 协议错误;无论原因 channel 均关闭,取消轮照常产出可落盘的 Turn。
- 工具执行错误(含未知工具、权限拒绝、审批拒绝)是 tool_result 回灌,不是终止;只有请求/协议级错误才终止整轮。权限询问(Ask)挂起该工具(select 应答/ctx 取消,取消=rejection.cancel),同批其余照常;拒绝级联同轮其余挂起询问;不支持的应答不消耗待审批请求。选择「始终允许」后,仅在写入本地规则、重新加载且当前调用重新判定为放行时才报告成功并执行;未生效时提示失败,重新等待本次允许或拒绝,若重新判定已拒绝则直接回灌错误。引擎缺失(测试装配)时直接执行。工具声明不随模式裁剪(字节级一致),Plan 限制由执行层强制——拒绝回灌即模式反馈。
- Usage 按 LLM 请求轮次累计后随 TurnDone 交付(含 CacheWriteTokens);Turn 切片从本轮用户输入起算(含注入的补充消息,随 Turn 落盘)。

## 测试

- 脚本化 provider 覆盖确定性契约:注入节奏(第 1/6 轮完整、其余精简)、收尾改走补充消息、git 基线对比与补发、CacheKey 透传、edit 多重匹配的错误回灌与自纠、env 快照原样携带。
- **真实模型场景** `live_eval_test.go` 默认跳过,`EICODE_LIVE=1` 开启(读 `~/.eicode/config.yaml` 或 `EICODE_CONFIG`):验证先读后改、多重匹配的行为选择。会计费,不进常规 `go test`。
- 行为与缓存的完整验收场景见 `docs/prompt-eval-scenarios.md`。
