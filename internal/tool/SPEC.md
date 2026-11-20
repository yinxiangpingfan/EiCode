---
id: eicode-tool
parent: eicode-arch
type: module-design
title: 工具层
status: active
---

# 工具层(internal/tool)

统一 Tool 接口、注册层与六个内置工具;工具调用的语义校验与执行都在本包终结。

## 边界

- 拥有:Tool 接口、Registry、read/write/edit/glob/grep/bash、.gitignore 轻量匹配器、结果截断。
- 依赖:llm(仅 `ToolDef` 类型,Specs 转换)、logx(仅 agent 侧记日志)。不依赖 agent/tui/store。
- 不做:循环编排(在 agent)、审批与路径限制(后续权限日程)、.gitignore 全量语法(子集,见下)。

## 契约

- **Tool 八字段**:name、description(英文,LLM 面,参考 pi/opencode:何时用/约束/失败形态)、schema(JSON Schema,wire 用)、canParallel、readOnly、destructive、validateFn、executeFn。
- **三步执行链**(Registry.Execute 统一):参数须为 JSON 对象 → Validate(无副作用预检:可读文件、禁写)→ Execute。任何一步失败都是 `Result{IsError:true}`,错误文案即回灌文本,带「下一步怎么办」(如 edit 多匹配报行号清单),LLM 可据此自我修正;Registry 不向上返回 error。
- **edit 唯一匹配**：`Validate` 只检查参数，不读文件。`Execute` 读一次；`old_text` 恰好匹配一处才写入一次。零处或多处都报错、不写入，多处时列出匹配次数和行号。匹配时按 LF 比较，原文件含 CRLF 时用 CRLF 写回。
- **edit 差异**：用单次读取的原文和在内存计算的替换结果生成局部统一 diff，以原文件行号展示三行上下文。只有成功写入才返回差异；结果上限为 16 KiB，过大的内容标记截断或省略。模型收到的仍是替换位置和字节数摘要。
- **统一约束**:结果截断 50KB(头 32KB+尾 16KB+省略标记);相对路径以会话 cwd 为基准;glob/grep 最多 200 条结果。
- **read 分页**：页内保留连续的原始行号。正文和页脚共用回灌字节预算，避免在 Registry 中再次截断；续读提示指向最后展示行的下一行。如果首行单独超出预算，返回不拆分 UTF-8 字符的截断预览并标明该行不完整。
- **grep 结果上限**：单文件和目录搜索只在有额外匹配被省略时提示截断，恰好 200 条匹配不显示截断提示。
- **搜索忽略**:内置硬跳过 `.git`/`node_modules`/`vendor`/`dist`/`build`;解析并遵守项目 .gitignore(根目录+逐目录,后匹配规则胜出、取反 !、深层覆盖浅层)。匹配器为手写子集:注释、取反、仅目录尾 `/`、锚定 `/`、`*`/`?`/`[...]`/`**`。
- **本地校验方式**:不引 JSON Schema 校验库;各工具以 args 结构体解码(`json.Unmarshal`+字段检查)当校验,grep 的正则编译检查也在 Validate。
- **bash**：`bash -c` 在会话目录运行，合并 stdout/stderr。`timeout_ms` 为总时限（默认 120s，范围 1000–600000ms），与是否输出无关。超时或取消时，Unix 终止正在运行的命令进程组，其他平台终止直接进程；不追踪脱离进程组的子进程。清理时最多额外等待输出管道 250ms。保留已捕获输出及结束状态；非零退出码仍是正常工具结果。
- **CanParallel 元数据**:read/glob/grep=true,write/edit/bash=false;执行调度归 agent。

## 不变式

- `Validate` 通过前不得执行会修改状态的操作。
- 工具注册重名报错;Specs() 输出顺序=注册顺序。

## 测试

- edit 三态(0/1/≥2)与报错文案、失败不改文件;read 行号/分页/双限截断/二进制拒绝;glob/grep 的 gitignore(取反/锚定/仅目录/子目录)+内置跳过;bash 合并输出/exit code/超时杀进程;Registry 链(未知工具/非 JSON 对象/Validate 失败不执行)。
