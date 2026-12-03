---
id: eicode-perm
parent: eicode-arch
type: module-design
title: 权限引擎
status: active
depends-on: [eicode-tool, eicode-prompts]
---

# 权限引擎(internal/perm)

纵深防御的工具权限机制:档位、三层规则、危险命令集、工作区硬沙箱与 HITL 审批。
判定链权威定义见下;调研依据(opencode v2 / ZCode / Claude Code / Codex / Gemini CLI
横评)与决策过程见 task-spec 存档期间的对话记录,结论已固化进本 SPEC。

## 边界

- 拥有:Mode(plan/default/strict/yolo)、Decision(kind+ruleID+reason+options+提议规则)、
  Rule{Tool,Pattern,Effect}、三层规则加载(含目录信任门槛)、「始终允许」写入、
  内置危险命令集(deny/confirm 两级)、工作区沙箱 validatePath、Engine.Evaluate。
- 依赖:tool(仅受限校验导出 CheckPlanCommand/SplitPipeline)、prompts(模型面文案)。
  不依赖 agent/tui/store;agent 持引擎并在派发前判定。
- 不做:OS 级沙箱(Seatbelt/landlock,Codex 路线,后续日程)、MCP 连接与元信息的来源
  (cmd 经 `SetToolMeta` 注入:只读标注、所属 server、auto_approve)、审批 UI(在 TUI)、
  hook 规则的求值与执行(在 `eicode-hook`;hook 只能追加 deny,由 agent 在本链返回非 deny 之后、
  弹审批之前调用,见下)。

## 判定链(Engine.Evaluate 单次顺序执行)

0. **plan 档 bash 前置终局判定**:CheckPlanCommand 过 → 放行(PlanBash=true,走受限执行);
   不过 → 拒绝(ruleID=mode.plan.deny,文案与受限 bash 原生一致)。**先于危险分级**——
   审批不能解除 Plan 只读;ZCode「guarded+Plan 修补」的前车之鉴。
1. 内置危险 deny 集(仅 bash)→ 拒绝(终局)。**yolo 也不越过,任何层 allow 不可覆盖**
   (与 opencode 一致;ZCode yolo 无视 deny 是其争议点)。
1b. 工作区沙箱(仅文件类工具 read/write/edit/glob/grep)→ 越界拒绝(终局)。
2. 用户 deny 规则:local → project → user,任何层命中即拒(终局)。
3. 内置危险单次确认集(仅 bash)→ 询问(OptionsOnceOnly,仅 [y]/[n],无「始终允许」)。
   yolo 下仍生效(唯一能穿透 yolo 的询问)。
4. 档位闸门:plan 非只读拒绝终局;yolo 放行(覆盖 ask/allow 规则,deny 已在前);
   strict 非只读→询问基线;default 工作区内文件放行、bash 询问;未知工具保守询问;
   MCP 工具按注入的元信息分类——readOnlyHint 只用于 plan 档放行,default/strict 一律询问基线
   (标注是服务端自报的,不可信);通道工具(codemode)plan 放行、基线不询问。基线缓存不返回。
5. ask 规则:local → project → user 首个命中层询问,仅本次允许或拒绝。allow 规则不能覆盖显式 ask。
5b. `auto_approve` 的 MCP server:default 档放行其全部工具(ruleID `mcp.auto_approve.<server>`);显式 deny/ask 规则已在前生效。
6. allow 规则:local → project → user 首个命中层放行。
7. 未命中 → 采用 ④ 基线。

**Hook 拒绝的位置**:`eicode-agent` 在本链返回 Allow 或 Ask 后调用 `eicode-hook` 的 pre_tool_use
规则,任一规则 `reject` 即以 `hook.<id>` 拒绝并回灌拼接原因,不再弹审批;本链返回 Deny 的调用
不触发 hook。hook 只能追加 deny,不能放行或解除审批,下列不变式不受影响。

档位由 TUI 会话内 `/mode` 切换、不持久化;启动档位取用户级 permissions.yaml 的 mode。

## 危险命令集(建立在词法切分上,非正则黑名单)

- **deny 级**(无日常合法用途):管道进解释器的远程下载即执行(curl/wget | sh/bash/python…,
  含整串兜底)、fork 炸弹、`rm -rf` 系统绝对路径(/、/usr、/etc、~ 等)、`dd of=/dev/…`、
  mkfs*、递归 chmod 系统路径、`> /dev/sd…` 整串兜底。
- **confirm 级**(危险但常用):sudo、`rm -rf <相对路径>`、git push --force/-f、
  git reset --hard、git clean -f…、npm/pnpm/yarn/bun 全局安装。切分失败(含 `~` 等字符)
  时按整串正则保守识别。
- 拆分复用 tool.SplitPipeline(受限 bash 词法切分);解析不安全时 deny/ask 允许整串匹配,
  **allow 不做整串兜底**(宁可走基线询问)。

## 三层规则与信任门槛

- 文件:local `<项目根>/.eicode/permissions.local.yaml`(最高;「始终允许」自动写入,不提交)
  → project `.eicode/permissions.yaml`(可提交共享)→ user `~/.eicode/permissions.yaml`
  (mode + sandbox.extra_roots + 兜底规则)。结构 `{mode, sandbox:{extra_roots}, rules:[{tool,pattern,effect}]}`。
- **无会话级配置、无内存记忆**;卡片三键:本次 / 始终(写 local)/ 拒绝。
- 信任门槛:项目内两层首次生效前需目录信任(标记 `~/.eicode/projects/<cwd编码>/trusted`,
  TUI `/trust` 命令或状态提示);未信任前项目内两层整体忽略、用户级照常——防恶意 repo
  预置 local allow 提权。「始终允许」是显式信任动作,写入时无条件落标记(幂等)。
  `Engine.Trusted()` 报告标记是否存在:项目级 `.eicode/mcp.yaml` 也以它为门槛(见 `eicode-mcp`)。
  `Engine.Summaries()` 为 TUI `/permissions` 提供三层状态。
  `Loaded` 表示上次加载时解析成功且通过信任门槛(规则可为空),`Rules` 为当时生效的规则数。
  `Exists` 反映文件当前是否存在。加载后新建或删除文件需重载才改变 `Loaded` 和 `Rules`。
  当前无信任标记时,存在但未加载的项目内文件报为 `Ignored`(包括启动后新增的文件),
  `/trust` 写入标记并重载。
- 层内后写覆盖先写;deny 三层都扫,ask/allow 按 local → project → user 首个命中层。
- 模式匹配:前缀形 `git status *`(subject==prefix 或 startsWith(prefix+" "));
  路径形含 `**`/`*`/`?` 分段通配;否则逐字相等;`tool: "*"` 通配所有工具;工具字段的尾部 `*`
  是工具名前缀通配(`mcp__grafana__*` 覆盖该 server 的全部工具)。没有判定主体的调用
  (MCP 工具的参数里没有 command/path/pattern)只匹配 `pattern: "*"` 的规则。
- bash 按子命令判定:deny/ask 命中任一子命令即中;**allow 须覆盖每个非只读子命令**
  (只读子命令免检但须至少一段命中规则)。

## 工作区沙箱(validatePath,用户设计)

- 允许根 = 项目根(resolveSymlinks 后)+ `os.TempDir()` + 三层 `sandbox.extra_roots` 并集
  (相对路径以项目根为基准)。双默认根含 temp:编译类临时文件需要。
- 判定:绝对路径化 → 符号链接解析(目标不存在回退解析最近存在祖先再拼回,覆盖新建文件)
  → 按路径段前缀比较(`real==root || startsWith(root+"/")`,防 `/a/b2` 误配 `/a/b`)。
- 越界 = 终局拒绝,文案带加白方式提示,不弹审批;「始终允许」不用于路径(跨目录走配置)。
- glob 取首个通配符前的静态基目录;grep 无 path 视为 cwd。bash 不做路径检查
  (主体是命令文本),由档位询问与危险集兜底。
- 只读根(`Engine.AddReadOnlyRoot`):只对 read/glob/grep 开放的目录,写工具仍按越界拒绝;
  用于工具结果落盘目录,规则重载后保留。
- **Worktree 切换(`Engine.Rebind`)**:进出托管 Worktree 时通过 `Rebind(cwd, projectDir, keepTrust)` 逻辑切换工作区与项目级规则路径,不调用 `os.Chdir`:重建沙箱根到新 `cwd`(保留既有的 `readOnlyRoots` 与系统 temp 根),重载新目录的 `.eicode/permissions*.yaml`;托管 Worktree 传入 `keepTrust=true` 以保持信任标记路径锚定主仓库 `ProjectDir(mainKey)/trusted`,自动继承主仓库 `/trust`。
- **Worktree 工具归类**:`enter_worktree` 与 `exit_worktree` 属于非只读、非文件、非通道工具——`plan` 档直接拒绝,`default`/`strict` 档基线询问(`OptionsOnceOnly`),`yolo` 档放行,同样受 `permissions.yaml` 的 deny/ask/allow 与 hook `pre_tool_use` 管控。

## 审批契约(与 agent/TUI 的接口)

- Decision.Kind=Ask 时 agent 发 EventApprovalAsk(带 ID/主体摘要/ruleID/reason/Options)
  并挂起该工具(select 应答/ctx 取消);同批其余工具照常。
- 审批总是提供本次允许和拒绝。只有普通 Bash 的档位基线询问,且拟保存的命令规则确实匹配本次调用时,才额外提供「始终允许」。`strict` 的写文件基线询问不生成永久规则。
- 应答校验、永久规则保存失败时的处理与取消契约见 `eicode-agent`。
- 每次判定的 ruleID+reason 随 ToolEnd 展示并经 ToolResult 落会话 JSONL(决策证据,
  blockJSON 的 perm_rule/perm_reason 字段)。

## 不变式

- deny 不可越过:内置 deny 集与任何层显式 deny 排在档位、allow、记忆之前,且后三者
  无法触达已终局的拒绝。
- plan 只读不可解除:plan 档 bash 白名单与非只读拒绝均为终局,先于危险分级与规则。
- MCP 工具的询问基线不被服务端自报的标注解除;`auto_approve` 不会越过显式 deny/ask 规则。
- 「始终允许」永不产生 deny 覆盖(写的是 allow 规则,排在第 6 步)。
- Engine 无状态判定(档位随调用传入);WriteAlways/Trust 后必须 Reload。

## 测试

- perm_test.go:判定链顺序(plan 终局/危险 deny 各档/确认级 user-once/沙箱边界与
  symlink 逃逸/三层优先级/信任门槛/WriteAlways 生效/档位基线);mcp_test.go:MCP 基线、
  auto_approve 与显式规则的关系、通道工具、server 通配与无主体匹配、Trusted 标记。
- agent react_test.go:审批闭环(询问→应答→执行→证据)、拒绝回灌与级联。
- store session_test.go:perm_rule 决策证据 JSONL 往返。
- 已知测试陷阱:macOS 临时目录都在系统 temp 根内,沙箱越界用例须直构 Sandbox 并
  覆盖 temp 根(见 TestSandboxHardBoundary 注释)。
