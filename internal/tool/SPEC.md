---
id: eicode-tool
parent: eicode-arch
type: module-design
title: 工具层
status: active
depends-on: [eicode-prompts]
---

# 工具层(internal/tool)

统一 Tool 接口、注册层与六个内置工具;工具调用的语义校验与执行都在本包终结。

## 边界

- 拥有:Tool 接口、Registry、六个内置工具、受限 Bash 白名单与受控执行、.gitignore 轻量匹配器、结果截断、远端工具的参数预检与签名渲染、嵌套调用契约。
- 依赖:llm(类型)、`eicode-prompts`(内置工具文案)、Goja(目录型 Skill 的脚本运行时)。不依赖 agent/tui/store。
- 不做:循环编排(在 agent)、权限判定与审批(在 perm 引擎,判定已前移至 agent 派发前)、操作系统级沙箱(受限 Bash 是命令白名单,不是沙箱)、.gitignore 全量语法(子集,见下)。

## 契约

- **Tool 字段**:name、description、schema(JSON Schema,wire 用)、canParallel、readOnly、destructive、plan(Plan 可用)、validateFn、executeFn。参数名、类型及必填项归工具层；内置说明来自 `eicode-prompts`，随 schema 编码。描述与模式无关(不随 Plan 裁剪或覆盖——模式信号走 agent 的运行时补充消息,工具表字节级一致以保前缀缓存;Plan 的行为限制只需在描述里静态说明)。
- **三步执行链**(Registry.Execute 统一带 Mode):参数须为 JSON 对象 → Validate(无副作用预检:可读文件、禁写)→ Execute。Plan 模式在入口先拒绝 `plan=false` 的工具、bash 另走受限校验。任何一步失败都是 `Result{IsError:true}`,错误文案即回灌文本,带「下一步怎么办」(如 edit 多匹配报行号清单),LLM 可据此自我修正;Registry 不向上返回 error。
- **edit 唯一匹配**：`Validate` 只检查参数，不读文件。`Execute` 读一次；`old_text` 恰好匹配一处才写入一次。零处或多处都报错、不写入，多处时列出匹配次数和行号。匹配时按 LF 比较，原文件含 CRLF 时用 CRLF 写回。
- **edit 差异**：用单次读取的原文和在内存计算的替换结果生成局部统一 diff，以原文件行号展示三行上下文。只有成功写入才返回差异；结果上限为 16 KiB，过大的内容标记截断或省略。模型收到的仍是替换位置和字节数摘要。
- **统一约束**:结果上限 50KB——配置了落盘目录(`SetSpillDir`,cmd 用 `~/.eicode/projects/<项目>/tool-results/`)时把完整输出写成 0600 文件,回灌仅保留短预览(头 2KB+尾 1KB)并在中间给出省略字节数、总大小、路径与用 read 续读的提示,`Result.Spill` 带路径;未配置或写盘失败时退回纯截断标记。单条消息内多工具结果的合计预算(100KB)由 `eicode-compact` L1 在请求前兜底。经 Registry 的工具结果(内置、direct 远端、codemode 输出)都适用,错误结果与受限 bash 的输出不落盘。相对路径以会话 cwd 为基准;glob/grep 最多 200 条结果。
- **read 分页**：页内保留连续的原始行号。正文和页脚共用回灌字节预算，避免在 Registry 中再次截断；续读提示指向最后展示行的下一行。如果首行单独超出预算，返回不拆分 UTF-8 字符的截断预览并标明该行不完整。
- **grep 结果上限**：单文件和目录搜索只在有额外匹配被省略时提示截断，恰好 200 条匹配不显示截断提示。
- **搜索忽略**:内置硬跳过 `.git`/`node_modules`/`vendor`/`dist`/`build`;解析并遵守项目 .gitignore(根目录+逐目录,后匹配规则胜出、取反 !、深层覆盖浅层)。匹配器为手写子集:注释、取反、仅目录尾 `/`、锚定 `/`、`*`/`?`/`[...]`/`**`。
- **本地校验方式**:不引 JSON Schema 校验库;各工具以 args 结构体解码(`json.Unmarshal`+字段检查)当校验,grep 的正则编译检查也在 Validate。
- **bash**：`bash -c` 在会话目录运行，合并 stdout/stderr。`timeout_ms` 为总时限（默认 120s，范围 1000–600000ms），与是否输出无关。超时或取消时，Unix 终止正在运行的命令进程组，其他平台终止直接进程；不追踪脱离进程组的子进程。清理时最多额外等待输出管道 250ms。保留已捕获输出及结束状态；非零退出码仍是正常工具结果。外部取消或截止中断执行时，结果同时标为非成功，不能由输出内容推断执行状态。
- **Plan 门禁迁移**:原 Execute 入口的两个模式 if 已移除,语义原样移入 perm 引擎判定链第 0/4 步(见 `eicode-perm`);受限 Bash 校验与执行本体不变。受限 Bash 校验整条命令后才启动任何进程:词法切分(空白/单双引号字面串/单管道)+逐段白名单——pwd、ls(-lah1FdRtS 组合与路径)、head/tail(-N、-n N、-c N 与文件)、wc(-clwmL 与文件)、git log(-N、-n N、--oneline/--stat/-p/--follow/--all/--no-merges、-- 后版本/路径);重定向、替换、展开、通配、波浪号、脚本、测试及未识别语法/参数一律拒绝。校验后的 argv 直接 exec 可信可执行文件并串接管道，不再过 `bash -c`;受控环境(最小变量、PAGER/GIT_PAGER=cat、GIT_CONFIG_NOSYSTEM=1、GIT_TERMINAL_PROMPT=0),git log 强制 --no-textconv --no-ext-diff。拒绝按原调用 ID 回灌错误 Result,不终止循环。
- **CanParallel 元数据**:read/glob/grep=true,write/edit/bash=false;Plan 不改变任何工具的并行性;执行调度归 agent。
- **远端工具的参数预检**:MCP 工具没有 Go 结构体可解码,`CheckArgs` 按服务端 `inputSchema` 做顶层结构检查(对象、required 齐全、已声明属性的基本类型、enum、`additionalProperties: false` 下的多余字段);错误列出全部问题并附 `RenderSignature` 渲染的 TypeScript 签名与工具说明,模型一次即可自纠。仍不引入 JSON Schema 校验库;预检通过后以服务端的判定为准。直连远端工具与 codemode 脚本内调用共用。
- **嵌套调用**:复合工具(如 `eicode-codemode`)在 Execute 期间经 ctx 里的 `tool.NestedCaller` 调用不在 Registry 里的工具,拿回 `NestedResult`(结果 + 权限证据 + 是否被拒)。调用器由 `eicode-agent` 实现,与模型直接调用走同一条判定与审批路径。
- **图片**:`Output.Images`(`llm.Image`:类型、解码后字节、临时副本路径)随 `Result` 透传,不参与文本的截断/落盘;文本里对每张图有一行带路径的占位说明。
- **Skill 脚本**：每次执行使用独立 Goja 实例，没有宿主模块加载器、文件、进程或网络 API。脚本通过 `callTool(name, args)` 请求嵌套工具，实参须为有界 JSON 对象。执行可取消，并设有时限、调用深度与调用次数限制。能够执行哪些实际操作由 `eicode-agent` 的白名单与审批判定。
- **内置提交工具**：只由内置 `/commit` 的当前执行范围暴露。它会显示拟提交的消息和准确的路径；得到本次确认后才暂存必要的新文件并提交选定路径，不推送。审批期间选定文件或分支变化时要求重新确认，不把无关已暂存文件加入当前提交。
- **运行期注册**:`exposure: direct` 的远端工具由 cmd 在目录就绪/变化时注册、消失时 `Unregister`;重名报错,追加在注册顺序末尾。

## 不变式

- `Validate` 通过前不得执行会修改状态的操作。
- 工具注册重名报错;Specs 输出顺序=注册顺序且不随模式变化(声明层不裁剪,权限在 Execute 强制);没配 MCP 时工具表与从前字节级一致(`codemode` 只在配置了走脚本的 server 时注册)。

## 测试

- edit 三态(0/1/≥2)与报错文案、失败不改文件;read 行号/分页/双限截断/二进制拒绝;glob/grep 的 gitignore(取反/锚定/仅目录/子目录)+内置跳过;bash 合并输出/exit code/超时杀进程;Registry 链(未知工具/非 JSON 对象/Validate 失败不执行)。
- 受限 Bash:白名单矩阵(放行/拒绝)、管道真实执行与退出码、拒绝不落盘、git log 无分页、普通模式 bash 行为不变、Specs() 与档位无关字节级一致。
