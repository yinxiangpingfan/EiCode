---
id: eicode-llm
parent: eicode-arch
type: module-design
title: LLM Provider 层
status: draft
---

# LLM Provider 层(internal/llm)

对上层的唯一契约:`Provider.Stream(ctx, Request) → (<-chan Event, error)`。所有协议差异终结在本包内。

## 边界

- 拥有:统一接口、事件/消息模型(含 ToolUse/ToolResult/ToolDef)、SSE 解析器、三个适配器(anthropic、openaichat、openairesponses)。
- 依赖:config(仅类型:base_url/api_key/model/thinking)、logx(开发日志记 HTTP 与原始 SSE)。
- 不做:会话持久化、UI、重试策略(错误以 Error 事件上抛;网络错误不静默重试)。

## 契约与不变式

- 事件序列保证:`(ThinkingDelta|TextDelta)* → Done(附 Usage 与聚合的助手 Message)`,或任意时刻一个 `Error` 后 channel 关闭;channel 必关。ctx 取消时不发 Error,改为尽力交付已聚合的部分消息:`Done{Partial:true}`(无结束信号,工具参数可能不完整),供上层落盘。
- `Stream` 返回的 error 仅指请求未能建立(网络/构造失败);流中错误走 Error 事件。事件发送不随 ctx 丢弃(上层必消费到关闭,终止前的部分消息与错误必须送达)。
- **响应完整性与结束信号**：Anthropic 以 `message_stop` 确认完成，Chat Completions 接受 `[DONE]` 或非空 `finish_reason`，Responses 以 `response.completed` 确认完成。EOF 缺少对应信号时标为 `Truncated`，不把已聚合的参数当作可执行调用。完成标记不等于显式结束；显式信号取 Anthropic `message_delta.delta.stop_reason` 或 Chat Completions `finish_reason`，模型报告截断（如 `max_tokens`、`length`、`response.incomplete`）也为 `Truncated`。执行和历史保留的判定归 `eicode-agent`。
- **System 指令**:`Request.System` 经各家原生接口传递——anthropic 顶层 `system` 字段、chat 首条 `role:"system"` 消息、responses 顶层 `instructions`;不进持久化历史。上层保证其为稳定文本(见架构「提示词分层与缓存拓扑」)。
- **会话级前缀 `Request.Prefix`**:AGENTS.md 指令块与记忆索引等会话级上下文。三家适配器统一经 `WithPrefix(prefix, history)` 拼装——历史首条若是 `<env>`(Origin=env)则前缀紧跟其后,否则前缀在最前;入参切片不被修改。前缀消息不占原始历史下标、不参与 L1/L2 压缩、不持久化(由 `eicode-agent` 每个请求前现取)。
- **前缀缓存**:anthropic 请求体顶层带 `cache_control:{type:"ephemeral"}`(自动模式,断点由服务端管理,不逐块打断点);openaichat 与 openairesponses 在 `Request.CacheKey` 非空时附 `prompt_cache_key`(会话 id,提高自动前缀缓存的命中路由;空则不发字段)。
- **Usage 口径统一**:InputTokens = 计费输入总量——anthropic 为 input+cache_read+cache_creation,OpenAI 系为 prompt_tokens(已含缓存命中);CachedTokens = 缓存读命中(anthropic `cache_read_input_tokens`;chat 端 `prompt_tokens_details.cached_tokens`,DeepSeek 官方端点无此字段时取 `prompt_cache_hit_tokens`);CacheWriteTokens = anthropic `cache_creation_input_tokens`(OpenAI 系为 0)。
- **Message.Origin**:系统注入类消息的来源标记(env/reminder/context),仅用于持久化与展示区分,不参与任何协议编码(对 wire 透明)。`context` 标记 `Request.Prefix` 里的会话级上下文消息(不入历史)。
- **工具调用在适配器内聚合**:参数 JSON 碎片(input_json_delta / delta.tool_calls / function_call_arguments.delta)按 id/index 拼接,拼完随 Done 的 Message 以 ToolUse 块交付;不新增事件种类。
- **上下文重建按思考块三段式政策**(架构决策,源码级对齐 pi):anthropic 带签名 thinking 全量回传、无签名降级文本块、redacted_thinking 原样(Signature 载 data);openaichat 剔除思考文本,DeepSeek 端点(base_url 含 deepseek)工具轮 assistant 消息补 `reasoning_content:""`;openairesponses 剔除明文思考,thinking 块 Signature 存 encrypted reasoning item JSON,回传剥 `rs_` id、无 encrypted_content 且 summary 无文本的跳过。
- ToolResult 以 user 消息块表示;openaichat 转为 role:"tool" 消息(紧跟 assistant tool_calls),openairesponses 转 function_call_output item。
- `ToolResult.Diff` 仅供本地展示，协议适配器不发送此字段；模型收到的仍是 `Content`。
- **工具结果里的图片**(`ToolResult.Images`):没有图片时三家都发纯文本(字节级不变,保缓存);带图片时 anthropic 的 `tool_result.content` 变成内容块数组(text + base64 image),openaichat 的 tool 消息 content 变成片段数组(text + `image_url` data URL),openairesponses 的 `function_call_output.output` 变成片段数组(`input_text` + `input_image` data URL)。图片上限由上游(`eicode-mcp`/`eicode-codemode`)执行;`Image.Path` 是给用户的临时副本,不进协议。DeepSeek 等兼容端点是否接受 tool 消息里的图片片段未核实。
- 请求带 60s 空闲超时与 ctx 取消;用户中断(TUI 退出)必须能中止底层 HTTP。

## 适配器映射(实现时的权威参照)

- **三家均支持思考展示**(需求):anthropic 原生 thinking 文本;responses 官方仅返回思考摘要(summary);openaichat 按事实标准 `delta.reasoning_content` 展示,内容有无取决于后端模型(OpenAI 自家旧协议不回思考)。
- **anthropic**:messages 数组 content 块五种(text/thinking/redacted_thinking/tool_use/tool_result,tool_result 带 `tool_use_id`/`is_error`);请求体 `tools:[{name,description,input_schema}]`、顶层 `cache_control:{type:"ephemeral"}`;SSE:`message_start`(input usage 含 `cache_read_input_tokens`/`cache_creation_input_tokens`)→ `content_block_start`(thinking 或 tool_use{id,name} 或 redacted_thinking{data})→ `content_block_delta`(`thinking_delta`/`text_delta`/`input_json_delta.partial_json`/`signature_delta.signature`)→ `message_delta`(output usage、stop_reason)→ `message_stop`;`ping` 忽略,`error` 事件转 Error。thinking 开启时 body 带 `thinking:{type:"enabled",budget_tokens}`,且 `max_tokens > budget_tokens`;tool_use 的 content_block index → id 映射在适配器内维护。
- **openaichat**:messages `{role, content}` 纯文本 + assistant `tool_calls:[{id,type:"function",function:{name,arguments}}]`(arguments 为 JSON 字符串)+ `role:"tool"` 消息(`tool_call_id`/content);请求体 `tools:[{type:"function",function:{name,description,parameters}}]`,`CacheKey` 非空时附 `prompt_cache_key`;流:`delta.reasoning_content`→ThinkingDelta、`delta.content`→TextDelta、`delta.tool_calls`(按 index 聚合,首个片段带 id/name,后续拼 arguments)→ToolUse;末 chunk `usage` 汇总。DeepSeek 兼容:base_url 含 deepseek 时,带 tool_calls 的 assistant 消息补 `reasoning_content:""`(缺失 400,pi #3668 同款);缓存读优先 `prompt_tokens_details.cached_tokens`,缺失时取 `prompt_cache_hit_tokens`。
- **openairesponses**:input 为异构 item 数组(message{role,content} / function_call{call_id,name,arguments} / function_call_output{call_id,output} / reasoning 原样透传);请求体 `tools:[{type:"function",name,description,parameters,strict:false}]`,`CacheKey` 非空时附 `prompt_cache_key`;thinking 开启时 `reasoning:{effort, summary:"auto"}`(budget 折算:<4096→low、<16384→medium、其余 high)、`store:false`、`include:["reasoning.encrypted_content"]`;SSE:`response.reasoning_summary_text.delta`→ThinkingDelta、`response.output_text.delta`→TextDelta、`response.output_item.added`(function_call)→ToolUseStart、`response.function_call_arguments.delta`(item_id 映射 call_id)→参数拼接、`response.completed` 取 usage 并捕获 reasoning item(剥 id 存思考块 Signature);其余事件类型忽略但记入开发日志。

## 测试

每个适配器用 `httptest.Server` 回放各家真实 SSE 报文样本,断言:事件序列、usage 提取、思考/正文分流、错误事件、历史构造(**三段式思考块政策:anthropic 带签名回传/无签名降级/redacted、openaichat 剔除+DeepSeek 空字段、responses 剥 id 与空 item 跳过**)、**工具调用流式聚合(分片参数拼接)与 tool_use/tool_result 历史回传形态**。新增后端 = 新适配器目录 + 样本回放测试,不动他处。
