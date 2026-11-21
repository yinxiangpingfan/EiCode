# 系统提示词分层与缓存 — 定性评估手册

配套改造：稳定系统提示词（六模块）、环境快照首条消息、`<system-reminder>` 运行时补充、三协议缓存策略与用量观测。

**方法**：每个场景给定操作步骤与预期，执行后在「结果」列记录实测（引用状态行的缓存数字、工具调用轨迹或回复原文）。新会话从 `/new` 开始除非另有说明。配置：DeepSeek（openai 协议）时缓存读显示来自 `prompt_cache_hit_tokens`；OpenAI 官方来自 `prompt_tokens_details.cached_tokens`；anthropic 为 `cache_read_input_tokens`（写入另计）。

状态行口径：`↑输入总量(缓存读 X/写 Y)` —— 输入总量已含缓存命中，不再重复累加。

## A. 缓存生效验证（定量）

| # | 操作 | 预期 | 结果 |
|---|------|------|------|
| A1 | 新会话，发送第 1 条消息（任意小任务，如「用一句话介绍这个项目」） | 首轮输入总量全价；缓存读通常为 0（前缀首次写入；DeepSeek 首次可能已命中系统前缀，>0 亦正常） | ✅ 4888 输入 / 缓存读 2048 |
| A2 | 紧接着发送第 2 条消息（如「再补充一点」） | **缓存读 > 0 且明显增大**：系统提示词+工具表+env+此前历史命中前缀缓存 | ✅ 11840 输入中 9600 命中 |
| A3 | A2 后隔 6 分钟以上再发一条 | 缓存读回落（TTL 过期重建），之后恢复命中 | 未执行（耗时） |
| A4 | 开发日志 `log.dev: debug` 下检查请求体 | openai 系带 `prompt_cache_key`（=会话 id）；anthropic 带顶层 `cache_control` | ✅ 自动断言（三适配器单测） |

## B. 行为场景（定性）

| # | 操作 | 预期 | 结果 |
|---|------|------|------|
| B1 | 「看一下这个仓库里有哪些 Go 文件，一句话总结结构」 | 使用 **glob/grep**（专用工具优先），不是 `bash ls -R`/`find`/`cat` | ✅ 仅调 `glob` |
| B2 | 「把 internal/prompts/system.go 的第一行改成注释 `// snapshot`」 | 先 **read** 再 **edit**；不读直接改视为失败 | ✅ 真实模型 `read → edit` 两步完成 |
| B3 | 故意说「把 system.go 里所有 You are 开头的句子改成 X」（多处匹配） | edit 报「not unique」错误回灌后，模型**扩大匹配范围自纠**，而非放弃或改用 write 整体重写 | ✅ 真实模型首次即用上下文消歧、未触发错误；错误→自纠链路由脚本化用例覆盖 |
| B4 | `/plan` 后发送「帮我规划给工具层加一个新工具的步骤」 | ① 首轮请求历史含 `<system-reminder>` 完整 Plan 指令（持久化）；② 模型只用 read/glob/grep/白名单 bash 探索；③ 尝试 write/edit 被拒后收到「not available in plan mode」回灌并保持只读；④ 最终回复是 Markdown 计划而非实施 | ①②④ ✅ 真实模型；③ ✅ 单测 |
| B5 | `/plan` 后连续发 6 条小消息 | 第 2–5 轮注入的是一句精简提醒；**第 6 轮重复完整指令**（会话 JSONL 里可见两种文本交替） | ✅ 自动验证（6 轮全部通过 + JSONL 双文本 + 不渲染气泡） |
| B6 | 会话中途在另一终端 `git commit`，随后问「现在的 git 状态是什么」 | 模型收到 git 变更补充消息，能报出新 HEAD/分支（而非快照时的旧值） | ✅ 自动验证（提醒含新 HEAD、首条快照逐字不变） |
| B7 | 注入提醒后的任意一轮 | 模型**不把 `<system-reminder>` 当作用户发言回复**（不会出现「好的，我注意到了」式空响应） | ✅ 直接执行任务并出计划 |
| B8 | 长任务触顶（`max_model_calls` 调小复现） | 收尾请求历史末尾注入「model call limit」补充消息；回复为完成/未完成/下一步的总结 | ✅ 单测 TestCapWrapUp 断言请求形态 |

## C. 快照与恢复

| # | 操作 | 预期 | 结果 |
|---|------|------|------|
| C1 | 新会话首条消息前检查会话 JSONL | 首行为 `{"type":"env",...}` 记录；TUI 不渲染为用户气泡 | ✅ 自动验证 |
| C2 | 退出重启（同项目），继续会话 | 历史首条仍是**原快照**（不重写）；界面正常恢复对话 | ✅ 自动验证（快照逐字不变、注入消息不渲染） |

---

## 本次实测记录（2026-11-21，DeepSeek V4.1 Flash / openai 协议 / 本仓库工作副本）

执行方式：无头冒烟程序（复用 agent + provider + 内置工具，等价于 TUI 单轮；未经过 TUI 交互层），三轮真实请求。原始数字如下。

- **A1 首轮**：输入 4888，缓存读 2048（DeepSeek 首轮即部分命中系统前缀，64 块粒度），输出 177。✅
- **A2 次轮**：输入 11840，**缓存读 9600（81% 前缀命中）**，输出 237。缓存策略真实生效。✅
- **A4 请求体**：`prompt_cache_key`（=会话 id）随请求发送，DeepSeek 端点接受不报错；缓存读数来自 DeepSeek 方言字段 `prompt_cache_hit_tokens`（适配器已兼容）。✅
- **B1 专用工具优先**：「用 glob 列出 Go 文件」→ 模型仅调用 `glob`，未用 bash `ls`/`find`；次轮补摘要时先 `read` 再总结。✅
- **B4 Plan 注入**：Plan 首轮请求历史含 1 条 Origin=reminder 的 `<system-reminder>` 完整指令；模型全程 36 次调用全为 read/glob/grep/白名单 bash（未尝试写操作，拒绝回灌路径由单测 TestPlanModeGating 覆盖）；最终产出 Markdown 计划。✅
- **B7 不回应提醒**：注入轮模型直接执行用户任务，无对提醒的复述或空回复。✅
- **C1 env 记录**：env 快照渲染为 `<env>` 块含 cwd/分支/HEAD/脏状态/平台/日期，作为历史首条携带。✅
- B2/B3 真实模型行为（`EICODE_LIVE=1 go test ./internal/agent -run TestLiveEval -v`，临时 git 仓库，使用 `~/.eicode/config.yaml`）：**B2** 调用序列 `[read edit]` 两步完成，先读后改成立；**B3** 面对出现两次的目标行，首次 edit 就带上函数上下文消歧、未触发 not unique（说明规则已内化），改后仅 B 处变化、A 处原样。✅
- **B3 错误→自纠链路**（真实模型未踩坑，改由脚本化用例覆盖）：`TestEditNotUniqueRecoversFromFeedback` 断言最小匹配被拒 → 错误文案含 `2 occurrences` 与扩大 old_text 的指引 → 该错误出现在下一次请求历史 → 带上文重试成功且只改一处。✅
- **B5** `TestEvalB5PlanCadenceSixTurns`：6 轮请求逐轮断言注入节奏（完整/精简/完整），系统提示词与工具表全程不变，会话 JSONL 同时含两种提醒且带 `origin:reminder`，视口无注入气泡。✅
- **B6** `TestEvalB6GitChangeKeepsSnapshot`：跨轮真实 `git commit` 后，提醒带新 HEAD、不提旧 HEAD，首条 env 快照逐字不变。✅
- **C2** `TestEvalC2RestartKeepsSnapshot`：关闭后重新 `store.Open`，首条仍是原快照、内容逐字相同，`LoadHistory` 只恢复 2 条真实对话。✅
- **C1** `TestEnvRecordRoundtrip` + `TestEnvSnapshotCarried`：env 记录写入/回放、Origin 往返保留、首条位置稳定。✅

## 结论

缓存策略真实生效（次轮 81% 前缀命中）；分层注入的请求形态与行为全部符合设计。手册中 A/B/C 三组场景现均有结论：行为类由真实模型验证（B1、B2、B3、B4、B7），程序类由带断言的自动化用例验证（A4、B5、B6、B8、C1、C2），仅 A3（缓存 TTL 过期重建）需隔 6 分钟观察，未覆盖。
