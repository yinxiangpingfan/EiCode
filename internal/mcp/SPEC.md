---
id: eicode-mcp
parent: eicode-arch
type: module-design
title: MCP 客户端
status: draft
---

# MCP 客户端(internal/mcp)

按配置连接外部 MCP server(stdio 与 Streamable HTTP),为每个 server 维护一个长生命周期客户端对象——配置、工具目录、凭据与会话句柄——并把工具调用转发给 server。握手/发现、传输与 SSE 解析交给官方 `github.com/modelcontextprotocol/go-sdk` v1.8.0(双代兼容:先 `server/discover`,不认再回退 `initialize`;`Instructions` 两版统一在 `InitializeResult()`)。

## 边界

- 拥有:`Manager`(server 集合的生命周期、状态、惰性重连、运行期加入/替换)、工具目录与命名、OAuth 2.1 登录与令牌持久化、远端工具到 `tool.Tool` 的打包(`Tools`)、权限元信息查询(`ToolMeta`)。
- 依赖:`config`(声明类型)、`tool`(Tool 类型、参数预检 `CheckArgs`)、`logx`。不 import agent/tui/perm/store;由 cmd 装配。
- 不做:MCP 的 resources/prompts;服务端反向请求(sampling/roots/elicitation 由 SDK 以错误应答,依赖它们的工具调用以错误回灌);脚本执行(在 `eicode-codemode`);权限判定(在 `eicode-perm`,本包只提供元信息)。

## 配置与加载

- `mcp.servers` 按名称映射(名称只含字母、数字、`-`、`_`),每项显式 `type: stdio | http`;stdio 写 `command`/`args`/`env`,http 写 `url`/`headers`;可选 `enabled`(缺省 true)、`description`(一句话简介,未填取 server `instructions` 首行)、`exposure`(`codemode` 缺省 | `direct`)、`startup_timeout`(缺省 30s)、`timeout`(单次调用,缺省 120s)、`auto_approve`。校验一次报清:type 非法、缺 command/url、两者同写、headers 用于 stdio、超时非正;`${VAR}` 在 command/args/url/env/headers 里从 eicode 环境展开,未定义即报错并带字段路径。
- 项目级 `<项目>/.eicode/mcp.yaml` 同样的结构,同名时整项覆盖用户级;只在项目已信任(`perm.Engine.Trusted()`,信任标记与 permissions 共用)时参与——启动时已信任就合并进 Manager,未信任时由 TUI 在 `/trust` 后调用 `Upsert` 加入(同名替换关闭旧会话,在管理器锁外做)。显式 `/trust` 与重启是仅有的两个触发点:「始终允许」审批虽落信任标记,但不加载它。
- stdio 子进程继承 eicode 的全部环境变量,`env` 覆盖(去重排序);工作目录为会话 cwd;stderr 进开发日志。

## 生命周期

- `Start` 为每个启用的 server 起一个 goroutine:`Connect`(受 `startup_timeout`)→ `tools/list`(SDK 自动翻页)→ 目录就绪 → 状态 ready;失败记为 failed(带原因)或「需要登录」。`WaitReady`/`Ready` 供首轮等待。
- 状态:连接中 / 正常 / 需要登录 / 失败 / 已禁用;每次变化向 `Updates()` 发一次合并信号,并触发 `OnChange(name, info)` 回调(目录就绪、`list_changed`、刷新)。
- 断线:对端终止(子进程退出、旧版会话失效)由 `session.Wait()` 感知并标为失败;下一次 `Call` 才重建连接并重列工具(惰性重连),调用中途发现连接已断也重连一次再试。新版协议没有会话,不存在「重连」。
- 关闭:stdio 交给 SDK 先关 stdin、2s 后 SIGTERM、再 SIGKILL。
- 调用遇 `-32602`(工具不存在或参数不合法)视为目录过期,顺手刷新;应答要求客户端补充输入(MRTR)时按不支持处理为错误。

## OAuth 2.1

- 仅对未配置 `Authorization` 头的 http server、且配置了令牌文件(`~/.eicode/mcp-auth.json`,0600,原子写)时启用。
- 包装 SDK 的授权码处理器(PKCE、动态客户端注册、元数据发现):`Authorize` 只在 `/mcp login <server>` 发起的那次连接放行(显示并打开授权链接,本地 `127.0.0.1` 回调收授权码,等 5 分钟),其余 401 直接归为「需要登录」——启动过程永不弹浏览器。
- 令牌与动态注册结果(在 SDK 交出令牌源的钩子里抓 `oauth2.Config`)按 server 持久化,重启后用 `InitialTokenSource` 续用并自动刷新;`/mcp logout` 清除并断开。已知限制:SDK 不暴露注册结果,重新登录会再注册一次。

## 目录、命名与调用

- 目录项:`Name`(server 侧原名)、`Title`、`Description`、`InputSchema`(原始 JSON)、`ReadOnly`(annotations.readOnlyHint,服务端自报、不可信)、`Destructive`(destructiveHint,缺省 true);server 级:`Instructions`、自报名称与版本、配置 `description`;`Summary()` 取配置 description 首行,否则 instructions 首行。
- eicode 侧工具名 `mcp__<server>__<tool>`(server 名净化为标识符),超过 64 字符时截断工具部分并加稳定哈希后缀;`Resolve` 由 eicode 侧名反查 server 与原名。
- `Tools(info)` 把 `exposure: direct` 的 server 打包成 `tool.Tool`:`Validate` 用 `tool.CheckArgs` 预检,`Execute` 走 `Call`;元数据取自标注(只有只读标注的可并发、可在 plan 档用)。
- 结果映射:文本块拼接;图片解码后进入 `Result.Images` 并写一份临时副本(0600,缺省 `os.TempDir()/eicode/images/`),文本里对每张图有一行 `[image: <类型>, <大小>, saved to <路径>]`;上限:每张 ≤5 MB、每次结果 ≤20 张且总量 ≤16 MB,超出的换成 `[image omitted: <原因>]`;音频、二进制资源以占位符表示;没有文本块时输出 `structuredContent` 的 JSON;`isError` 透传为失败。之后文本走 Registry 的统一截断/落盘。直连工具的 `Tools()` 把 `Images` 一并放进 `Output`。
