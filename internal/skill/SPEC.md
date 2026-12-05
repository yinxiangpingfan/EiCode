---
id: eicode-skill
type: module-design
status: draft
title: Skill 发现与加载
parent: eicode-arch
tags: [skill, discovery]
---

# Skill 发现与加载

`internal/skill` 负责生成 Skill 目录，并在调用时读取和验证定义。cmd 决定是否传入当前工作树的项目目录；Agent 与 TUI 分别使用同一份目录来执行和发现。加载器不会执行脚本，也不管理会话状态或工具权限。

## 定义与来源

- 从 `.eicode/skills`、用户配置根的 `skills` 和编译内置定义发现 Skill，按项目、用户、内置的顺序覆盖。项目须经过 `/trust` 才参与。入口可以是同级的 `.md` 文件，也可以是一级子目录中的 `SKILL.md`。同一来源的冲突项会被跳过，低优先级来源仍可提供同名 Skill。
- YAML frontmatter 的 `name`、`description` 为必填。`mode` 可为 `shared`（默认）或 `fork`，两者均可发现和加载。`context` 可为 `none`（默认）、`summary` 或 `recent`；后两者仅适用于 `fork`。`recent` 仅可在 `context: recent` 时使用，此时必填且须为 1–100 的整数。`model` 可选，由当前 Provider 使用。`allowed-tools` 省略时继承，显式 `[]` 则只保留系统加载工具。目录型 Skill 可声明 `tools`，每项指定名称、相对路径的 JSON schema 和 JavaScript 实现。专属工具名以 `skill__<skill>__` 开头。
- 包内资源不接受越界路径、符号链接和外部 schema 引用。读取有大小限制。无效入口或资源记录诊断后跳过；有效定义引用不存在的工具会使扫描失败。失败的重扫保留上一份有效目录，切换工作树时不会继续保留旧项目条目。
- 模型发现时只收到名称与简介。调用时重新读取已选入口及资源，验证结果作为本次激活的快照；文件损坏或改名时调用报错，不悄悄切到同名的其他来源。新增或删除入口需要重扫。会话激活和脚本授权见 `eicode-agent`。
