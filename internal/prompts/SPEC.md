---
id: eicode-prompts
type: module-design
status: draft
title: 内置提示词
parent: eicode-arch
---

## 职责

`internal/prompts` 是内置模型文案的唯一维护入口：系统指令（Build、Plan、预算收尾）、工具说明与参数说明、工具结果中内置的错误、状态及恢复提示。文案随二进制编译，没有运行时加载或覆盖。

## 边界

该包只保存文案，不依赖其他业务模块。Agent 决定指令的选择和组合；工具层负责参数 schema 的结构、校验、权限和执行。提供给模型的说明不构成执行权限。用户输入、模型输出、文件或命令的原始结果，以及仅用于界面或日志的文案，不属于内置提示词。
