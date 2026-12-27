# 分片 286d：`taskSandboxManager` 任务级账本、双流脱敏 `ExecStream` 与 `TaskWorker`/E-Stop 接线

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§3.1–§3.3）与前置分片 [286a-sandbox-manager-spi-and-runtime-rpcs.md](./286a-sandbox-manager-spi-and-runtime-rpcs.md)、[286b-sandbox-runtime-generic-container-and-dind.md](./286b-sandbox-runtime-generic-container-and-dind.md)、[286c-worker-sandbox-policy-and-scratch-jail.md](./286c-worker-sandbox-policy-and-scratch-jail.md)。
> **所属阶段**：Stage 17 Track B（宿主托管通用 Sandbox 能力第 4 片：将 `286a`/`286b`/`286c` 闭环接线到 `TaskWorker`、调度设备围栏、E-Stop Priority #2 与独立 `nib worker`）
> **前置依赖**：`286a`、`286b`、`286c`。
> **工作量预算**：`C=3, B=2 (nib/worker ↔ GenericSandboxEngine + dispatcher StartTaskReq.AllocatedDevices 透传), L=3 (nib/worker/{types.go(341), handlers.go(714), execute.go(853), emergency_stop.go(289)} 局部 + dispatcher.go/worker_cmd.go 局部 + 新增 sandbox_manager.go/sandbox_exec.go ≈ 2,600 LOC), S=3, G=0 => SWU=11`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **实现任务级 `taskSandboxManager` 授权、容器/侧车生命周期与零孤儿账本（`nib/worker/sandbox_manager.go`）**：
     - 仅当 `w.opts.SandboxEngine != nil` 时构造 `*taskSandboxManager`（`SandboxEngine == nil` 时 `taskRuntime.Sandboxes()` 返回 `nil`，`Describe` 报 `available = false`，保障既有单测 0 回归）；内部持有由 `act.ctx` 派生的 `m.ctx, m.cancel`、`m.execWG sync.WaitGroup` 与 `m.cleanupMu`；
     - 构造阶段先确保 `scratchRoot`（空时默认 `filepath.Join(os.TempDir(), "nib-scratch")`）存在（`os.MkdirAll(scratchRoot, 0o700)`），解析 `nsPolicy, err := w.opts.SandboxPolicy.ResolveNamespacePolicy(...)` 并立即调用 `AllocateScratchDir(...)`，确保 `Capabilities().ScratchDir` 在 `CreateSandbox` 前即返回真实 `0700` 目录；
     - **`CreateSandbox`（确定性策略、网络与资源/设备围栏）**：
       - `req.Runtime == ""` → `ErrSandboxInvalidArgument`；未命中 `nsPolicy.AllowedRuntimes` → `ErrSandboxPermissionDenied`；
       - **资源与设备确定性规则**：
         - `req.Resources.MilliCPU < 0` → `ErrSandboxInvalidArgument`；当 `task.Spec.Resources.MilliCPU > 0` 时：`req.Resources.MilliCPU == 0` 继承 `task.Spec.Resources.MilliCPU`，超出则返回 `ErrSandboxPermissionDenied`；`task.Spec.Resources.MilliCPU == 0` 时允许 `req.Resources.MilliCPU >= 0` 原样透传；
         - `MemoryBytes` 按完全对称规则处理（先校验 `task.Spec.Resources.MemoryBytes > 0` 再安全转为 `uint64`）；
         - `Devices`：`len(req.Resources.Devices) == 0` 继承调度器权威 `act.allocatedDevices`（非 GPU 任务为空）；`len > 0` 时拒绝空串/重复项（`ErrSandboxInvalidArgument`），要求每项均匹配 `act.allocatedDevices` 中的 `model.AllocatedDevice.ID`（否则 `ErrSandboxPermissionDenied`）并仅透传匹配子集；
       - **`runtime == "host"`**：拒绝 `docker_nesting == true`（`ErrSandboxPermissionDenied`）与 `req.Network != "" && req.Network != "host"`（`ErrSandboxInvalidArgument`），登记绑定 `scratchDir` 的逻辑宿主机沙箱；
       - **容器运行时（`podman`/`docker`/`nerdctl`/`katacontainer`）**：规范化并强白名单校验 `req.Network ∈ {"", "none", "bridge"}`（拒绝 `"host"` 或任意自定义网络名如 `"container:..."` 返 `ErrSandboxPermissionDenied`）；当 `docker_nesting == true` 时若 `!nsPolicy.AllowDockerNesting` 返 `ErrSandboxPermissionDenied`，若 `req.Network == "none"` 返 `ErrSandboxInvalidArgument`，随后经 `CreateSandboxNetwork` + `StartSandboxDinDSidecar`（`TLSTempRoot` 位于 `scratchDir` 之外；`ClientExportHostDir` 经 `ResolveScratchSubpath(scratchDir, ".nib-sandbox/<sandboxID>/engine-tls", true)` 导出）拉起专属桥接网络与 mTLS 侧车；若侧车启动失败必须立即 `RemoveSandboxNetwork` 回滚；
     - **`CreateContainer` / `StartContainer` / `RemoveContainer` / `DestroySandbox` / 并发清理**：
       - `CreateContainer` 在账本中延迟登记并校验：`sandbox_id` 归属当前任务（`ErrSandboxNotFound`）；挂载经 `ValidateContainerMounts` 校验；**大小写不敏感拒绝 `SOFA_LLM_PROXY_*` 与 `NIB_LLM_PROXY_*` 环境变量（`ErrSandboxPermissionDenied`）**；`use_llm_proxy == true` 时强制 `act.proxy != nil && act.proxy.SocketPath() != "" && act.proxy.VirtualToken() != ""`（否则失败封闭返 `ErrSandboxPermissionDenied`），自动附加 `:ro` 挂载 `act.proxy.SocketPath() -> act.proxy.ContainerSocketPath()` 并将 `act.proxy.ContainerEnv()` 的 `"K=V"` 项并入 `Env`；`host` 模式拒绝 `Image != ""`、`len(Mounts) > 0`、`len(ExposePorts) > 0`、`len(Command) > 0`、`len(Args) > 0` 与 `UseLLMProxy == true`（`ErrSandboxInvalidArgument`），可选 `WorkingDir`/`Env`（已过滤代理保留键）仅记为该 host 句柄的 `ExecStream` 默认值；
       - `StartContainer`：对已处于 starting/started 状态的句柄重复调用返 `ErrSandboxInvalidArgument`；容器模式明确传 `KeepAlive: false`（保留镜像 `ENTRYPOINT`/`CMD`），若沙箱启用了 `docker_nesting` 自动附加 `ClientExportHostDir -> /.nib/engine-tls:ro` 且以 `DOCKER_HOST`/`DOCKER_TLS_VERIFY=1`/`DOCKER_CERT_PATH=/.nib/engine-tls` 覆盖调用方同名键，并记录 `usedCLIBin` 与 `usedImage` 供 `CleanupScratchDir` 复用；
       - **无锁 I/O 期间并发 `Close` 防孤儿回滚**：`CreateSandbox` 与 `StartContainer` 在锁外执行完引擎 I/O 后必须重新获取 `m.mu` 复查 `m.closed`（或句柄已被移除）；若已被关闭则立即以脱离 `act.ctx` 的超时上下文回滚新建网络/侧车/容器并返回 `context.Canceled`；
       - `RemoveContainer` / `DestroySandbox`：空 ID 返 `ErrSandboxInvalidArgument`；未知或已拆除 ID 幂等返 `(false, nil)`；`DestroySandbox` 按严格逆序 **`containers -> DinD sidecar -> network`** 拆除；`Close` 与 `SnapshotCleanup` 先调用 `m.cancel()`、按资源去重拆除并经 `m.cleanupMu` 串行化最多一次 `CleanupScratchDir(cleanupCtx, usedCLIBin, usedImage, scratchDir)`，且 `Close` 在返回前以脱离 `act.ctx` 的 `30s` 上下文等待 `m.execWG` 排空。
  2. **实现双流独立脱敏、E-Stop 防明文门闩 `ExecStream` 与受控 `ForwardEndpoint`（`nib/worker/sandbox_exec.go`）**：
     - **`ExecStream`**：
       - 校验 `req.Command` 非空且 `strings.TrimSpace(req.Command[0]) != ""`、`req.TimeoutSeconds >= 0`（否则 `ErrSandboxInvalidArgument`），并**大小写不敏感拒绝 `req.Env` 中的 `SOFA_LLM_PROXY_*` / `NIB_LLM_PROXY_*`（`ErrSandboxPermissionDenied`）**；
       - 在 `m.mu` 下校验 `!m.closed` 与 `container_id` 归属且已启动（否则 `ErrSandboxNotFound`/`ErrSandboxInvalidArgument`），并在**同一临界区内执行 `m.execWG.Add(1)`**（`defer m.execWG.Done()`）；
       - 派生 `execCtx` 受以下任一条件联动取消：调用方 `ctx`、`m.ctx`（经 `context.AfterFunc` 联动）、`req.TimeoutSeconds > 0` 定时超时、或 `onChunk` 返回非 nil 错误；支持 `req.Stdin` 与 `onChunk == nil` 安全空回调；
       - **双独立脱敏器 + E-Stop happens-before 防明文门闩**：分配 `stdoutScrubber := act.secrets.StrictStream()` 与 `stderrScrubber := act.secrets.StrictStream()`（`(*secrets.ResolvedSecrets)` 为 nil 时天然 nil-safe；各自 `defer Clear()`），在 per-call `emitMu` 下串行回调 `onChunk`；由于 `emergency_stop.go:238-240` 关闭 `act.ctx.Done()` 严格 *happens-before* `act.clearSecrets()`，**每次 `scrubber.Write`/`scrubber.Flush`/`act.secrets.ScrubStrict` 之后、发往 `onChunk` 或返回 `ErrorMessage` 之前，必须复查 `if m.ctx.Err() != nil`——若已取消则立即丢弃未发送文本并返回 `m.ctx.Err()`**（数学级消除 E-Stop `Clear()` 后明文泄漏窗口）；正常结束时分别 flush 双脱敏器并以 `ScrubStrict` + `ToValidUTF8` 清洗 `ErrorMessage`；
       - `host` 模式经 `ResolveScratchSubpath(scratchDir, workDirOrDot, false)` 牢笼化工作目录，合并容器句柄默认 `Env` 后由 `sandboxruntime.NewHostEngine(HostEngineOptions{}).WithAllocatedDevices(sb.allocatedDevices).ExecStream(...)` 执行；容器模式经 `engine.ExecStreamRaw(...)` 执行；
     - **`ForwardEndpoint`**：
       - 两种模式均先校验 `sandbox_id` 归属当前任务（`ErrSandboxNotFound`），强制 `(container_id != "") != (scratch_uds_subpath != "")`（XOR，`ErrSandboxInvalidArgument`）；
       - 容器端口模式：校验 `container_id` 归属 `sandbox_id` 且 `container_port` 位于该容器已暴露 `forwardedPorts`，返回 `host_endpoint = "127.0.0.1:<hostPort>"`、`container_endpoint = "127.0.0.1:<containerPort>"`；
       - UDS 模式：拒绝 `container_port != 0`（`ErrSandboxInvalidArgument`）；调用 `sandboxruntime.RequiresTCPPluginTransport(runtime.GOOS, sb.runtime)`（`backend.go:100` 双参签名），为 true 时返 `ErrSandboxInvalidArgument`；否则经 `ResolveScratchSubpath(scratchDir, rel, false)` 解析并返回 `host_endpoint = "unix://" + hostPath`、`container_endpoint = ""`。
  3. **完成无竞态准入挂载、调度设备透传、精确 LIFO 退出序、E-Stop 快照与独立 `nib worker` 接线**：
     - **调度器权威设备透传**：`nib/worker/types.go` `StartTaskReq`（`L160-172`）新增 `AllocatedDevices []model.AllocatedDevice`（`json:"allocated_devices,omitempty"`）；`nib/server/dispatcher.go`（`L1225-1246` `buildStartTaskReq`）拷贝转发 `claimResp.AllocatedDevices`；`nib/worker/handlers.go`（`L254` `beginStartReserve`）存入 `activeTask.allocatedDevices`；
     - **无 `-race` 准入期创建与锁内挂接（消除与 `fenceActiveForEmergencyStop` 竞态及孤儿窗口）**：
       - 镜像 `handlers.go:174-220` 的 `resolveSecrets`/`startLLMProxy` 模式，在 `startLLMProxy` 与 `checkReservationAdmitting` 之后、当 `w.opts.SandboxEngine != nil` 时调用 `sandboxMgr, err := w.prepareTaskSandbox(handle, resolved, proxyAttempt)`；失败时调用 `rollbackStartReserve` 并在 `writeReserveError`（`handlers.go:656-678`）映射 `ErrSandboxPermissionDenied -> 403`、`ErrSandboxInvalidArgument -> 400`、其余 `500`；
       - 将 `sandboxMgr` 传入 `commitStartLaunch`（`handlers.go:334-396`）并在 **`w.mu.Lock()` 临界区内**随 `handle.secrets`/`handle.proxy` 一同写入 `handle.sandboxes = sandboxMgr` 后再 `w.mu.Unlock()` 与 `go w.runTask(handle)`；将 `sandboxMgr` 同步传入 `cleanupReservedHandle`（`handlers.go:298-311`）确保任意回滚/中止/停机路径均以脱离上下文关闭 `sandboxMgr`；
     - **`runTask` 精确 LIFO `defer`（`nib/worker/execute.go:32-44, 538`）**：在 `activeTask` 提供 `closeSandbox()`（使用独立 `context.WithTimeout(context.Background(), 30*time.Second)`），在 `runTask` 将 `defer act.closeSandbox()` 精确置于 `defer act.clearSecrets()` 与 `defer act.cancelAndWaitInteracts()` 之间，保证实际 LIFO 序为 **`settleActive -> cancelAndWaitInteracts -> closeSandbox -> clearSecrets -> closeDone`**；`taskRuntime.Sandboxes()` 直接返回 `r.active.sandboxes`；
     - **E-Stop Priority #2 快照（`nib/worker/types.go:296-300`, `nib/worker/emergency_stop.go:196-204, 270-289`）**：在 `handleStopSnapshot` 新增 `sandboxCleanup func(context.Context) int`，于 `fenceActiveForEmergencyStop()` 执行 **`clear(w.active)`（`L201`）之前**捕获 `act.snapshotSandboxCleanup()`，并在 `runEmergencyCleanup()` 的无条件 `for _, snap := range snaps` 循环中调用（确保即使设置了 `EmergencyWorkloadCleanupPlan != nil` 也会执行）；
     - **独立 `nib worker` 接线（`cmd/nib/worker_cmd.go:356-389`）**：为 `newTaskWorker` 注入 `SandboxEngine: sandboxruntime.NewDispatchEngine(sandboxruntime.DispatchEngineOptions{})` 与 `SandboxPolicy: worker.WorkerSandboxPolicy{ScratchRoot: filepath.Join(prep.stateDir, "scratch")}`（并预建 `0o700` `scratch` 目录）；
     - 新增 `nib/worker/sandbox_manager_test.go`：覆盖全维策略/网络/资源/设备/代理安全围栏、`host` 模式 `working_dir` 牢笼、无锁 I/O 期间并发 `Close` 防孤儿回滚、双流并发脱敏 + flush、**`ExecStream` 与 E-Stop `cancelStoppedWork`（`clearSecrets`）并发 `-race` 零明文泄漏**、`ForwardEndpoint` 与 `runTask`/E-Stop 清理回归。
- **严禁触碰的禁区**：
  - 严禁在本片实现内置 `sandbox.container` 执行器（留待紧邻分片 `287`）或迁移 `cmd/sofa-executor`（留待分片 `288`）；
  - 严禁在 `runTask` 无锁写入 `act.sandboxes`、严禁在 `closeSandbox()` 传入已取消的 `act.ctx`、严禁在 `clear(w.active)` 之后采集活跃沙箱快照；
  - 严禁 `nib/...` 导入 `internal/...`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/worker/sandbox_manager.go` | 实现 `taskSandboxManager` 策略/网络/设备/代理校验与无锁 I/O 并发防孤儿账本 |
| Create | `nib/worker/sandbox_exec.go` | 实现双独立脱敏/E-Stop 防明文门闩 `ExecStream` 与受控 `ForwardEndpoint` |
| Modify | `nib/server/dispatcher.go` | `L1225-1246` `buildStartTaskReq` 拷贝透传 `claimResp.AllocatedDevices` |
| Modify | `nib/worker/types.go` | `L160-172`/`L296-300` 为 `StartTaskReq`/`activeTask`/`handleStopSnapshot` 增量补充设备与沙箱清理句柄字段 |
| Modify | `nib/worker/handlers.go` | `L174-396`/`L656-678` 准入期创建 `sandboxMgr`、`w.mu` 锁内挂接 `handle.sandboxes` 与回滚错误映射 |
| Modify | `nib/worker/execute.go` | `L32-44`/`L538` 按精确 LIFO 序注册独立超时 `defer act.closeSandbox()` 并返回 `r.active.sandboxes` |
| Modify | `nib/worker/emergency_stop.go` | `L196-204`/`L270-289` 在 `clear(w.active)` 前捕获 `sandboxCleanup` 并在无条件 `snaps` 循环中执行 |
| Modify | `cmd/nib/worker_cmd.go` | `L356-389` `newTaskWorker` 注入默认 `DispatchEngine` 与 `<state-dir>/scratch` 策略 |
| Create | `nib/worker/sandbox_manager_test.go` | 覆盖安全围栏、无锁 I/O 并发关闭回滚、双流脱敏、E-Stop 并发防明文泄漏与零孤儿清理 |

---

## 3. 实施要点与验收门禁

1. **退出序与零明文泄漏安全铁律**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；`handle.sandboxes` 必须在 `commitStartLaunch` 持有 `w.mu` 时挂接（零 `-race`、零 E-Stop 孤儿窗口）；`runTask` 退出执行序严格为 `settleActive -> cancelAndWaitInteracts -> closeSandbox -> clearSecrets -> closeDone` 且 `closeSandbox` 使用独立 `30s` 上下文并等待 `m.execWG` 排空；`ExecStream` 每次脱敏后发送前必须检查 `m.ctx.Err() != nil` 阻断 E-Stop `Clear()` 后明文流出；`fenceActiveForEmergencyStop` 必须在 `clear(w.active)` 前捕获 `sandboxCleanup`。
2. **验收命令**：
   - `go test -race ./nib/worker/... ./nib/server/... ./cmd/nib/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
