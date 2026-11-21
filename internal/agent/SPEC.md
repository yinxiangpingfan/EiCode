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

- 拥有:Run 循环(模式、轮数预算、终止语义)、工具分批调度、对 TUI 的事件契约、系统指令的选择与组合。
- 依赖:llm(Provider/消息类型/结束信号)、tool(Registry,含 Mode 权限)、logx、`eicode-prompts`(内置模型文案)。
- 不做:逐次审批(权限日程)、子 agent 委派、复杂 prompt 组装、上下文压缩。

## 循环语义

- `Run(ctx, history, RunOpts{Mode, MaxModelCalls})` 开始时固定模式与预算(默认 100,配置 `max_model_calls`);一轮 = 一次 LLM 请求及其工具结果回灌。
- **停止判定**：完整响应没有工具调用则正常完成。显式结束与工具调用同时出现，或 `eicode-llm` 判定流截断，均报协议错误：不执行该批工具，也不把异常响应放入续聊历史。预算内最后一次请求不带工具并附收尾指令；若仍返回调用，只保留正文，不执行或保存这些调用，也不再请求。正常提前结束不追加总结轮。
- **取消/截止**：传播到模型流与正在运行的工具；停止派发新批次，等待运行中的工具返回可确认结果后发终止事件。未启动的调用补「未启动」错误结果；工具中断的实时事件和历史结果均不标为成功。已进入文件写等系统调用的操作可能完成，不回滚。未完成的模型流只保存已收到的正文作为普通助手消息，不保存部分思考或工具参数。
- **系统指令**：按模式选择内置指令，必要时追加收尾指令，经 `Request.System` 传递，不写入持久化历史。

## 调度

同一助手消息内的 ToolUse 按模型给出的次序分批:连续 `CanParallel=true` 的调用并发成批,不可并行的调用独占一批;上一批完成后才开始下一批(`R R W W R R W` → 两读并发 → 写 → 写 → 两读并发 → 写)。无论完成顺序,结果一律按原 tool_use 顺序回灌(anthropic 顺序要求)。

## 事件契约(对 TUI)

六种:User(轮首用户消息,供非 TUI 消费者;TUI 已自行渲染,不重复)、ThinkingDelta/TextDelta(透传)、ToolStart/ToolEnd(带 ToolID:并行时各行独立更新;Start 带原始参数及摘要,End 带多行结果、结果摘要、是否错误及耗时)、TurnDone(唯一终止事件:最终消息 + `Turn` 本轮新增消息切片 + 完整 History + 整轮累计 Usage + 终止原因 End,请求/协议错误附 Err)。channel 必关;消费者须消费到关闭,失联时事件被丢弃以避免 goroutine 泄漏。

成功的 `edit` 差异随 `ToolEnd` 交给 TUI，并随对应的 `ToolResult` 保留以便回看。它与回灌给模型的结果文字分开，协议约束见 `eicode-llm`。

## 不变式

- 终止原因区分:正常完成 / 触顶 / 取消 / 截止 / 请求错误 / 协议错误;无论原因 channel 均关闭,取消轮照常产出可落盘的 Turn。
- 工具执行错误(含未知工具、Plan 权限拒绝)是 tool_result 回灌,不是终止;只有请求/协议级错误才终止整轮。
- Usage 按 LLM 请求轮次累计后随 TurnDone 交付;Turn 切片从本轮用户输入起算。
