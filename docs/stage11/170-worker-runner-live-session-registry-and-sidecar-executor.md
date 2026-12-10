# 分片 170：Worker 活跃会话登记表与独立只读旁路执行器（`internal/worker/runner`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [sidecar-ask-native-fork-design.md](./sidecar-ask-native-fork-design.md)（尤其 D2、D4、D6、D7）。
> **前置依赖**：`168`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 在 `internal/session/runner.go` 的 `WorkConfig` 与 `QCConfig` 中新增可选回调 `OnSessionOpened func(sessionID string, caps harnessruntime.Capabilities)`：每当 `retryExec.OpenWithRetry` 成功打开（或重开）会话后，立即读取 `cfg.Opener.Capabilities()` 并回调，使上层能在首轮 `RunTurn` 开始前即刻登记活跃会话元数据（**严禁**修改 `harnessruntime.Event` 或 `daemon.LogEvent`）。
  2. 在 `internal/worker/runner` 新增线程安全的活跃会话元数据登记表 **`LiveSessionRegistry`**（归属于每次 `WorkerRunner.Run(ctx, req NodeExecutionRequest)`）：
     - 每当 `work` 或 `qc` 阶段 `OnSessionOpened` 触发，登记该角色的 `LiveSessionRecord`（明确区分 **`HostSessionStoreDir`**（宿主机 `workStoreDir`/`qcStoreDir`）、**`HostWorkspaceDir`**（开启 `container_nesting` 时取 `workWorkspaceDir = nesting.WorkDir()`，绝不取 `trusted-repo`）与 **`WorkingDirectory`**（容器内固定 `"/workspace"`；Host Work 为 `workWorkspaceDir`；Host QC 为该轮克隆 `<execRoot>/qc-workspace-r<round>`，保证 Claude `<cwd-hash>` 100% 命中），以及 `Role`、`SessionID`、`SupportsSessionFork`、`HarnessName`、`HarnessDir`、`Model`、`Profile`、`ReasoningEffort`、`Provider`、`HarnessEnv`、`HarnessOptionsJSON`、`Sandbox`、`ExecRoot`、`ArtifactsDir`、`ImportsDir`、`BundleDir`）；
     - 同步跟踪当前活跃角色 `ActiveRole`；**Stage 10 `duo_review` 仲裁专家会话（`expert1`/`expert2`）严禁登记到 `LiveSessionRegistry`，且不得覆盖 `ActiveRole = "qc"`**；
     - 暴露只读查询方法 `Snapshot()` 与 `Resolve(role string) (LiveSessionRecord, error)`（`role == ""` 取当前活跃角色；指定 `work`/`qc` 时按角色查找，找不到返回 `ErrSidecarSessionNotFound`）。
  3. 新增 **`SidecarExecutor`** 与 **`SidecarSession`** 抽象：
     - **容器模式**：直接复用既有 `ContainerSessionLauncher`（`SessionLaunchRequest.NodeContainer = nil` 独立单会话容器路径，底层经 `harnessruntime.NewContainerOpener` 启动轻量只读旁路容器，严禁修改 `NodeContainerSpec`）：
       - 构造旁路 `Sandbox` 副本时**显式令 `ContainerNesting = nil`**，且 `SessionMountLayout.AllocatedDevices = nil`、`NestingStorageVolume = ""`（只读旁路绝不拉起第二个 DinD 嵌套引擎 sidecar，亦不争抢主容器租用的物理 GPU CDI 设备）；
       - `/workspace` 以 `:ro` 只读挂载 `rec.HostWorkspaceDir`（`ReadOnlyWorkspace = true`）；
       - `/.sofa/artifacts`（`ReadOnlyArtifacts = true`）、`/.sofa/imports`、`/.sofa/bundle`、`/.sofa/harness` 全部 `:ro` 只读挂载；
       - `/.sofa/session-store` 挂载 `rec.HostSessionStoreDir`（`:rw`），且传给旁路容器的 `OpenSessionRequest.SessionStoreDirectory` **固定为 `"/.sofa/session-store"`**（**不是**共享容器的 `/.sofa/session-store/work`）、`WorkingDirectory` **固定为 `"/workspace"`**；
       - 插件通信通道直接委托 `harnessruntime.NewContainerRunnerFunc` 按 `sandboxruntime.RequiresTCPPluginTransport(hostOS, sandbox.Runtime)` 自动选择（常规 Linux 容器走独立临时目录 UDS；非 Linux 宿主机及 Linux `katacontainer` 隔离内核自动走独立随机回环端口 `-p 127.0.0.1::19500`）；
     - **Host 模式（`sandbox.runtime == "host"`）**：在宿主机拉起旁路插件进程，子进程 `baseEnv` 额外注入 **`GIT_OPTIONAL_LOCKS=0`**（防止只读 `git status`/`git diff` 生成 `.git/index.lock` 触发 `hostQC.verifyIsolation()` 误报篡改），传 `SessionStoreDirectory = rec.HostSessionStoreDir` 与 `WorkingDirectory = rec.WorkingDirectory`，`PreToolUseHook` 按 `rec.HarnessName` 分支执行双保险拦截：
       - 对 **`claude`**（及其他具备内置只读文件工具的 Harness）：严格执行 `session.IsReadOnlyBuiltInTool(toolName)` 白名单硬拦截，拒绝一切写工具、`Bash` 与子 Agent 工具；
       - 对 **`codex`**：显式硬拦截 `apply_patch` / `fileChange` 及一切非 `shell`/`Bash` 写工具，放行 `shell`/`Bash` 交由 Codex 自身 `PermissionMode = "read_only"`（原生 `sandbox = "read-only"` OS 沙箱）实施内核级只读隔离；
     - 两种模式下均固定：`PermissionMode = "read_only"`、`ForkFromSessionID = rec.SessionID`、`HostTools = nil`（零 `sofa_*` / `go_tool` / `external_tool`）、`MCPServers = nil`、完全复用源会话 `(Model, Profile, ReasoningEffort, Provider, HarnessEnv, HarnessOptionsJSON)`；
     - 注入简洁的旁路只读系统提示词；`Close(ctx)` 负责 `CloseSession` + 关闭插件客户端 + 强制移除独立旁路容器（幂等、防泄漏）。
  4. `NodeExecutionRequest` 新增可选字段 `LiveSessions *LiveSessionRegistry` 供上层 `WorkerDaemon` 注入。
- **严禁触碰的禁区**：
  - 严禁修改 `NodeContainerSpec` 既有字段与主节点共享容器启动参数；
  - 严禁触碰 `internal/worker/daemon/**`（留给 `171`）、`internal/actor/**`、`internal/server/**`、`web/**`；
  - 严禁向 `wontonsched` 申请或释放槽位。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/session/gates.go` | 导出 `IsReadOnlyBuiltInTool(toolName string) bool`（封装既有 `isReadOnlyBuiltInTool`） |
| Modify | `internal/session/runner.go` | `WorkConfig` / `QCConfig` 增加可选 `OnSessionOpened func(sessionID string, caps harnessruntime.Capabilities)` 并在 `OpenWithRetry` 成功后立即回调 |
| Create | `internal/worker/runner/sidecar_registry.go` | `LiveSessionRecord`、`LiveSessionRegistry`、`ErrSidecarSessionNotFound`、`ErrSidecarUnsupported` |
| Create | `internal/worker/runner/sidecar_executor.go` | `SidecarSession`、`SidecarExecutor`、独立 `:ro` 容器构建（`/.sofa/session-store` 映射）、Host 按 Harness 分支门禁 + `GIT_OPTIONAL_LOCKS=0`、只读系统提示词与幂等清理 |
| Modify | `internal/worker/runner/worker_runner.go` | `NodeExecutionRequest` 增加 `LiveSessions *LiveSessionRegistry`；在 `work`/`qc`（排除 `duo_review` 专家）`OnSessionOpened` 中实时登记并更新 `ActiveRole` |
| Create | `internal/worker/runner/sidecar_executor_test.go` | 覆盖 `:ro` 挂载规格、`/.sofa/session-store` 路径、零 `host_tools` / 空 `mcp_servers`、`ForkFromSessionID` 透传、Claude vs Codex Host 门禁分支、`GIT_OPTIONAL_LOCKS=0`、`SupportsSessionFork == false` 零容器快速失败与幂等 `Close` |

---

## 3. 核心契约与验收标准

1. **挂载只读与路径对齐红线单测**：显式断言容器模式下 `/workspace`、`/.sofa/artifacts`、`/.sofa/imports`、`/.sofa/harness` 均为 `ReadOnly == true`，`OpenSessionRequest.SessionStoreDirectory == "/.sofa/session-store"`、`WorkingDirectory == "/workspace"`、`HostTools` 为空、`MCPServers` 为空、`PermissionMode == "read_only"`、`ForkFromSessionID == source.SessionID`。
2. **不支持快速失败**：当源会话 `SupportsSessionFork == false` 时，`SidecarExecutor.Open` 在**启动旁路容器之前**直接返回 `ErrSidecarUnsupported`（零容器启动开销）。
3. **测试验证**：`gofmt` + `go vet ./...` + `go test ./internal/session/... ./internal/worker/runner/... -count=1` + 全仓 `go test ./... -count=1` 全绿。
