# 分片 288b：`sofa` `SandboxEngine` 与 `scratch_dir` 切流至宿主托管 Sandbox RPC（`sofa.merge.v1` 零本地 CLI + `sofa.worker.v1` 沙箱切流）

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§3.1–§3.3）与前置分片 [283b-generalize-managed-container-spec-and-roles.md](./283b-generalize-managed-container-spec-and-roles.md)、[284-generalize-sandbox-exec-and-extract-gatekeeper.md](./284-generalize-sandbox-exec-and-extract-gatekeeper.md)、[286d-task-sandbox-manager-and-worker-wiring.md](./286d-task-sandbox-manager-and-worker-wiring.md)、[288a-sofa-executor-v2-interact-and-canonical-proto.md](./288a-sofa-executor-v2-interact-and-canonical-proto.md)。
> **所属阶段**：Stage 17 Track B（`sofa` 宿主沙箱切流第 2 片：将 `SofaMergeTaskExecutor` 与 `SofaWorkerExecutor` 的 `SandboxEngine`/`StartManagedContainer`/`RunCommands`/`ToolExecFactory`/`TempRoot`/`BundleDir`/插件缓存切至 `rt.Sandboxes()` 与 `scratch_dir`；`ContainerSessionLauncher`/`SidecarExecutor` 的 `go-plugin` 运行器切流由紧邻收官片 `288c` 独立完成）
> **前置依赖**：`283b`、`284`、`286d`、`288a`。
> **工作量预算**：`C=4, B=2 (internal/worker/runner ↔ executor.SandboxManager + sandboxruntime.Engine/VolumeManager), L=3 (sofa_worker_executor.go(3,357) + sofa_merge_executor.go(400) = 3,757 LOC + 新增 sandbox_rpc_engine.go(~340) 与 sandbox_rpc_mounts.go(~180)), S=3 (部分启动回滚、host 懒初始化与清理、RequireCleanWorktree 快照恢复与挂载牢笼), G=0 => SWU=12`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **实现 `ManagedContainerSpec`/`CommandBatchSpec` 至 `SandboxManager` 的完整失败封闭翻译（`internal/worker/runner/sandbox_rpc_mounts.go`）**：
     - **挂载转换（对齐 `283b`/`286a`/`286c`）**：
       - 汇总 `ManagedContainerSpec` 全部挂载源：`sandboxruntime.ComputeWorkspaceMounts(spec.HostWorkspaceDir, spec.ReadOnlyWorkspace, spec.WritablePaths)`（完整保留 `/workspace:ro` + 可写子挂载 + 尾部 `/workspace/.git:ro`）、`SystemMounts`、`RoleMounts`、`Sandbox.Mounts`，以及当 `!spec.PublishPluginPort && spec.PluginSocketDir != ""` 时挂载 `spec.PluginSocketDir -> sandboxruntime.ContainerPluginDirForRoot(spec.ContainerRoot)`；
       - 每条挂载按以下确定性规则转为 `executor.ContainerMount`：
         1. 若源路径带有显式 `named:<mount_name>` 前缀或命中可选 `NamedMountPaths[src] -> mount_name` 映射表，**必须校验 `mount_name ∈ sb.Capabilities().NamedHostMounts`** 并强制 `ReadOnly: true` 输出 `NamedMount`；
         2. 否则经 `filepath.Rel(scratchDir, src)` 校验其严格位于 `sb.Capabilities().ScratchDir` 之下（无 `..` 逃逸），转为相对 POSIX 路径 `HostSubpath`；
         3. 其余任意落在 `scratch_dir` 之外且未命中授权 `NamedHostMounts` 的宿主机绝对路径**失败封闭报错**；
     - **资源、端口与环境变量映射（对齐 `283b`/`286a` 精确字段名）**：
       - 将 `Sandbox.Resources`（`CPUs`/`Memory`）转为 `SandboxResources.{MilliCPU, MemoryBytes}`，将 `spec.AllocatedDevices` 的设备 ID 写入 `SandboxResources.Devices`；
       - 若 `spec.PublishPluginPort` 为真，将 `sandboxruntime.ContainerPluginPort`（`19500`）与 `spec.ExtraPluginPorts` 合并去重写入 `CreateContainerRequest.ExposePorts`；启动后从 `executor.ContainerStartResult.ForwardedPorts` 精确回填 `ManagedContainerHandle.{ContainerName: spec.ContainerName, HostPluginPort, ExtraHostPluginPorts}`；
       - 设置 `WorkingDir`（空时默认 `sandboxruntime.DefaultContainerWorkingDir`）、`Entrypoint`（沿用 `spec.Entrypoint`，空则 `"/bin/sh"`，配合 `-c NodeContainerBlockingScript`）、`Env`（`HOME`/`TMPDIR=/tmp`/`GIT_OPTIONAL_LOCKS=0` 与 `spec.Env` 合并）及 `UseLLMProxy: e.useLLMProxy`。
  2. **实现基于 `executor.SandboxManager` 的 `sandboxRPCEngine`（`Engine` + `StreamingEngine` + `VolumeManager`，`internal/worker/runner/sandbox_rpc_engine.go`）**：
     - 构造 `newSandboxRPCEngine(sb, gitAdapter, useLLMProxy, opts)`，实现 `var _ sandboxruntime.Engine = (*sandboxRPCEngine)(nil)`、`var _ sandboxruntime.StreamingEngine = (*sandboxRPCEngine)(nil)` 与 **`var _ sandboxruntime.VolumeManager = (*sandboxRPCEngine)(nil)`**（`CreateVolume`/`RemoveVolume` 设为无害 no-op，因宿主 `taskSandboxManager` 经 `CreateSandbox(DockerNesting: true)` 托管 DinD 侧车、不依赖命名卷，防止 `run_state.go:346-358` `ensureNestingVolume` 中止嵌套任务）；
     - **`DetectPlatform(ctx)`**：由 `sb.Capabilities().SupportedRuntimes` 确定性判定——含任意容器运行时返回 `{OS: "linux", Arch: normalizeHostArch(runtime.GOARCH)}`，否则返回 `{OS: runtime.GOOS, Arch: normalizeHostArch(runtime.GOARCH)}`；
     - **`StartManagedContainer` / `StopManagedContainer` / `ReapProcesses`**：
       - `StartManagedContainer` 依次调用 `sb.CreateSandbox`、`sb.CreateContainer`、`sb.StartContainer`（任一步失败以脱离上下文逆序回滚），以 `spec.ContainerName` 为 key 存入 `e.containers`（值保存 `{sandboxID, containerID, runtimeContainerName, hostMode}`）并返回 `ManagedContainerHandle`；
       - `ReapProcesses(ctx, containerName)`：对已登记容器句柄通过 `sb.ExecStream` 执行 `/proc` 孤儿进程清理脚本（`containerName == ""` 时为 no-op）；
       - `StopManagedContainer(ctx, containerName)`：从 `e.containers` 原子摘除并逆序调用 `sb.RemoveContainer` + `sb.DestroySandbox`；
     - **`Exec` / `ExecStream` 与 `host` 模式懒初始化及路径转换**：
       - 当 `containerName == ""`（`host` 模式，如 `toolExecFactoryFor` 或 `host` 门禁，因为 `run_state.go:1100` 不调 `StartManagedContainer`）：在 `e.mu` 保护下**懒初始化单一逻辑 `host` 沙箱+容器句柄**（`sb.CreateSandbox(Runtime:"host")` → `sb.CreateContainer(SandboxID, RoleName:"host")` → `sb.StartContainer(containerID)`，任一步失败立即回滚），并通过显式 `Close(ctx)` 在 `workerRunBundle.cleanup` / merge `defer` 拆除；
       - **`workDir` 精确转换**：`hostMode == true` 时必须将落在 `scratchDir` 下的绝对路径 `workDir` 经 `filepath.Rel(scratchDir, workDir)` 转为相对 POSIX 路径（`"."` 或 `filepath.ToSlash(rel)`，逃逸则失败封闭报错，严格满足 `286c`/`286d` 拒绝绝对路径的契约）；容器模式经 `sandboxruntime.ResolveContainerWorkDir(workDir)` 规范化；
       - 调用 `sb.ExecStream(...)` 透传 `stdout`/`stderr` 并以 `NewCappedBuffer(DefaultMaxCapturedStdioBytes + 1)` 捕获返回 `ExecResult`；
     - **`RunCommands(ctx, CommandBatchSpec) (*CommandFailure, error)`（完整对齐 `284` 三条执行路径与只读工作区校验）**：
       1. `spec.ContainerName != ""`（如 `sofa.worker.v1` 长驻容器门禁 `run_phases.go:286`）：查找已登记容器，用 `RelocateBundleCommandArgsWithRoot` 与 `ResolveContainerWorkDir` 准备参数，经 `sb.ExecStream` 顺序执行，跳过 `RequireCleanWorktree`（对齐 `podman.go:1640-1675`）；
       2. `spec.Sandbox.Runtime == "host"` 且 `spec.ContainerName == ""`：复用懒初始化逻辑 `host` 句柄，用 `RelocateBundleCommandArgsForHost` 与 `ResolveHostWorkingDir`（转为 `scratch_dir` 相对 POSIX 路径）准备参数，并经注入的 `gitAdapter` 执行 `RequireCleanWorktree` 快照/恢复/脏路径检测；
       3. 容器运行时且 `spec.ContainerName == ""`（如 `sofa.merge.v1` `merge_primitive.go:270`）：创建短生命周期沙箱+容器（挂载 `ComputeWorkspaceMounts(HostWorkspaceDir, false, nil)`、`BundleDir -> ContainerBundleRoot`、`ImportsDir -> <root>/imports:ro`、`ArtifactsDir -> <root>/artifacts:ro`、`Sandbox.Mounts`，`DockerNesting: spec.Sandbox.ContainerNesting != nil`），经 `gitAdapter` 执行 `RequireCleanWorktree` 快照/恢复，按序 `sb.ExecStream`，`defer` 用脱离上下文无条件 `RemoveContainer` + `DestroySandbox`；
       - 三条路径统一解析 `time.ParseDuration(cmd.Timeout)`（单命令超时标 `TimedOut: true`，父 `ctx` 取消返 `ctx.Err()`）、判定 `exitCode != cmd.ExpectExitCode || timedOut || len(dirtyPaths) > 0`、对输出执行 `SanitizeProcessOutput` 并向 `*spec.Results` 追加截断至 `CommandResultOutputLimit` 的通过记录。
  3. **在 `SofaWorkerExecutor` 与 `SofaMergeTaskExecutor` 完成 `SandboxEngine` 与 `scratch_dir` 切流（零破坏存量单测）**：
     - **更新 `materializePlanBundle` 签名（`sofa_worker_executor.go:2204-2240` 与 `sofa_merge_executor.go:211`）**：新增 `tempRoot string` 参数，调用 `os.MkdirTemp(tempRoot, "sofa-bundle-*")`（`tempRoot == ""` 保持沿用 `os.TempDir()` 向后兼容）；当 `e.SandboxEngine == nil && rt != nil && rt.Sandboxes() != nil` 且 `scratchDir := rt.Sandboxes().Capabilities().ScratchDir` 非空时，将 `payload.TempRoot`（为空时）与 `materializePlanBundle` 的 `tempRoot` 均指向 `scratchDir`；
     - **零回归引擎选择优先级（`sofa_worker_executor.go:2145-2201, 2410-2434` 及 `sofa_merge_executor.go:145-255`）**：
       1. `e.SandboxEngine != nil`：保持原样（嵌入式 `--dev` 与既有单测 0 破坏）；
       2. `e.SandboxEngine == nil && rt != nil && rt.Sandboxes() != nil`（外部 `cmd/sofa-executor` 模式）：实例化 `rpcEngine := newSandboxRPCEngine(rt.Sandboxes(), gitAdapter, proxy != nil, ...)` 并在清理闭包调用 `rpcEngine.Close(cleanupCtx)`；**绕过 `llmProxySandboxEngine` 包装**（由 `UseLLMProxy: true` 让宿主挂载 `/.nib/llm-proxy.sock`）；扩展 `toolExecFactoryFor`（`L2424-2434`）同时识别 `*sandboxRPCEngine`；在 `prepareRun` 将 `PluginResolveOpts.CacheRoot` 默认指向 `filepath.Join(scratchDir, "plugin-cache")`（并将预置 harness 插件目录落盘至 `scratchDir` 内）使容器挂载全量命中 `scratch_dir`；
       3. 其余情况：保留既有 `DispatchEngine` 兜底；
     - 新建 `internal/worker/runner/sandbox_rpc_engine_test.go`：验证 `StartManagedContainer`/`StopManagedContainer`/`ReapProcesses`/`VolumeManager`/`ExecStream`（含 `host` 懒初始化与绝对路径转相对牢笼）、`RunCommands` 三路径（含 `RequireCleanWorktree` 脏路径恢复、`ExpectExitCode`、`Timeout`、`*spec.Results`）、越界挂载拒绝与 `named:` 白名单校验、以及 `SofaMergeTaskExecutor`（0 本地容器 CLI）和 `SofaWorkerExecutor`（`SandboxEngine`/`TempRoot`/`BundleDir`/插件缓存切至 `rt.Sandboxes()`）回归测试。
- **严禁触碰的禁区**：
  - 严禁修改 `nib/...` 任何包（本片 100% 位于 `internal/worker/runner/`）；
  - 严禁在本片改造 `ContainerSessionLauncher` / `SidecarExecutor`（`ExecContainerRunner`/`ContainerRunner` 切至 `sb.ExecStream` + `ForwardEndpoint` 由紧邻收官片 `288c` 独立完成）；
  - 严禁破坏 `e.SandboxEngine != nil` 时的既有嵌入式 `--dev` 与单测行为。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `internal/worker/runner/sandbox_rpc_mounts.go` | 实现 `ManagedContainerSpec`/`CommandBatchSpec` 至 `scratch_dir` 相对路径/`named:` 白名单、资源与端口映射转换 |
| Create | `internal/worker/runner/sandbox_rpc_engine.go` | 实现基于 `SandboxManager` 的 `sandboxRPCEngine`（`Engine`/`StreamingEngine`/`VolumeManager`、`host` 懒初始化与 `RunCommands` 三路径） |
| Modify | `internal/worker/runner/sofa_worker_executor.go` | `L2145-2240`/`L2410-2434` 接线 `sandboxRPCEngine`、`materializePlanBundle(tempRoot)`、绕过 `llmProxySandboxEngine`、扩展 `toolExecFactoryFor` 与 `scratchDir` 插件缓存 |
| Modify | `internal/worker/runner/sofa_merge_executor.go` | `L145-255` 在 `e.SandboxEngine == nil && rt.Sandboxes() != nil` 时启用 `sandboxRPCEngine` 并传入 `ScratchDir` 作为 `TempRoot`/bundle 目录 |
| Create | `internal/worker/runner/sandbox_rpc_engine_test.go` | 覆盖 `sandboxRPCEngine` 全部接口、`RunCommands` 三路径+`RequireCleanWorktree`、`host` 路径转换及 `sofa.merge.v1`/`sofa.worker.v1` 切流单测 |

---

## 3. 实施要点与验收门禁

1. **沙箱切流与契约保真不变量**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；`sandboxRPCEngine` 必须实现 `VolumeManager`（防止 `ensureNestingVolume` 中止 DinD）、在 `host` 模式下懒初始化逻辑句柄并将绝对 `workDir` 转为 `scratch_dir` 相对 POSIX 路径、在 `RunCommands` 无长驻容器路径下强制执行 `RequireCleanWorktree` 快照与恢复；外部插件模式下 `sofa.merge.v1` 实现 0 次本地容器 CLI 调用，`sofa.worker.v1` 的全部 `SandboxEngine`/`BundleDir`/`TempRoot`/插件缓存均落入 `rt.Sandboxes()` 与 `scratch_dir`（Harness `SessionLauncher` 由紧邻片 `288c` 完成最后切流）。
2. **验收命令**：
   - `go test -race ./internal/worker/runner/... ./cmd/sofa-executor/...`
   - `go run ./scripts/check-go-quality.go`
