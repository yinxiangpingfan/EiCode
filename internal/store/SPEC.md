---
id: eicode-store
parent: eicode-arch
type: module-design
title: 会话存储与日志
status: draft
---

# 会话存储与日志(internal/store、internal/logx)

统一落 `~/.eicode/`,TUI 模式一律写文件、不向终端输出。

## 会话存储(internal/store)

- 路径 `projects/<cwd 编码>/<session-<hhmmss>-<rand>.jsonl`,cwd 非字母数字字符替换为 `-`;一文件一会话,**按项目分组**(对齐 Claude Code `~/.claude/projects/` 先例);append-only。
- 首行 `meta`:`{type:"meta", id, started_at, cwd, provider, model, version}`;其后每轮一行:`{type:"turn", ts, user, blocks, usage, elapsed_ms, error?}`。
- API:`Open(cwd)` 装载该项目最近会话(无则新建)、`AppendTurn(turn)`、`New()`。加锁保证追加串行;进程崩溃最多丢当前流式中那轮(与 TUI 不变式一致)。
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
