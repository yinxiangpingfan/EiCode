---
id: eicode-worktree
parent: eicode-arch
type: module-design
title: Git Worktree 隔离
status: active
depends-on: [eicode-store]
tags: [worktree, isolation, git]
---

# Git Worktree 隔离(internal/worktree)

基于原生 `git worktree` 的仓库内零污染隔离工作区管理：创建/进入、两层初始化配置、Git Hooks 适配、元数据心跳与文件锁、状态核验以及显式退出与惰性过期清理。运行时各组件的目录联动切换由 `cmd/eicode` 协调，本包不依赖业务运行时。

## 边界

- 拥有：主仓库锚点解析（`git rev-parse --git-common-dir`）、名称白名单与路径遍历校验、自动短名生成、禁止嵌套校验、`.git/info/exclude` 幂等保护、`worktree.yaml` 两层解析与合并、`copy`/`symlink`/`post_create` 初始化、相对路径 `core.hooksPath` 兼容、`.meta/<name>.json` 元数据心跳与 `.meta/<name>.lock` 跨进程独占锁、dirty/ahead 状态检查、删除/保留/仅删目录保分支与五条件惰性清理。
- 依赖：标准库、`gopkg.in/yaml.v3`、`internal/filelock`、`internal/logx`。不 import `agent`/`tui`/`perm`/`hook`/`store`/`memory`/`instructions`/`command`。
- 不做：调用 `os.Chdir`；非 Git 目录拷贝模拟；嵌套 Worktree；自动 merge/rebase/commit；驱动权限/Hook/指令缓存切换（由 `cmd/eicode` 的 `applyWorkspace` 负责）。

## 磁盘布局与安全约束

以主仓库根目录（`<main_repo>`）为锚点：

```text
<main_repo>/
  .git/info/exclude              # 幂等确保含 ".eicode/worktrees/"，绝不修改 .gitignore
  .eicode/
    worktree.yaml                # 项目级初始化与清理配置（可提交共享）
    worktrees/
      .meta/
        <name>.json              # 元数据（name/path/branch/base_commit/original_branch/created_at/last_active_at/created_by）
        <name>.lock              # 进程级非阻塞独占锁（internal/filelock）
      <name>/                    # Git Worktree 目录（分支 eicode/<name>）
```

- **元数据外置与生命周期**：`.meta/` 位于 Worktree 目录外，确保新建 Worktree 的 `git status --porcelain` 天然干净。进入、`--resume`/`/resume` 恢复以及每次用户轮完成（`TurnDone`）时原子刷新 `.meta/<name>.json` 中的 `last_active_at`；切入或恢复 Worktree 后对 `.meta/<name>.lock` 持有非阻塞独占锁贯穿整个使用期间，仅在显式离开该 Worktree、切到另一会话或进程退出时释放。
- **名称白名单**：省略名称时自动生成唯一短名 `wt-<yymmdd>-<4位随机十六进制>`。显式名称须匹配 `^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`，显式拒绝 `.`、`..`、任意包含 `..`、以 `.` 或 `-` 开头、含 `/` `\` 或控制字符以及保留名 `.meta`；拼接后用 `filepath.Rel` 与 `EvalSymlinks` 二次确认未逃出 `<main_repo>/.eicode/worktrees/`。
- **分支与嵌套**：分支名固定 `eicode/<name>`，创建前经 `git check-ref-format --branch` 校验；已在托管或外部 Worktree 中时拒绝再建子 Worktree。

## 子任务隔离

子任务可从派发时父 Worktree 的 HEAD 创建独立 detached Worktree，并复制有界的已暂存、未暂存跟踪变更，不带未跟踪文件。创建或复制失败时不在父目录代跑。结束时只清理能核实未产生改动及新提交的 Worktree；其他结果报告保留路径。隔离任务不会切换主会话目录，也不会自动合入父工作树。

## 两层配置与环境初始化（`worktree.yaml`）

- 用户级 `~/.eicode/worktree.yaml`，项目级 `<main_repo>/.eicode/worktree.yaml`。
- 结构：`copy: []string`、`symlink: []string`、`post_create: [{cmd, timeout}]`（缺省 60s，上限 600s）、`cleanup: {stale_days}`（缺省 7，0 关闭自动清理）。
- 合并：`copy`/`symlink` 两层并集去重（用户级在前）；`cleanup.stale_days` 项目级显式设置覆盖用户级；用户级 `post_create` 始终执行，**项目级 `post_create` 仅在主仓库已 `/trust` 时执行**，未信任时跳过并返回提示。
- **配置错误处理**：任一层 `worktree.yaml` 解析或校验失败时，整份跳过该出错文件（绝不采用其部分已解析配置）、保留另一有效层，并向界面或 stderr 报告具体错误原因后继续执行基础 Worktree 创建。
- 路径安全：`copy`/`symlink` 仅允许相对路径且 `filepath.Clean` 后不以 `..` 开头；源不存在静默跳过；目标已被 Git 追踪（已存在）时跳过并告警；`copy` 拒绝指向仓库外的符号链接。
- `post_create` 在 `cmd.Dir = wtPath` 下经 `bash -c` 执行，注入 `EICODE_WORKTREE_NAME`、`EICODE_WORKTREE_PATH`、`EICODE_MAIN_REPO`；单条失败记告警但不销毁 Worktree。
- Git Hooks 兼容：若主仓库 `core.hooksPath` 为相对路径且在新 Worktree 中不存在，开启 `extensions.worktreeConfig` 并在该 Worktree 写入 `git config --worktree core.hooksPath <主仓库绝对路径>`（旧 Git 降级告警）。

## 退出清理与惰性过期清理

- 状态检查：`git status --porcelain`（dirty）与 `git rev-list --count <base_commit>..HEAD`（ahead）；当 `base_commit` 为空或无法计算时标记 `AheadUnknown`，保守视为存在改动并禁止自动清理。
- **复用已有分支时的基线推导**：同名重入已保留分支（新建目录检出既有 `eicode/<name>` 分支）时，优先沿用原元数据中已验证存在的 `base_commit`；若元数据已清除（如先前选择 `b` 仅删目录保分支），仅当主仓库当前检出的是已验证的持久本地分支（非 detached HEAD 且非目标分支本身）时才取主仓库该分支与目标分支的 `merge-base` 作为基线；主仓库处于 detached HEAD 或无法验证基线时一律留空（触发 `AheadUnknown`），禁止自动删除该分支。
- 退出动作枚举：`Exit` 处理当前活跃 Worktree，支持 `removed`（`git worktree remove` + 删分支 + 删 `.meta/<name>.json`）、`kept`（仅释放锁并保留目录与分支）、`branch_kept`（删目录与元数据，保留分支；当目录处于 `detached HEAD` 无关联分支时拒绝 `branch_kept`，避免独有提交失去唯一引用）。
- **删除目标以实际检出为准**：`removed` 的分支删除目标是删目录前经 Git 核验的**实际检出分支**（与确认卡展示一致），`detached HEAD` 时跳过分支删除，绝不用元数据或进入时记录的分支名。
- **分支删除同时强制原子 SHA 比较与 Git 占用保护**：`update-ref -d <ref> <sha>` 提供原子的比较删除（当且仅当分支仍指向已确认提交才删除，彻底消除核验与删除之间被外部 Git 推进的窗口），但不检查占用；`branch -D` 有占用保护却不校验 SHA。因此把两种保证拆开各自强制：先做**占用预检**——`git worktree list --porcelain` 覆盖附着检出，再扫描 `<git-common-dir>/BISECT_START|BISECT_NAMES` 与 `<git-common-dir>/worktrees/<id>/BISECT_*` 覆盖 bisect（bisect 一旦启动 Worktree 即变为 detached，porcelain 看不到分支名，但 Git 自身通过这些文件拒绝删除）；预检通过后执行**原子比较删除**。任一失败一律保留分支并返回 `ErrBranchMoved`（`/wt exit` 按 `branch_kept` 部分结果落盘与提示；`/wt remove` 视为部分成功，提示目录已删、分支已保留）。绝不使用无 SHA 校验的 `branch -D`，也绝不跳过占用预检直接 `update-ref -d`。
- **退出/删除目标以确认快照为准**：`/wt exit`、`exit_worktree` 与 `/wt remove` 的确认卡记录经 Git 核验的 `(branch, head)`；执行前在 Manager 锁内重新核验，任一不一致（如 `d` 与 `y` 之间切了分支或落地新提交）返回 `ErrTargetChanged` 且不执行任何删除。**已核验的快照贯穿整个删除路径**：`exitLocked` 删目录前再次复核并与快照比对，分支删除的 CAS 操作数固定为快照中的 head，绝不在中途重新读取并采用新值。TUI 与工具协调层在 `ErrTargetChanged` 后用**最新状态**（提交数、未追踪文件等，决定 `b` 是否需二次确认）刷新快照并重新弹卡展示新旧目标，用新卡确认的快照执行；工具侧最多重新确认 5 次后中止。无卡的自动清理以清理前的即时快照为前置条件；采集不到 HEAD 时拒绝生成破坏性确认卡。协调层以显式 `mustVerify` 区分"无快照退出"（`Shutdown` 等无卡路径）与"必须校验的退出"，必须校验而快照为空时直接拒绝，绝不把空快照当成无需校验。目录已被外部删除但分支残留时，分支提交未经核验，`InspectTarget` 强制弹卡且非 force 删除一律拒绝。
- **惰性清理的 ahead 检查与删除操作数绑定同一 SHA**：`Prune` 先读 HEAD，再用这个精确 SHA（而非隐式 `HEAD`）计算 ahead；读取后 HEAD 被推进或切到其他分支时跳过本次清理，绝不把未经检查的新提交当作删除依据。
- **显式删除非活跃 Worktree（`InspectTarget` / `RemoveVerified`，供 `/worktree remove <name>`）**：
  - **跨进程锁前置核验**：`InspectTarget` 通过非阻塞文件锁检测占用；目标当前活跃或被他进程锁定时直接拒绝。
  - **额外强制确认条件**：除工作区有未提交改动、领先提交或 `AheadUnknown` 外，若目录内当前检出并非托管分支 `eicode/<name>`（含用户手动切入的普通本地分支与 `detached HEAD`，即使工作区干净且与基线同提交），一律禁止非强制自动清理并强制进入人工确认。
  - **可删除的分支口径**：确认快照与删除执行均以 `git worktree list --porcelain` 核验到的**实际检出分支**为准——选择 `removed`（强制删除 `d` + `y`）时删除目录并删除该实际检出分支（包括用户切入的非 `eicode/<name>` 普通分支）；处于 `detached HEAD` 时禁用 `branch_kept`（`b`），仅允许保留或强制仅删目录（不删分支）。
  - **目标防漂移校验（`ErrTargetChanged`）**：`InspectTarget` 采集 `(branch, head)` 快照（实际检出分支名与 Git `HEAD` 提交 ID）；`RemoveVerified` 在持有 `.meta/<name>.lock` 独占锁后复核实际分支名与 `HEAD` 提交 ID，任一变化（切分支、同分支新增提交或重写历史）均返回 `ErrTargetChanged` 并中止删除，由调用方刷新快照重新确认。
- 惰性清理（启动后台快速扫描与 `/worktree prune`）：**五条硬条件全部满足**才删除（缺一跳过）：
  1. `stale_days > 0` 且 `now - last_active_at > stale_days * 24h`；
  2. 能非阻塞获取 `.meta/<name>.lock` 独占锁；
  3. 目录内实际检出的是托管分支 `eicode/<name>`（用户切入的普通分支与 `detached HEAD` 一律跳过，因其提交可能失去唯一引用）；
  4. `git status --porcelain` 为空；
  5. `git rev-list --count <base_commit>..HEAD == 0` 且基线已知（`AheadUnknown` 跳过）。
- 惰性清理只会删除托管分支 `eicode/<name>`，绝不按元数据里记录的分支名删分支，避免元数据漂移后误删用户分支。
- 清理完毕顺带执行 `git worktree prune` 回收失效管理引用；单条失败仅记日志不阻塞启动。

## 测试

- `internal/worktree/worktree_test.go`：名称白名单与路径遍历向量、`.git/info/exclude` 幂等与不改 `.gitignore`、两层 `worktree.yaml` 合并与未信任跳过项目 `post_create`、真实 `git init` 仓库的创建/进入/copy/symlink/相对 `core.hooksPath`/禁止嵌套/退出三策略（`removed`/`kept`/`branch_kept`）/惰性清理五条件逐一破坏验证。
