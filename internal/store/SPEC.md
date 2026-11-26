---
id: eicode-store
parent: eicode-arch
type: module-design
title: 会话存储与日志
status: draft
---

# 会话存储与日志(internal/store、internal/logx)

统一落 `~/.eicode/`,TUI 模式一律写文件、不向终端输出。

## 会话存储(internal/store)

- 路径 `projects/<cwd 编码>/<session-<hhmmss>-<rand>.jsonl`,cwd 非字母数字字符替换为 `-`;一文件一会话,**按项目分组**(对齐 Claude Code `~/.claude/projects/` 先例);append-only。
- 首行 `meta`:`{type:"meta", id, started_at, cwd, provider, model, version}`;其后可跟一行 `{type:"env", message}` 环境快照记录(会话首条消息,`<env>` 块,origin=env;cmd 层在会话缺快照时生成,/new 重建)——旧版本读到 env 记录会放弃恢复,新版本照常回放;再后每轮一行:`{type:"turn", ts, user, messages, usage, error?, end?}`——`messages` 为本轮全部消息交换(含工具轮:user → assistant(thinking/tool_use) → user(tool_result) → …,含注入的 system-reminder 补充消息,origin=reminder),顺序保留;`end` 为终止原因(done/capped/canceled/deadline/request_error/protocol_error,旧记录缺字段照常可读);旧格式行(无 `messages`,有 `blocks`)回放时转为等价 messages,继续可读。
- 消息 JSON 带 `origin` 字段(""=真实用户输入;env/reminder=系统注入),块级结构不变;`usage` 含 `cache_write_tokens`(缓存写入,anthropic 有值)。
- 块 JSON:`kind = thinking|text|tool_use|tool_result`,thinking 带 `signature`/`redacted`(anthropic 签名与 responses encrypted reasoning 的载体),tool_use 带 `tool_id/tool_name/tool_input`,tool_result 带 `tool_id/tool_name/content/is_error`。
- `tool_result` 可选的 `diff` 保存本地编辑差异,可选的 `perm_rule`/`perm_reason` 保存权限决策证据(`eicode-perm` 判定链的 ruleId 与原因,直接放行时原因可为空)；旧记录缺少这些字段时照常恢复。可选的 `images` 以 base64 内联保存工具结果里的图片(`mime`/`data`/`path`,续聊时模型仍能看到);可选的 `spill` 保存超限结果的完整输出落盘路径(路径本身也写在 `content` 的省略标记里);可选的 `calls` 保存复合工具(codemode)内部的嵌套调用记录(名字、参数、结果、是否错误/被拒、权限证据、耗时；参数与结果各截到 2 KiB)。`write` 正文沿用已保存的 `tool_input`，不另存一份。
- `ProjectDir(cwd)` 导出项目数据目录 `~/.eicode/projects/<cwd编码>/`(权限信任标记 `trusted` 等使用,与权限三层文件的加载配合见 `eicode-perm`)。
- API:`Open(cwd)` 装载该项目最近会话(无则新建)、`AppendEnv(msg)`(环境快照记录,应在任何 turn 之前)、`AppendTurn(turn)`(优先 `Messages`,旧 `User`+`Blocks` 字段兼容)、`New()`。加锁保证追加串行;进程崩溃最多丢当前流式中那轮(与 TUI 不变式一致)。
- 会话文件即使用记录:usage 字段(model、tokens、耗时)按轮可审计。
- 双通道日志目录不分项目(全局 `~/.eicode/logs/`),与 Codex/claude code 先例一致。

## 双通道日志(internal/logx)

- `logs/eicode.log` 使用日志(info 级,常开):启动/退出、会话开始、每轮「model、tokens in/out、耗时、状态」、错误摘要。
- `logs/dev.log` 开发日志(级别 `log.dev`:off/info/debug):info=HTTP 方法/URL/状态码/耗时;debug=请求体摘要、SSE 原始事件行。
- 按大小轮转:单文件 10MB,保留 3 份(`.1` `.2` `.3`);两通道独立轮转。
- 接口:全局两个具名 logger;级别在 config 加载后、任何网络动作前初始化。

## 不变式

- 任何一层的失败(目录创建、写盘)不致命:降级为会话保存在内存/日志静默,错误上抛一次摘要。
- api_key 永不写入任何日志或会话文件。
