---
id: eicode-agent
parent: eicode-arch
type: module-design
title: Agent 循环
status: active
---

# Agent 循环(internal/agent)

朴素 agent 循环与工具执行调度;对 TUI 只暴露事件 channel,不暴露 Provider。

## 边界

- 拥有:Run 循环、工具执行调度(并行/串行)、对 TUI 的事件契约。
- 依赖:llm(Provider/消息类型)、tool(Registry)、logx。
- 不做:循环护栏(上限、优雅收尾——后续 ReAct 日程)、审批(权限日程)、system prompt。

## 循环语义(朴素,无护栏)

请求(带全部工具 Specs)→ 流式事件透传 → Done 时检查 Message 中的 ToolUse 块 → 无则 TurnDone 结束;有则执行 → 结果以 user 角色 ToolResult 块按原 tool_use 顺序追加历史 → 再次请求。ctx 取消 = 整轮立即终止(含正在执行的工具);用户中断不落盘。

**并行调度**:同一助手消息含多个 ToolUse 时,全部 `CanParallel=true` 才 errgroup 并发执行,否则整批串行;无论完成顺序,结果一律按原 tool_use 顺序回灌(anthropic 要求 tool_result 与 tool_use 顺序对应)。

## 事件契约(对 TUI)

六种:ThinkingDelta/TextDelta(透传)、ToolStart/ToolEnd(带 ToolID:并行时各行独立更新;Start 带原始参数及摘要,End 带多行结果、结果摘要、是否错误及耗时)、TurnDone(最终消息 + `Turn` 本轮新增消息切片 + 完整 History + 整轮累计 Usage)、Error(错误 + 已完成的部分 Turn)。channel 必关。

成功的 `edit` 差异随 `ToolEnd` 交给 TUI，并随对应的 `ToolResult` 保留以便回看。它与回灌给模型的结果文字分开，协议约束见 `eicode-llm`。

## 不变式

- Turn 切片从本轮用户输入起算,store 落盘以它为准;重复执行会话历史不重复。
- 工具执行错误(含未知工具)是 tool_result 回灌,不是 EventError;只有流/请求级错误才终止整轮。
- Usage 按 LLM 请求轮次累计后随 TurnDone 交付。
