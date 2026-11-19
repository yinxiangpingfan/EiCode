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

- 拥有:统一接口、事件/消息模型、SSE 解析器、三个适配器(anthropic、openaichat、openairesponses)。
- 依赖:config(仅类型:base_url/api_key/model/thinking)、logx(开发日志记 HTTP 与原始 SSE)。
- 不做:会话持久化、UI、重试策略(错误以 Error 事件上抛;网络错误不静默重试)。

## 契约与不变式

- 事件序列保证:`(ThinkingDelta|TextDelta)* → Done(附 Usage 与聚合的助手 Message)`,或任意时刻一个 `Error` 后 channel 关闭;channel 必关。
- `Stream` 返回的 error 仅指请求未能建立(网络/构造失败);流中错误走 Error 事件。
- 上下文重建只送 `Text` 块;Thinking 块不入历史(架构决策)。
- 请求带 60s 空闲超时与 ctx 取消;用户中断(TUI 退出)必须能中止底层 HTTP。

## 适配器映射(实现时的权威参照)

- **三家均支持思考展示**(需求):anthropic 原生 thinking 文本;responses 官方仅返回思考摘要(summary);openaichat 按事实标准 `delta.reasoning_content` 展示,内容有无取决于后端模型(OpenAI 自家旧协议不回思考)。
- **anthropic**:messages 数组 `{role, content:[{type:"text",text}]}`;SSE:`message_start`(input usage)→ `content_block_start/delta`(`thinking_delta`/`text_delta`)→ `message_delta`(output usage、stop_reason)→ `message_stop`;`ping` 忽略,`error` 事件转 Error。thinking 开启时 body 带 `thinking:{type:"enabled",budget_tokens}`,且 `max_tokens > budget_tokens`。
- **openaichat**:messages `{role, content}` 纯文本;`stream_options:{include_usage:true}`;`delta.reasoning_content`→ThinkingDelta、`delta.content`→TextDelta;末 chunk `usage` 汇总。DeepSeek V4.1 官方在 body 提供 `thinking:{type:enabled|disabled}` 开关且默认开启——EiCode 不发送该字段(OpenAI 官方端点会拒未知字段),思考内容到达即展示;末来若需关闭思考再引入 provider 专属参数表。
- **openairesponses**:input 为 message items;thinking 开启时 `reasoning:{effort, summary:"auto"}`(budget 折算:<4096→low、<16384→medium、其余 high)、`store:false`;SSE:`response.reasoning_summary_text.delta`→ThinkingDelta、`response.output_text.delta`→TextDelta、`response.completed` 取 usage;其余事件类型忽略但记入开发日志。

## 测试

每个适配器用 `httptest.Server` 回放各家真实 SSE 报文样本,断言:事件序列、usage 提取、思考/正文分流、错误事件、历史构造(思考剔除)。新增后端 = 新适配器目录 + 样本回放测试,不动他处。
