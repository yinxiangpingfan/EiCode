---
id: eicode-instructions
parent: eicode-arch
type: module-design
title: 手写指令加载
status: active
---

# 手写指令加载(internal/instructions)

把用户手写的项目与用户指令(`AGENTS.md`)展开为一块可注入模型请求的文本。内置系统提示词
(`eicode-prompts`)不从仓库覆盖;本包只负责外部手写指令,加载时机、信任门槛与注入位置由 cmd 与
`eicode-agent` 决定。

## 来源与顺序

- 两个入口,各一份:用户级 `~/.eicode/AGENTS.md`;项目级 `<工作树根>/AGENTS.md`(工作树根由
  `store.ProjectKey` 给出,非 Git 目录为启动目录)。不递归发现子目录指令。
- 渲染时项目级在前、用户级在后,并附明确优先级(项目级覆盖用户级;用户当前请求最高)。文本顺序
  本身不保证模型遵守,指令也不授予任何工具权限。
- 新建或打开会话时加载用户级和已信任项目的快照。会话内复用该快照，取得信任时仅补加载此前跳过的项目级内容；切入或退出 EiCode 托管 Worktree 时，项目级指令根随当前活跃工作树切换并清空项目级缓存重新加载（用户级指令不变；项目级自动记忆仍锚定主仓库，见 `eicode-memory`）。

## @include

- 行形式 `@path`(整行,相对包含它的文件解析)。
- 拒绝:绝对路径、`~`、URL(`://`)、越出允许目录(项目级=工作树根,用户级=`~/.eicode`)、
  符号链接解析后落在允许目录之外、非普通文件、不存在。被拒引用记入 `Problems`(来源文件、行号、
  原因),不丢弃其余有效内容;渲染时以 `<instructions_problems>` 块告知模型。
- 深度上限 4 次跳转;循环引用静默跳过;同一文件只展开一次。
- 入口及引用限定在解析后的作用域根内。读取绑定在该根目录，确保符号链接无法引入根外内容。

## 预算

- 两级合计 32 KiB(含展开的引用)。超限优先保留项目级,截断用户级;项目级单独超限再截项目级。
  截断只在行边界,渲染时附 `<instructions_truncated>`。

## 边界

- 依赖:标准库。不依赖 prompts/agent/store/perm——cmd 用 `store.ProjectKey` 与 `perm.Engine.Trusted()`
  的结果调用 `LoadDirs`。
- 不做:运行中刷新(新建或重新打开会话时读磁盘最新版)、指令的语法校验、把指令拼进 `System`。
