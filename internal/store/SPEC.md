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
- 首行 `meta`:`{type:"meta", id, started_at, cwd, provider, model, version}`;其后可跟一行 `{type:"env", message}` 环境快照记录(会话首条消息,`<env>` 块,origin=env;采集入口见 `eicode-envsnap`)——旧版本读到 env 记录会放弃恢复,新版本照常回放;再后每轮一行:`{type:"turn", ts, user, messages, usage, error?, end?, l1_decisions?}`——`messages` 为本轮全部原始消息交换(包括轮中压缩移出的消息、工具轮:user → assistant(thinking/tool_use) → user(tool_result) → …,含注入的 system-reminder 补充消息,origin=reminder),顺序保留;`end` 为终止原因(done/capped/canceled/deadline/request_error/protocol_error,旧记录缺字段照常可读);旧格式行(无 `messages`,有 `blocks`)回放时转为等价 messages,继续可读。
- `l1_decisions` 随 `turn` 追加并保留 `messages` 原文。`key` 的 `v1:<可回放消息下标>:<块下标>` 从 0 起算。有效结果位置的冻结决定在恢复时载入，`preview` 以 base64 保存确切字节，`skip:true` 表示保留原样。追加失败后仅在内存保留新内容。
- 每次成功压缩追加独立记录 `{type:"compact", ts, trigger, summary, before?, after?, kept_from, messages}`。`trigger` 为 auto/manual/overflow;`summary` 是不含 `<analysis>` 草稿的正式摘要;`before`/`after` 为可选 token 估算;`messages` 保存替换旧段的模型消息(摘要、边界提示、重注入文件片段),不包含 `<env>` 或保留的近期原文。自动/超限检查点在对应的完整原始 `turn` 后追加;空闲时手动 `/compact` 独立追加,不产生新轮次。
- `kept_from` 用可回放消息序列中的绝对下标。正常归档中它与 `Session.History` 的下标一致，损坏归档按本模块的恢复边界重建连续序列。模型视图由 `<env>`、最新有效检查点的替换消息和保留后缀组成。缺替换消息、坐标无效或会拆开工具调用的检查点会被跳过。TUI 保留原始转录，按已验证的映射渲染压缩分割线。
- 消息 JSON 带 `origin` 字段(""=真实用户输入;env/reminder=系统注入),块级结构不变;`usage` 含 `cache_write_tokens`(缓存写入,anthropic 有值)。
- 块 JSON:`kind = thinking|text|tool_use|tool_result`,thinking 带 `signature`/`redacted`(anthropic 签名与 responses encrypted reasoning 的载体),tool_use 带 `tool_id/tool_name/tool_input`,tool_result 带 `tool_id/tool_name/content/is_error`。
- `tool_result` 可选的 `diff` 保存本地编辑差异,可选的 `perm_rule`/`perm_reason` 保存权限决策证据(`eicode-perm` 判定链的 ruleId 与原因,直接放行时原因可为空;hook 拒绝时 `perm_rule` 为 `hook.<规则 id>`,多条命中取第一条,`perm_reason` 为拼接原因,见 `eicode-hook`)；旧记录缺少这些字段时照常恢复。可选的 `images` 以 base64 内联保存工具结果里的图片(`mime`/`data`/`path`,续聊时模型仍能看到);可选的 `spill` 保存超限结果的完整输出落盘路径(路径本身也写在 `content` 的省略标记里);可选的 `calls` 保存复合工具(codemode)内部的嵌套调用记录(名字、参数、结果、是否错误/被拒、权限证据、耗时；参数与结果各截到 2 KiB)。`write` 正文沿用已保存的 `tool_input`，不另存一份。
- `Open(cwd)` 恢复当前项目最近的有内容归档。找不到时返回内存草稿；`NewDraft(provider, model)` 关闭旧句柄并清空会话状态，保留旧文件（保留当前活跃 Worktree 状态，使 `/new` 后可继续在隔离区工作）。草稿有会话 ID，但 `Archive()` 为空。查询命令、退出、草稿设标题均不建档。
- **草稿的 Worktree 状态以协调器为准**：`NewDraft` 先按旧会话末条记录继承，随后由 `cmd/eicode` 在 `/new` 的提交边界（等待在途 Worktree 操作完成、清空旧会话待投递提醒后）调用 `SetDraftWorktree` 按协调器确认仍活跃的 Worktree 覆盖或清空；已归档会话不受影响。这样恢复失败（目录被外部删除、锁冲突）后 `/new` 不会把失效目录当作 `worktree: enter` 写进新归档。
- `StartFirstPrompt(text)` 在首次请求模型前把归档头、环境快照、草稿标题、当前活跃 `worktree: enter` 记录（如有）和 `{type:"first_prompt", user}` 顺序写入 JSONL。首条提示词从此可独立恢复，在原始历史中只占一个位置。`AppendTurn` 仍追加完整终止轮次；首轮的 `completes_first_prompt` 只有在确认轮首消息与已写入的首条提示词相同后才标记，回放跳过重复轮首。未完成则保留该输入，不计已完成轮数，也不自动重发。旧轮次格式照常回放。直接保存完整轮次的调用方可用 `AppendTurn` 建档。
- **Worktree 状态记录**：追加式记录 `{type:"worktree", ts, action, name, path?, branch?, base_commit?, original_cwd?, original_branch?, cleanup?, restored_cwd?}`，归属锚点 `meta.cwd` 永不改变。`action` 取 `enter` | `exit`，`cleanup`（仅 `exit`）取 `removed` | `kept` | `branch_kept`。`AppendWorktree` 更新内存中的 `ActiveWorktree()` 并在已建档时追加落盘（草稿则暂存内存，建档时补写）。回放以最后一条有效 `worktree` 记录为准：`enter` 恢复 `ActiveWorktree()`、`exit` 清空；启动自动恢复、`--resume` 与 `/resume` 三种恢复入口都必须核验其规范化路径位于当前主仓库 `.eicode/worktrees/` 托管根内、由该仓库的 `git worktree list --porcelain` 登记且成功取得 `.meta/<name>.lock` 独占锁，任一失败均留在主仓库并在界面提示具体原因。恢复成功时，只要目标会话已有历史，无论协调器此前是否已持有同名 Worktree，都重新入队一条模型工作区提醒（`/new` 可能已清空上一条待投递提醒），保证下一轮模型请求能看见当前 Worktree 路径；同名 Worktree 内切换不产生界面"已恢复"提示。
- `ProjectDir(projectKey)` 返回项目数据目录 `~/.eicode/projects/<项目标识编码>/`（供权限信任标记等使用）。`OpenByID` 与 `List` 共享项目归属核验与空档判断。`ModelHistory()` 提供检查点投影和坐标映射。

## 容错回放

- 启动恢复和按 ID 恢复使用同一归档核验与回放流程。可恢复的损坏通过 `Recovered()` 告知 TUI。无法核验首行身份的归档留在原处。持有系统级独占锁的进程才能续写，锁随文件描述符关闭或进程退出释放。已被占用的归档可返回只读视图与明确错误。
- 无法解析的行与未知记录类型跳过。含悬空工具块的轮次从模型视图中隔离，同一段后续轮次也保留在原始转录里，直到读到有效 `repair` 记录。空的安全前缀有效，工具调用及结果必须在同一轮内完整、相邻地配对。续聊保持原会话 ID 和原归档。
- 首次安全追加时先隔离任何未以换行提交的尾记录，追加含会话 ID、归档字节偏移、原始长度和可回放长度的 `repair` 记录。回放重新计算并核验这些字段。若轮次声明 `completes_first_prompt` 却无法合并，保留可读记录和完整工具轮次，并通过 `Recovered()` 报告首条提示词合并失败。坏行、未配对轮次或合并失败后的 L1 决策和压缩检查点，在有效 `repair` 重新建立坐标前被忽略。恢复边界后的完整轮次跨重启继续参与模型上下文。

## 会话索引（meta sidecar）

- 每个会话一份派生 `.meta.json`，可从 JSONL 重建。首条提示词、轮次落盘、已建档会话的改名及独立压缩和环境记录成功追加后都会更新索引。索引的 `turn_count` 或 `has_first_prompt` 只有在归档头身份、文件长度和修改时间精确匹配时才能证明归档非空。
- 同一归档目录用固定的 `.meta.lock` 保护元数据的读改写。归档写入与后台摘要拿锁后读取现行副本并原子替换，保留各自未修改的摘要、消息计数和标题。取锁最多等 1 秒，模型调用在锁外。删除入口也使用这把锁，并要求拿到归档写锁。摘要提交要求归档和元数据仍存在。
- `List` 先验证归档首行。索引缺失、过期或无法证明非空时，最多扫描头部 256 KiB，读取已提交的首条输入、轮次及手工标题记录；扫到实际文件尾且没有已保存输入或轮次才认定为空。空档保留原文件，列表和恢复跳过；读到上限不能据此过滤大首轮。列表按最后活跃时间倒序，默认标题取首条用户消息首行，最多 60 个字符。
- `Rename` 在草稿暂存标题，在已有归档中追加可回放的 `rename` 记录。标题优先级为手工标题、生成标题、首条用户消息。索引回退读到实际文件尾时采用最后一条已提交的手工标题。只读取部分归档时，若手工改名记录从索引所覆盖的归档末尾处或之后开始，则可确认归档中的标题较新；否则保留同一归档的索引手工标题。过期索引不提供摘要、计数或非空证明。`UpdateSummary` 用发起时的归档轮次序号作为 `summary_turns`，只接受高于已存摘要的结果。摘要触发见 `eicode-tui`。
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
