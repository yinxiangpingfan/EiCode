---
id: eicode
type: goal-and-requirements
title: EiCode — AI 辅助编程助手
status: active
---

# EiCode — AI 辅助编程助手

> 终端里的 AI 编程助手:打开即聊,多协议可切换,流式输出。

## Overview

EiCode 是一个类 Claude Code 的终端 AI 编程助手,用 Go 开发。在多协议流式对话的基础上,已具备工具能力:统一工具接口与六个内置工具(读/写/改文件、搜文件、搜内容、执行命令),LLM 流式工具调用解析、执行与结果回灌,以及带护栏的 ReAct 循环(轮数预算、有序工具批次、终止与取消语义),并提供先探索后交计划的 Plan 模式。系统提示词按稳定模块优先级拼接,环境快照与运行时补充消息走对话通道,三协议接入前缀缓存策略(anthropic 顶层 cache_control、OpenAI 系 prompt_cache_key)。通过 YAML 配置在 Anthropic 协议、OpenAI 旧版(Chat Completions)与新版(Responses)协议之间切换,工具能力三家协议全支持,切协议不降级。外部工具经 MCP 接入(stdio 与 Streamable HTTP,新旧协议、OAuth 登录):模型用一段 JavaScript(codemode)调用远端工具,每次调用照常过权限引擎。

## Problem

开发者本人需要在终端里直接向各家大模型提问。现有 CLI 助手通常绑定单一生态(Claude Code 绑 Anthropic,Codex 绑 OpenAI),换模型/换协议就得换工具;调试不同协议、对比不同模型时缺少一个轻量、后端可切换的终端客户端。

## Capabilities

最小可用首版必须做到:

1. **交互式 TUI 对话**:启动即进入全屏 TUI(中文界面文案);多行输入问题,Enter 发送;回复流式渲染;上下文多轮累积。
2. **思考过程展示**:模型 reasoning / extended thinking 以暗色样式流式显示;正文开始后折叠为一行摘要(如「✻ 思考了 Ns」),可再展开查看。
3. **多协议 Provider 层**:统一 Provider 接口,首批实现 anthropic、openai-chat-completions(旧)、openai-responses(新)三种协议;流式一律走 SSE;新增后端只需实现该接口。
4. **YAML 配置**:配置文件声明协议类型、model、base_url、api_key;改配置文件即可切换 Provider。
5. **会话持久化与使用记录**:多轮会话落盘保存(每轮追加的 JSONL,会话一个文件);每轮附带使用元数据(时间戳、model、tokens 输入/输出、耗时),会话文件即使用记录的源头;重启后可查看、可继续上次会话。存档有损坏(坏行、崩溃留下的半行、未配对的工具调用)时仍能从最近一个完整位置恢复并原地续写,不重跑旧工具;每个会话有派生的小型索引供列表展示,`/resume` 列出或切换历史会话,`/rename` 改名;距上次活跃超过一天时提示时间跨度。
6. **工具能力(agent)**:统一 Tool 接口与注册层;首批六工具 read/write/edit/glob/grep/bash;流式工具调用解析、执行、结果回灌形成 ReAct 循环;每条用户请求有模型调用上限(默认 100,YAML 可调),触顶时最后一轮无工具文字收尾;同一消息内的工具调用按原序分批——连续可并行调用并发执行、不可并行调用独占一批;取消后停止派发新工作,已完成结果与已接收正文随终止原因落盘。edit 必须唯一匹配,0/多匹配报错回灌给模型自纠。
7. **Plan 模式**:空闲时 `/plan` 进入、`/build` 退出;模型可见的工具声明不随模式裁剪,模式限制全部由执行层强制——只读工具与受限 bash(白名单只读命令与普通管道,校验后才启动进程)放行,写工具与越权调用直接拒绝并回灌错误,不弹审批、不退出;模式信号经运行时补充消息按轮次注入(首个用户轮完整指令,此后每第 5 轮重复,其余精简提醒);计划以最终 Markdown 回复随会话保存,退出不自动实施;模式不持久化,新会话和重启都从普通模式开始。
8. **双通道日志**:
   - 开发日志——详细调试信息(SSE 原始事件、HTTP 请求/响应摘要、协议适配细节),分级控制、默认低级别,写入独立日志文件;
   - 使用日志——常规运行记录(会话开始/结束、每轮请求耗时与用量、错误摘要),默认开启;
   - TUI 模式下均写文件,不污染终端界面。
9. **MCP 接入与 codemode**:配置声明 MCP server 列表(用户级,项目级声明须先 `/trust`),启动后后台连接、断开惰性重连,需要 OAuth 的 http server 用 `/mcp login` 登录。远端工具默认不进模型工具列表:模型通过 `codemode` 工具写 JavaScript 调用它们(`await tools.mcp__<server>__<tool>({…})`),在脚本里现查工具名与参数;工具返回的截图、图表经脚本的 `image()` 进入模型;脚本里的每次调用与直接调用走同一条权限判定(可按 server 配 `auto_approve`);`exposure: direct` 的 server 把工具直接声明给模型。`/mcp` 查看状态;转录区一行展示一次脚本调用,展开可见脚本与内部每次调用。
10. **手写项目与用户指令**:根目录 `AGENTS.md`(项目级,须 `/trust` 后才加载,未信任时每次启动提示一次)与 `~/.eicode/AGENTS.md`(用户级)在新会话开头作为独立的模型上下文加载,项目级覆盖用户级;支持 `@include` 拆分,限制嵌套深度并拦截跳出目录的引用;续聊读到磁盘最新版。
11. **自动记忆**:后台每隔几轮用模型把值得长期保留的用户偏好、纠正反馈、项目知识与参考资料写成独立笔记(用户级与项目级分开存放,项目级在仓库内可共享);只注入索引、正文按需读取;`/memory` 查看、开关、清空;关闭后不再提取也不引用。去重交给模型判断。

## Non-Goals

- 不做操作系统级沙箱(Seatbelt/landlock)。
- 不做 MCP 的 resources/prompts,也不响应服务端的反向请求(sampling、roots、elicitation):eicode 只消费 tools,依赖反向请求的工具以错误结果回灌。
- 不在脚本里开放内置工具(read/write/bash 等仍只能直接调用),脚本输出只承载文本。
- 不做子 agent 委派与自动上下文压缩。
- 不做非流式(整体生成完再返回)的请求方式。

## Tech Notes

- 语言:Go。
- TUI 框架:`github.com/grindlemire/go-tui`(声明式 GSX 模板 + 响应式状态)。
- 流式:各协议 SSE 事件在 Provider 层归一化为统一内部事件流(思考增量 / 正文增量 / 完成 / 错误)。
- 配置:YAML,单个配置文件,位置未确认(暂定 `~/.eicode/config.yaml`)。
- 会话存储:本地 JSONL,每会话一个文件,按项目分目录(项目标识取 Git 工作树根),每轮带使用元数据;首条为环境快照记录(env);每个会话另有派生的小型索引文件;参照 Claude Code(`~/.claude/projects/…jsonl`)与 Codex(`~/.codex/sessions/…/rollout-*.jsonl`)的先例,会话文件即使用记录。
- 日志:双通道均写文件;开发日志级别/开关由配置或环境变量控制(参照 Codex `~/.codex/log/codex-tui.log` 的分级方式)。
- MCP:官方 `github.com/modelcontextprotocol/go-sdk`(握手/发现、传输、SSE 解析交给它);脚本运行时用纯 Go 的 goja 解释器。

## Success Conditions

- 配置任一协议的 model/base_url/api_key 后,TUI 里提问能流式看到思考(如有)与正文回复,连续多轮上下文正确。
- 让模型读文件、改文件、执行命令:工具行在界面可见,多步任务跑通;edit 匹配不唯一时模型收到行号清单并能自纠。
- 工具轮写进会话 JSONL;重启后继续会话,模型仍记得之前读过/改过什么。
- 三种协议间仅改 YAML 即可切换,无需改代码。
- 重启后能看到并继续上次会话。
- 出问题时能从开发日志还原一次请求的全过程。
