---
id: eicode-hook
parent: eicode-arch
type: module-design
title: Hook 规则引擎
status: active
depends-on: [eicode-prompts, eicode-perm, eicode-store]
---

# Hook 规则引擎(internal/hook)

用户用 YAML 声明的「事件 + 条件 + 动作」规则,嵌入 agent 循环的关键节点;拦截只能收紧,
主流程不因 hook 中断。触发时机归 `eicode-agent`/cmd/TUI,权限语义归 `eicode-perm`;横评依据
(Claude Code / Codex / Gemini CLI / pi)见 `eicode-arch` 决策记录。

## 边界

- 拥有:两层 `hooks.yaml` 的加载与校验、事件枚举与各事件的字段目录、`if` 表达式的解析与求值、
  动作执行(command / http / inject)、同步/异步/once/超时控制、拒绝判定(多规则合并)、
  注入投递队列、运行记录(供 TUI 一行展示与日志)、`/hooks` 所需的状态快照。
  对外两个入口:`Fire(ctx, event, context) Outcome`——Outcome 含 Deny(规则 id 列表 + 拼接原因,
  仅 pre_tool_use)、本次同步产生的 reminder 与运行记录,触发方决定 Outcome 怎么用;`TakeReminders()`
  取走到期的异步投递,触发方在请求边界调用。
- 依赖:标准库、`eicode-prompts`(reminder 包裹)、`eicode-perm`(仅导出的 glob 匹配)、
  `eicode-store`(logx)。不 import agent/tui/mcp/codemode,不碰会话文件。
- 不做:触发时机的选择(在 `eicode-agent`、cmd、TUI);权限判定语义(hook 在 perm 硬拒绝之后、
  审批之前运行,由 agent 调用);改写工具参数、替换工具结果;子 Agent 动作(目标文档的 Non-Goal
  是不做子 agent 委派;动作枚举封闭,`type: subagent` 加载报未知动作);界面渲染与 `/hooks`
  命令本体(在 `eicode-tui`、`eicode-command`)。

## 规则模型与文件

```yaml
hooks:
  - id: no-rm-rf-system           # 必填,两层内唯一
    event: pre_tool_use           # 封闭枚举;一条规则只挂一个事件
    if: tool_name == "bash" && tool_input.command =~ /rm\s+-rf\s+(\/|~)(\s|$)/
    reject: true                  # 只在 pre_tool_use,与 reason 成对;该事件不允许 async/once
    reason: "禁止 rm -rf 系统路径:高危删除命令,已拦截"
    timeout: 20                   # 秒,1–600;缺省按事件(见执行控制)
    action:                       # 列表,可并列多个
      - { type: command, command: "osascript -e 'display notification \"拦截了 rm -rf\"'" }
  - id: turn-done-webhook
    event: stop
    once: false                   # 可选,每会话一次
    action:
      - { type: http, url: "http://127.0.0.1:7777/turn-done", method: POST,
          body: '{"end_reason": "{{end_reason}}", "model_calls": {{model_calls}}}', async: true }
```

- `action` 可写成单个映射(等价于只有一项的列表)。没有 `enabled` 字段:不用的规则删掉或注释。
- 文件:用户级 `~/.eicode/hooks.yaml`;项目级 `<工作树根>/.eicode/hooks.yaml` 须目录信任
  (`perm.Engine.Trusted()`),未信任时整体忽略,`/trust` 后加载,与项目级 mcp.yaml 一致。
  command 动作是任意代码执行,信任门槛防恶意仓库预置 hook。
- 合并:两层规则全部生效,用户级在前、项目级在后,顺序只决定拒绝原因的拼接顺序。没有跨层
  覆盖或禁用;要按项目区分,在条件里写 `cwd`。
- 加载与重载:启动、`/trust` 与进出 Worktree(`Engine.Rebind(cwd, projectDir)`)时重载,不做文件监听(与 perm 一致);`Rebind` 同步切换命令执行工作目录 `cwd` 与项目级 `hooks.yaml` 路径并立即重载,投递队列与 `once` 计数保留。校验失败拒绝整个文件,报
  文件、行号、规则 id 与原因,其余层照常生效,进程不退出——半份策略生效比没有策略更危险。
- 校验项:事件名在枚举内;动作类型为 command/http/inject;`reject` 与 `reason` 成对且只在
  pre_tool_use;`async` 与 `once` 不在 pre_tool_use;command 必填 `command`、http 必填 `url`、
  inject 必填 `text`;`inject: true` 只在 command 动作;`if` 可解析、字段名与类型按事件校验、
  正则可编译;timeout 在 1–600 秒;占位符不得紧邻引号(见上下文传递);id 必填且两层内唯一。

## 事件与字段

| 事件 | 触发时刻 |
| --- | --- |
| `app_start` / `app_exit` | 进程启动装配完成后 / 退出前(cmd) |
| `session_start` | 草稿首次发送或 `/resume` 切入归档,`source: new\|resume`(TUI → cmd) |
| `user_prompt_submit` / `stop` | 用户轮 Run 开始 / TurnDone,含终止原因(agent) |
| `pre_model_request` / `post_model_request` | Request 组装完毕、调用 Provider 之前 / Done 之后、派发工具之前(agent) |
| `pre_tool_use` / `post_tool_use` | 工具派发前(perm 硬拒绝之后、审批之前)/ 工具执行完毕后(agent) |
| `post_compact` | 一次压缩成功后,`trigger: auto\|overflow\|manual`(agent) |

- 轮次 = 用户轮,消息 = 一次模型请求。每次真实发出的模型请求都触发 pre_model_request,
  `request_kind: normal|final|retry`(触顶收尾与超限重试也触发)。
- 不设会话结束事件(`/new`、切走、`/exit` 去向语义不一,`/exit` 由 app_exit 覆盖),不设独立错误
  事件(工具错误随 post_tool_use 的 `is_error`,整轮错误随 stop 的 `end_reason` 与 `error`)。
- codemode 脚本内的嵌套调用与直接调用同路径触发 pre/post_tool_use,上下文带 `nested: true` 与
  `parent_tool`——安全策略没有旁路。

| 事件 | 专有字段 |
| --- | --- |
| 所有事件 | `event`、`session_id`、`cwd`、`project_trusted`、`mode`、`model`、`provider` |
| pre_tool_use | `tool_name`、`tool_input`(对象)、`nested`、`parent_tool`、`perm_rule` |
| post_tool_use | 同上,另加 `is_error`、`result_preview`(≤2 KiB)、`duration_ms`、`spill` |
| user_prompt_submit | `user_text` |
| stop | `end_reason`、`error`、`model_calls`、`usage`(对象:`input_tokens`、`output_tokens`、`cached_tokens`、`cache_write_tokens`、`elapsed_ms`,均为数字) |
| pre_model_request | `request_kind`、`history_messages` |
| post_model_request | `assistant_text`、`tool_calls`、`usage`(同上) |
| session_start | `source` |
| post_compact | `trigger`、`before_tokens`、`after_tokens` |

工具名与参数名按实际注册名(`read`、`write`、`edit`、`glob`、`grep`、`bash`、`codemode`、
`memory`、`mcp__<server>__<tool>`;参数 `command`、`path`、`content`、`old_text`、`new_text`、
`pattern`、`offset`、`limit`、`timeout_ms`)。

## 条件表达式

- `if` 是一个表达式字符串,省略表示无条件。比较操作符四个:`==` 精确、`!=` 反向、`=~` 正则
  (Go RE2,大小写不敏感用 `(?i)` 内联)、`~=` glob(复用 perm 的实现)。右值为字符串、数字、
  布尔字面量;`==`/`!=` 按字面量类型比较,`=~`/`~=` 只用于字符串;不做大小比较。
- 逻辑组合用 `&&`、`||` 与括号,`&&` 优先于 `||`(与 C 和 Go 相同)。加载时编译成求值树,
  正则预编译;正则字面量不支持尾部标志,大小写不敏感写 `(?i)`。`~=` 的右值只能是字符串。
- 条件只能引用标量字段。`tool_input.<参数名>` 可引用工具的实际参数，`usage.<子字段>` 只接受上表列出的五个字段。字段不属于当前事件，或已知字段的类型与操作符或字面量不符时，加载器必须指出出错的规则。
- 整数字面量的范围为 `-9223372036854775808` 至 `18446744073709551615`。比较小数字面量和 JSON 数字时，求值器保留十进制精度。任意合法的 JSON 零值写法都匹配 `0`，例如 `0e-400`。非零的 JSON 数字先归一化为科学记数法，再检查指数是否在 `-324` 至 `324` 之间，以及数值转换为 `float64` 时是否溢出。运行时的 `float32` 和 `float64` 按各自位宽转成能还原原值的最短十进制表示，因此 `float32(0.1)` 和 `float64(0.1)` 都会匹配 `0.1`。
- 字段缺失、运行时类型不符或数值无效（例如 NaN、无穷大或无法解析的 JSON 数字）时，`==` 和 `!=` 都返回假。省略 `if` 表示无条件触发，显式写空串或纯空白会报错。

## 动作

- `command`:`bash -c` 在会话 cwd 执行,继承用户环境并追加 `EICODE_*` 变量;超时终止进程组。
  可标 `inject: true`,stdout 作为注入正文。
- `http`:通知型 webhook。`method` 缺省 POST,`url`、`headers`、`body` 都是模板;body 的占位符
  只做 JSON 转义、不加引号(引号由规则作者写,如 `"{{end_reason}}"`),数字与布尔裸写。忽略响应,
  状态码只记日志;缺省超时 5 秒。拦截事件上的 http 不影响判定。
- `inject`:`text` 模板,正文在下一个安全点注入。

## 拦截(拒绝判定)

- `reject: true` + 静态 `reason`,只在 pre_tool_use;action 照常执行,输出不进原因。拒绝原因
  确定且可审计,shell 动作的 bug 不会改变模型看到的原因。
- 只拒绝:不放行、不解除审批、不改写参数、不替换结果。perm 的 deny 不可越过、审批不能解除
  plan 只读、auto_approve 不越过显式 deny/ask 三条不变式因此原样保留;hook 一旦能放行就成了
  绕过权限链的通道。
- 多条规则命中:全部同步执行,任一拒绝即拒绝;证据 `perm_rule` 写第一条 `hook.<id>`,
  `perm_reason` 写去重后拼接的全部原因(上限 2 KiB)——模型一次看到全部约束。
- 拒绝判定只来自条件与静态 `reason`:动作超时、崩溃、非零退出只把该条运行记录标 failed,不撤销
  拒绝(原因不依赖动作输出,动作只是通知与记录)。引擎来不及判定(触发方的 ctx 已取消)时视为
  放行——主流程不中断,这一次调用本来也不会再执行。
- 被拒绝的调用仍触发 post_tool_use(`is_error: true`、`result_preview` 为原因),供审计类规则记录;
  perm 硬拒绝的调用两个事件都不触发。

## 执行控制

- 超时缺省:pre/post_tool_use 10 秒,其他同步事件 30 秒,异步 60 秒;规则与动作可覆盖,上限
  600 秒。app_exit 的同步 hook 预算 1 秒、上限 3 秒。
- 异步按动作标 `async: true`(pre_tool_use 不允许):每会话最多 8 个并发,超出排队;进程退出
  最多等 1 秒,在途的取消、未投递的输出丢弃。异步 hook 只做通知与投递,不值得为它拖慢退出。
- `once` 按规则标(pre_tool_use 不允许,标了就等于策略跑一次后失效):每会话一次,进程内计数,
  `/new` 重置,`/resume` 回到旧会话后已执行过的不再执行,重启重算。
- app_start 与 session_start 后台执行,触发方在首次模型请求前等待在途的完成(最多到各自超时)。
- 取消:触发方的 ctx 取消时在途的同步 hook 一起取消,按失败处理。

## 上下文传递

hook 命令通过三个通道拿到上下文,截断只发生在渲染这一步(构造上下文时不截断):

| 通道 | 内容 | 上限 |
| --- | --- | --- |
| stdin | 完整上下文 JSON | 单字段 32 KiB(截断并标 `truncated`)、总量 256 KiB(超限丢弃最大字段并标 `_dropped`) |
| 环境变量 | 短字段:`EICODE_EVENT`、`EICODE_TOOL_NAME`、`EICODE_SESSION_ID`、`EICODE_CWD`、`EICODE_MODE`、`EICODE_MODEL`、`EICODE_PROVIDER`、`EICODE_NESTED`、`EICODE_IS_ERROR`、`EICODE_DURATION_MS`、`EICODE_END_REASON`、`EICODE_REQUEST_KIND`、`EICODE_SOURCE`、`EICODE_TRIGGER` | 单个 4 KiB |
| 模板 | 命令字符串里的 `{{字段路径}}` | 单个 4 KiB(尾部加 `…[truncated]`) |

- 模板替换值强制单引号转义(`'` → `'\''`),模型写的文本只是 shell 的一个字面量参数。替换值
  自带引号,占位符旁边再写引号会让用户的开引号抵消引擎的开引号,值里的 `;` 露在外面;所以
  加载时拒绝占位符紧邻 `'` 或 `"` 的写法并提示去掉引号。
- 长文本字段(`result_preview`、`assistant_text`、`user_text`、`tool_calls`)不进环境变量,
  在模板里受 4 KiB 上限约束;要全文走 stdin。未定义变量替换为空串。

## 注入与投递

- `inject` 的 text 与 `inject: true` 的 stdout 都以 `<system-reminder>来自 hook <id>(<事件>)`
  + 正文注入,user 角色、Origin=reminder,持久入历史(复用 `eicode-agent` 的补充消息机制,
  文案在 `eicode-prompts`)。
- 下一个安全点:当前模型请求及其工具批次结束后、下一次模型请求之前;空闲时为下一用户轮的
  首次请求之前。异步 hook 不会自己开启新一轮;stdout 为空不注入。
- 注入正文上限 4 KiB,超出截断并把完整文本落到 tool-results 目录,提示模型用 read 读。
- stop、post_compact、app_start、session_start 的注入排在下一轮的轮首,随那一轮落盘。

## 可见性与命令

- 每次运行产出一条运行记录:id、事件、动作类型、耗时、状态(ok/failed/denied)、stdout/stderr
  摘要(各 2 KiB)。同步运行记录随 `Outcome.Runs` 交给触发方,异步完成与后台事件的记录经
  `SetRunSink` 设定的接收方投递;触发方把记录交给 TUI 画一行(`▸ ⚙ hook <id> · 事件 · 动作 ·
  状态 耗时`,失败红、拒绝黄)、写日志(failed 写使用日志一条,其余写开发日志);hook 运行不单独落盘。
- `/trust` 重载后项目层若加载失败,cmd 以一条 `reload` 事件的 failed 记录推到转录区,让用户
  知道刚信任的规则没有生效。
- 拒绝证据走 tool_result 现有的 `perm_rule`/`perm_reason` 字段(`hook.<id>`),见 `eicode-store`。
- 状态快照供 `/hooks`(Local 命令):两层文件路径、生效规则数、未信任被忽略的文件、最近一次
  加载错误。结构与 perm 的 `Summaries()` 对称。

## 不变式

- Hook 只收紧:永不放行、永不解除审批;perm 已 deny 的调用不触发 hook。
- 主流程不中断:hook 的任何失败都转为放行加提示;`reject` 是唯一的拒绝来源。
- 注入不破坏工具配对:注入只发生在请求边界,排在工具结果之后。
- 模型可控的文本不进入 shell 命令行:模板强制转义,占位符不得紧邻引号。
- 项目级规则未信任不生效;pre_tool_use 上不允许 `async` 与 `once`。

## 测试

- hook 包:表达式解析与求值(优先级、括号、四种操作符、字面量类型)、加载校验每项都能定位到
  规则、两层合并与 id 冲突、信任门槛、转义与截断(含引号陷阱)、command 超时与进程组终止、
  http 忽略响应、once 计数、异步并发上限、投递队列的安全点顺序、fail-open。
- agent react_test:拦截回灌与自纠、与审批的先后、嵌套调用触发、注入排在工具批次之后。
- tui/command:hook 行渲染、`/hooks` 输出。
