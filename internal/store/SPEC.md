---
id: eicode-store
parent: eicode-arch
type: module-design
title: 会话存储与日志
status: draft
---

# 会话存储与日志(internal/store、internal/logx)

统一落 `~/.eicode/`,TUI 模式一律写文件、不向终端输出。

## 项目标识

- 项目标识取 Git 工作树根，非 Git 项目取启动目录。会话列表和打开入口以归档首行记录的 `cwd` 核验所属工作树。目录名编码只用于存放文件，即使两个路径编码相同也不会合并会话。旧子目录归档在通过相同的归属核验后可用。

## 会话存储(internal/store)

- 路径 `projects/<项目标识编码>/<session-<hhmmss>-<rand>.jsonl`,cwd 非字母数字字符替换为 `-`;一文件一会话,**按项目分组**(对齐 Claude Code `~/.claude/projects/` 先例);append-only。
- 首行 `meta`:`{type:"meta", id, started_at, cwd, provider, model, version}`;其后可跟一行 `{type:"env", message}` 环境快照记录(会话首条消息,`<env>` 块,origin=env;cmd 层在会话缺快照时生成,/new 重建)——旧版本读到 env 记录会放弃恢复,新版本照常回放;再后每轮一行:`{type:"turn", ts, user, messages, usage, error?, end?, l1_decisions?}`——`messages` 为本轮全部原始消息交换(包括轮中压缩移出的消息、工具轮:user → assistant(thinking/tool_use) → user(tool_result) → …,含注入的 system-reminder 补充消息,origin=reminder),顺序保留;`end` 为终止原因(done/capped/canceled/deadline/request_error/protocol_error,旧记录缺字段照常可读);旧格式行(无 `messages`,有 `blocks`)回放时转为等价 messages,继续可读。
- `l1_decisions` 随 `turn` 追加并保留 `messages` 原文。`key` 的 `v1:<可回放消息下标>:<块下标>` 从 0 起算。有效结果位置的冻结决定在恢复时载入，`preview` 以 base64 保存确切字节，`skip:true` 表示保留原样。追加失败后仅在内存保留新内容。
- 每次成功压缩追加独立记录 `{type:"compact", ts, trigger, summary, before?, after?, kept_from, messages}`。`trigger` 为 auto/manual/overflow;`summary` 是不含 `<analysis>` 草稿的正式摘要;`before`/`after` 为可选 token 估算;`messages` 保存替换旧段的模型消息(摘要、边界提示、重注入文件片段),不包含 `<env>` 或保留的近期原文。自动/超限检查点在对应的完整原始 `turn` 后追加;空闲时手动 `/compact` 独立追加,不产生新轮次。
- `kept_from` 用可回放消息序列中的绝对下标。正常归档中它与 `Session.History` 的下标一致，损坏归档按本模块的恢复边界重建连续序列。模型视图由 `<env>`、最新有效检查点的替换消息和保留后缀组成。缺替换消息、坐标无效或会拆开工具调用的检查点会被跳过。TUI 保留原始转录，按已验证的映射渲染压缩分割线。
- 消息 JSON 带 `origin` 字段(""=真实用户输入;env/reminder=系统注入),块级结构不变;`usage` 含 `cache_write_tokens`(缓存写入,anthropic 有值)。
- 块 JSON:`kind = thinking|text|tool_use|tool_result`,thinking 带 `signature`/`redacted`(anthropic 签名与 responses encrypted reasoning 的载体),tool_use 带 `tool_id/tool_name/tool_input`,tool_result 带 `tool_id/tool_name/content/is_error`。
- `tool_result` 可选的 `diff` 保存本地编辑差异,可选的 `perm_rule`/`perm_reason` 保存权限决策证据(`eicode-perm` 判定链的 ruleId 与原因,直接放行时原因可为空)；旧记录缺少这些字段时照常恢复。可选的 `images` 以 base64 内联保存工具结果里的图片(`mime`/`data`/`path`,续聊时模型仍能看到);可选的 `spill` 保存超限结果的完整输出落盘路径(路径本身也写在 `content` 的省略标记里);可选的 `calls` 保存复合工具(codemode)内部的嵌套调用记录(名字、参数、结果、是否错误/被拒、权限证据、耗时；参数与结果各截到 2 KiB)。`write` 正文沿用已保存的 `tool_input`，不另存一份。
- `ProjectDir(projectKey)` 导出项目数据目录 `~/.eicode/projects/<项目标识编码>/`(权限信任标记 `trusted` 等使用,与权限三层文件的加载配合见 `eicode-perm`)。`Archive()` 返回会话 JSONL 路径。
- API:`Open(cwd)` 装载该项目最近会话(无则新建)、`OpenByID(cwd, id)` 按 ID 打开列表里的会话、`List(cwd)` 列出会话、`AppendEnv(msg)`(环境快照记录,应在任何 turn 之前)、`AppendTurn(turn)`(优先 `Messages`,旧 `User`+`Blocks` 字段兼容)、`AppendCompact(checkpoint)`(手动压缩)、`ModelHistory()`(检查点投影与坐标映射;受安全长度约束)、`L1Decisions()`(已保存决策)、`Rename(title)`、`Recovered()`、`NewFile()`。加锁保证追加串行，落盘单位为完整用户轮次。

## 容错回放

- 启动恢复和按 ID 恢复使用同一归档核验与回放流程。可恢复的损坏通过 `Recovered()` 告知 TUI。无法核验首行身份的归档留在原处。持有系统级独占锁的进程才能续写，锁随文件描述符关闭或进程退出释放。已被占用的归档可返回只读视图与明确错误。
- 无法解析的行与未知记录类型跳过。含悬空工具块的轮次从模型视图中隔离，同一段后续轮次也保留在原始转录里，直到读到有效 `repair` 记录。空的安全前缀有效，工具调用及结果必须在同一轮内完整、相邻地配对。续聊保持原会话 ID 和原归档。
- 首次安全追加时先隔离任何未以换行提交的尾记录，追加含会话 ID、归档字节偏移、原始长度和可回放长度的 `repair` 记录。回放重新计算并核验这些字段。坏行或未配对轮次后的 L1 决策和压缩检查点在经过验证的坐标重新建立前被忽略。恢复边界后的完整轮次跨重启继续参与模型上下文。

## 会话索引（meta sidecar）

- 每个会话一份派生的 `.meta.json`(与会话 JSONL 同目录):`{id, title, title_source(first_input|generated|custom), summary, message_count, created_at, last_active_at, archive, cwd, provider, model, summary_turns}`。每次 `AppendTurn` 后更新，可随时重建。
- 同一归档目录用固定的 `.meta.lock` 保护元数据的读改写。落轮、改名与后台摘要拿锁后读取现行副本并原子替换，分别保留已生成摘要、最新消息计数和标题。取锁最多等 1 秒，模型调用在锁外。删除入口也使用这把锁，并要求拿到归档写锁。摘要提交要求归档和元数据仍存在。
- `List` 先用归档首行验证身份，再用有效的 sidecar 提供展示数据。缺失时最多读取归档头部 256 KiB 作为展示回退。会话按最后活跃时间倒序，标题缺省取首条真实用户消息的首行，最多 60 个字符。
- `Rename` 追加可回放的 `rename` 记录并更新标题来源为 `custom`，重建 meta 时保留手工标题。标题优先级为手工标题、生成标题、首条用户消息。`UpdateSummary` 用发起时的归档轮次序号作为 `summary_turns`，计数在续聊时从 JSONL 恢复。只接纳轮次序号高于已存摘要的结果。摘要触发与输入见 `eicode-tui`，开关见架构「配置」。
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
