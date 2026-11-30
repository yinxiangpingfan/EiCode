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

- `Gather(cwd)`：一次性采集完整快照；`Message()` 渲染为 user 消息（Origin=env，`<env>` 块）。
- Git 探测返回分支、短 HEAD 和工作树变更计数，并区分「已确认不在工作树」与「状态未知」。每条子命令最多 2 秒，可随轮次取消；超时、取消或无法确认状态时，不把失败解释为非仓库、无提交或干净。
- Git 报告未发现仓库时，按 Git 使用的物理工作目录核对搜索范围，不因启动路径的大小写别名越过挂载边界或配置的搜索上限。范围内存在不可用的 `.git` 仍视为未知。真实分支名 `(detached)` 与分离 HEAD 不视为同一状态。

## 边界

- 快照**会话内不变**：新会话持久化为历史首条（保前缀缓存）；旧归档缺快照时追加到当时的历史末尾。运行中变化由 agent 的补充消息通道补发，本包不改快照。
- 不做：模型文案（prompts）、注入时机与基线跟踪（agent）、持久化（store）。

## 调用方

TUI 在首条提示词提交后采集新会话的快照；已有旧归档缺快照时由启动层补齐。探测失败时快照明确标记 Git 状态未知。后续何时补报状态由 `eicode-agent` 决定。
