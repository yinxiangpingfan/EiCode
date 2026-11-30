---
id: eicode-envsnap
parent: eicode-arch
type: module-design
title: 环境快照采集
status: active
depends-on: [eicode-prompts]
---

# 环境快照采集(internal/envsnap)

会话环境信息的唯一采集入口：cwd、平台、日期、git 状态。数据给文案渲染用，不含任何模型文案（模板在 `eicode-prompts.EnvBlock`，本包依赖它、不可倒置）。

## 职责

- `Gather(cwd)`：一次性采集完整快照；`Message()` 渲染为对话首条 user 消息（Origin=env，`<env>` 块）。
- `ProbeGit(cwd)`：轻量 git 状态摘要（branch、短 HEAD、porcelain 脏计数）；`GitState.Same` 供变更判定。每条子命令 2s 超时，失败按非仓库处理，不报错。

## 边界

- 快照**会话内不变**：生成一次持久化为历史首条（保前缀缓存）；运行中变化由 agent 的补充消息通道补发，本包不改快照。
- 不做：模型文案（prompts）、注入时机与基线跟踪（agent）、持久化（store）。

## 调用方

TUI 在首条提示词提交后采集新会话的快照，并用已完成的探测初始化 Agent 的 Git 基线；已有旧归档缺快照时由启动层补齐。首轮准备取消时，快照明确记录 Git 状态未知，不初始化基线。后续正常请求重新探测并用补充消息报告状态，原快照保持不变。
