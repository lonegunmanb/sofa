# 分片 285e：清除 `nib/worker` 遗留 `sidecar_*`、`RegisterSession` 与 Track A 零命中验收门禁

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§1、§2、§3.3）与前置分片 [285d-sofa-sidecar-migration-and-interact-bridge.md](./285d-sofa-sidecar-migration-and-interact-bridge.md)。
> **所属阶段**：Stage 17 Track A（Track A 收官清理片；至此 `nib/` 彻底清除全部 `sofa`/`qc`/`gatekeeper`/`sidecar`/`RegisterSession` 领域痕迹）
> **前置依赖**：`285d`（及整个 Track A `279a`–`285d`）。
> **工作量预算**：`C=2, B=3 (executor.proto gRPC 边界 + nib/worker/executor Runtime SPI + nib/worker HTTP/CLI 回调路由), L=3 (删除 nib/worker/sidecar*.go(1,694) + nib/worker/executor/sessions.go(126) + internal/worker/runner/sofa_sidecar_bridge.go(124) + sofa_session_bridge.go L1-150 + executor.proto/spi.go/runtime.go/worker/cli 局部清理 ≈ 2,500 LOC), S=1, G=2 (protoc 重新生成与 nib_dependency_snapshot.json 刷新) => SWU=11`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **清除 `executor.proto` / `nib/worker/executor` / `cmd/sofa-executor` 中全部遗留 `RegisterSession` 与 `Runtime.Sessions()` 契约**：
     - `nib/proto/nib/executor/v1/executor.proto`（`L59-62`, `L187-217`）：删除 `rpc RegisterSession`、`SessionCapability`、`SessionRecord`、`RegisterSessionRequest`、`RegisterSessionResponse`；将 `RuntimeCapabilities` 字段 `3` 改为 `reserved 3; reserved "sessions";`（保持 protobuf 线兼容）；运行 `protoc` 重新生成 `nib/pkg/nibexecutor/v1/{executor.pb.go, executor_grpc.pb.go}`；
     - `pkg/nibexecutor/v1/aliases.go`（`L22`, `L48-51`）：删除 `const RuntimeService_RegisterSession_FullMethodName` 及 `RegisterSession*`、`SessionRecord`、`SessionCapability` 全部 4 个类型别名；
     - `nib/worker/executor/grpccontrol/control.go`（`L28`）与 `control_test.go`：从 `freeTextFields` 移除 `"nib.executor.v1.RegisterSessionResponse": {2: true}` 并同步清理对应单测；
     - `nib/worker/executor/spi.go`：从 `Runtime` 接口移除 `Sessions() SessionManager` 并删除 `SessionManager` 接口定义；**删除 `nib/worker/executor/sessions.go`**；
     - `nib/worker/executor/process/runtime.go`（`L91-118` 及 `RegisterSession` RPC 处理函数）：移除 `caps.Sessions` 填充与 `RegisterSession` 方法；同步更新 `runtime_test.go`、`runtime_utf8_test.go`、`helper_test.go`、`process_test.go`；
     - `cmd/sofa-executor/main.go`（`L853-872` 及 `grpcRuntime.Sessions()`）与 `cmd/sofa-executor/main_test.go`：移除 `grpcSessionManager`、`Sessions()` 与对应测试桩；
     - 清理所有测试桩与断言对已移除 `Runtime.Sessions()` / `NewSessionRegistry()` 的依赖：`nib/examples/checkpoint_failover/failover_e2e_test.go`、`internal/actor/run/issue106_nib_integration_test.go`、`internal/worker/runner/sofa_git_auth_test.go`、`internal/worker/runner/sofa_worker_executor_outcome_event_test.go`；在 `internal/worker/runner/sofa_executors_test.go` 中除移除 `sofaExecRuntime.Sessions()`（`L72`）外，**必须删除 `TestSofaWorkerExecutorRegistersLiveSessionsInRuntimeManager`（`L559-579`）并移除 `TestSofaBuiltinExecutorsRegisterAndDispatch`（`L553-555`）对 `rig.liveSessions`/`sofaExecRuntime.sessions` 的断言**。
  2. **彻底删除 `nib/worker` 中遗留的 `sidecar_*` HTTP 端点、状态机、`DaprSidecarEventSink` 及 `internal` 过渡桥接（保留 `ClosedSidecarOpener` 与工作区探测）**：
     - **直接删除 8 个文件**：`nib/worker/sidecar.go`、`nib/worker/sidecar_handlers.go`、`nib/worker/sidecar_lifecycle.go`、`nib/worker/sidecar_handlers_test.go`、`nib/worker/sidecar_qc_test.go`、`nib/worker/sidecar_qc_round2_test.go`、`nib/worker/sidecar_qc_round3_test.go`、**`nib/worker/issue109_110_113_rework_test.go`**（全文件仅 29 行，唯一测试 `TestIssue113SidecarOwnerMatch_ExactOwnership` 依赖已删除的 `sidecarOwnerMatchesNode`）；
     - `nib/worker/adapters.go`（`L132-151`）：删除 `DaprSidecarEventSink`；
     - `nib/worker/types.go`（`L115`, `L126` 等）：移除 `Options.SidecarManager`、`Options.SidecarOpener`、`Options.SidecarEventSink`、`activeTask.sessions` 并更新 `L126` 过期注释；
     - `nib/worker/worker.go`（`L309`, `L426` 等）：移除 `sidecar *SidecarManager` 初始化与 `w.sidecar.CleanupAll()` 调用；
     - `nib/worker/handlers.go`：移除 `/sidecar_ask`、`/sidecar_get`、`/sidecar_reset` 路由注册；
     - `nib/worker/execute.go`（`L35`, `L42`, `L201-214` 等）：移除 `w.registerSidecarNode(act)`、`w.cleanupSidecarNode(act)`、`taskRuntime.Sessions()` 及导出方法 **`func (w *TaskWorker) SessionsForTask(taskID string) *executor.SessionRegistry`**；
     - `nib/worker/emergency_stop.go`（`L259-290`）：`captureEmergencyCleanupPlan` 移除 `sidecarPlan` 返回值；`runEmergencyCleanup` 移除 `w.sidecar.CleanupAll()` 与 `w.cleanupSidecarNode(snap.act)` 调用；
     - `nib/worker/worker_test.go`（`L203-239`）：移除 `TestWorkerExposesLiveSessionRegistryWhileExecuting`；`nib/worker/stage15_admission_fencing_test.go`（`L180-198`, `L847-884`）：移除 `w.sidecar.RegisterNode`/`slot` 与 `TestTaskWorker_SidecarAndSessionsIgnoreReservingAndFencedTasks`（由 `285b` `nib/worker/interact_test.go` 接管围栏覆盖）；
     - **先迁出 `ClosedSidecarOpener` 再删桥接**：将 `internal/worker/runner/sofa_sidecar_bridge.go:13-19` 的 `ClosedSidecarOpener`（`285d` `SidecarManager` 失败封闭默认实现）迁入 **`internal/worker/runner/sofa_sidecar_opener.go`**，随后**删除 `internal/worker/runner/sofa_sidecar_bridge.go` 与 `internal/worker/runner/sidecar_bridge_qc_test.go`**；
     - **`internal/worker/runner/sofa_session_bridge.go`**：删除 `L1-150`（`sessionRegistrationFor`、`liveSessionWireRecord` 及全部线转换死代码与无用 import），**严格保留 `L153-176` 的 `newWorkWorkspaceProbe` 与 `newQCWorkspaceProbe`**；
     - `internal/worker/runner/sofa_worker_executor.go`（`L1144-1168`, `L2664`）：删除 `runtimeLiveSessions` 及 `rt.Sessions()` 调用，直接构造单一 `NewLiveSessionRegistry()` 供 `bundle.request.LiveSessions` 与 `SidecarManager.RegisterTask` 共享；
     - `internal/cli/server_cmd.go`（`L877`, `L1241`）：移除 `SidecarEventSink` 赋值及 `mountNibWorkerHandlers` 中的 `"/sidecar_ask", "/sidecar_get", "/sidecar_reset"`（保留 `"/interact_task"`）；
     - `internal/cli/worker_cmd.go`（`L195`, `L590-591`, `L624-626`, `L644-645`, `L716-753`）：移除 `WorkerRuntimeOptions.{SidecarOpener, SidecarEventSink}` 及全部 3 个死函数 `buildWorkerSidecarOpener`、`workerSidecarLauncher`、**`unwrapSofaWorkerExecutor`**；
     - 更新 `internal/cli/sidecar_events_qc_test.go`、`internal/cli/worker_qc_matrix_routes_test.go`、`internal/cli/worker_qc_regression_test.go`：
       - `sidecar_events_qc_test.go` 改为验证两大生产工厂（`startStandaloneWorker`/`NewTaskWorkerFromRuntimeOptions` 与 `newEmbeddedSofaExecutors`/`newEmbeddedNibWorkerWithRoutes`）均注入了非 nil `SofaWorkerExecutor.SidecarOpener`，并经携带 `app-api-token` 的 `POST /interact_task`（`stream: true`，`method: "ask"|"get"|"reset"`）验证 `turn_started`/`delta`/`completed`/`session_closed` NDJSON 推流，彻底移除对 `SidecarEventSink`、Dapr PubSub `"sofa.node.sidecar"` 与 `rt.Sessions()` 的断言；
       - `worker_qc_matrix_routes_test.go` 与 `worker_qc_regression_test.go` 将路由与鉴权矩阵切至 `/interact_task` 并显式断言已删除的 `/sidecar_ask`、`/sidecar_get`、`/sidecar_reset` 返回 `404`。
  3. **刷新架构依赖快照并执行 Track A 全量零命中门禁**：
     - 刷新 `tests/arch/testdata/nib_dependency_snapshot.json`（匹配 Track A `279a`–`285e` 全部包导入变化）并通过 `go test ./tests/arch/...`；
     - 执行 Track A 终验收零命中检索（精准区分大小写并剔除 `*_test.go` 与 `nib/harness/runtime/types.go:290-292` 本阶段范围外既有 Harness 事件常量 `EventGatekeeperStart|Failure|Result`），确认所有 Track A 已清理的领域符号均为严格 **0 命中**。
- **严禁触碰的禁区**：
  - 严禁删除 `internal/worker/runner/sofa_session_bridge.go` 中 `L153-176` 的 `newWorkWorkspaceProbe`/`newQCWorkspaceProbe` 或遗失 `ClosedSidecarOpener`；
  - 严禁修改 `285b`/`285c`/`285d` 已冻结的 `ExecutorPlugin.Interact`、`/interact_task`、`POST /api/v1/tasks/{task_id}/interact` 与 `internal/worker/runner/sidecar_manager.go` 行为；
  - 严禁删除 `internal/server/sidecar_handlers.go` 的传统 `NodeActor` 兼容分支或修改 Stage 11 8 个错误码；严禁 `nib/...` 导入 `internal/...`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/proto/nib/executor/v1/executor.proto` | `L59-62`/`L187-217` 移除 `RegisterSession`、`SessionCapability`/`SessionRecord` 并保留 `reserved 3; reserved "sessions";` |
| Modify | `nib/pkg/nibexecutor/v1/executor.pb.go` | 由 `protoc` 重新生成（严禁手改） |
| Modify | `nib/pkg/nibexecutor/v1/executor_grpc.pb.go` | 由 `protoc` 重新生成（严禁手改） |
| Modify | `pkg/nibexecutor/v1/aliases.go` | `L22`/`L48-51` 删除 `RuntimeService_RegisterSession_FullMethodName` 及 4 个 Session/RegisterSession 别名 |
| Modify | `nib/worker/executor/grpccontrol/control.go` | `L28` 从 `freeTextFields` 移除 `RegisterSessionResponse` |
| Modify | `nib/worker/executor/grpccontrol/control_test.go` | 移除 `RegisterSessionResponse` 校验用例 |
| Modify | `nib/worker/executor/spi.go` | 移除 `Runtime.Sessions()` 与 `SessionManager` 接口 |
| Delete | `nib/worker/executor/sessions.go` | 删除遗留会话注册表 |
| Modify | `nib/worker/executor/process/runtime.go` | 移除 `RegisterSession` RPC 实现与 `caps.Sessions` |
| Modify | `nib/worker/executor/process/runtime_test.go` | 移除 `Sessions()` / `RegisterSession` 测试用例 |
| Modify | `nib/worker/executor/process/runtime_utf8_test.go` | 移除 `RegisterSession` UTF-8 校验用例 |
| Modify | `nib/worker/executor/process/helper_test.go` | 移除辅助进程中 `RegisterSession` 调用 |
| Modify | `nib/worker/executor/process/process_test.go` | 移除 `RegisterSession` 断言 |
| Delete | `nib/worker/sidecar.go` | 删除遗留 `nib/worker` SidecarManager |
| Delete | `nib/worker/sidecar_handlers.go` | 删除遗留 `/sidecar_*` HTTP 处理器 |
| Delete | `nib/worker/sidecar_lifecycle.go` | 删除遗留 sidecar 生命周期状态机 |
| Delete | `nib/worker/sidecar_handlers_test.go` | 删除已由 `285d` 接管的遗留处理器单测 |
| Delete | `nib/worker/sidecar_qc_test.go` | 删除已由 `285d` 接管的遗留单测 |
| Delete | `nib/worker/sidecar_qc_round2_test.go` | 删除已由 `285d` 接管的遗留单测 |
| Delete | `nib/worker/sidecar_qc_round3_test.go` | 删除已由 `285d` 接管的遗留单测 |
| Delete | `nib/worker/issue109_110_113_rework_test.go` | 删除全文件仅测试已删 `sidecarOwnerMatchesNode` 的遗留单测 |
| Modify | `nib/worker/adapters.go` | `L132-151` 删除 `DaprSidecarEventSink` |
| Modify | `nib/worker/types.go` | `L115`/`L126` 移除 `SidecarManager`/`SidecarOpener`/`SidecarEventSink`/`activeTask.sessions` 与过期注释 |
| Modify | `nib/worker/worker.go` | `L309`/`L426` 移除 `sidecar` 初始化与 `w.sidecar.CleanupAll()` 调用 |
| Modify | `nib/worker/handlers.go` | 移除 `/sidecar_ask`、`/sidecar_get`、`/sidecar_reset` 路由注册 |
| Modify | `nib/worker/execute.go` | `L35`/`L42`/`L201-214` 移除 `registerSidecarNode`/`cleanupSidecarNode`/`taskRuntime.Sessions()` 与 `SessionsForTask` |
| Modify | `nib/worker/emergency_stop.go` | `L259-290` `captureEmergencyCleanupPlan` 移除 `sidecarPlan`；`runEmergencyCleanup` 移除 `CleanupAll`/`cleanupSidecarNode` |
| Modify | `nib/worker/worker_test.go` | `L203-239` 移除 `TestWorkerExposesLiveSessionRegistryWhileExecuting` |
| Modify | `nib/worker/stage15_admission_fencing_test.go` | `L180-198`/`L847-884` 移除 `w.sidecar.RegisterNode` 与 `TestTaskWorker_SidecarAndSessionsIgnoreReservingAndFencedTasks` |
| Modify | `nib/examples/checkpoint_failover/failover_e2e_test.go` | 移除测试桩 `Sessions()` 方法 |
| Modify | `cmd/sofa-executor/main.go` | 移除 `grpcSessionManager` 与 `grpcRuntime.Sessions()` |
| Modify | `cmd/sofa-executor/main_test.go` | 移除 `RegisterSession` 测试桩与断言 |
| Modify | `internal/worker/runner/sofa_sidecar_opener.go` | 承接自 `sofa_sidecar_bridge.go:13-19` 迁入的 `ClosedSidecarOpener` |
| Delete | `internal/worker/runner/sofa_sidecar_bridge.go` | 删除过渡期 `SofaSidecarBridge` |
| Delete | `internal/worker/runner/sidecar_bridge_qc_test.go` | 删除过渡期桥接单测 |
| Modify | `internal/worker/runner/sofa_session_bridge.go` | 删除 `L1-150` `sessionRegistrationFor` 与 wire 转换死代码，保留 `L153-176` `newWorkWorkspaceProbe`/`newQCWorkspaceProbe` |
| Modify | `internal/worker/runner/sofa_worker_executor.go` | `L1144-1168`/`L2664` 删除 `runtimeLiveSessions` 并改为直接构造单一 `NewLiveSessionRegistry()` |
| Modify | `internal/worker/runner/sofa_executors_test.go` | `L72`/`L536-579` 移除 `Sessions()`、删除 `TestSofaWorkerExecutorRegistersLiveSessionsInRuntimeManager` 与 `rig.liveSessions` 断言 |
| Modify | `internal/worker/runner/sofa_git_auth_test.go` | 移除测试桩 `Sessions()` 方法 |
| Modify | `internal/worker/runner/sofa_worker_executor_outcome_event_test.go` | 移除测试桩 `Sessions()` 方法 |
| Modify | `internal/actor/run/issue106_nib_integration_test.go` | 移除测试桩 `Sessions()` 方法 |
| Modify | `internal/cli/server_cmd.go` | `L877`/`L1241` 移除 `SidecarEventSink` 与 `/sidecar_*` 路由挂载 |
| Modify | `internal/cli/worker_cmd.go` | `L195`/`L590-591`/`L624-645`/`L716-753` 移除 `SidecarOpener`/`SidecarEventSink` 及 `buildWorkerSidecarOpener`/`workerSidecarLauncher`/`unwrapSofaWorkerExecutor` |
| Modify | `internal/cli/sidecar_events_qc_test.go` | 改为验证两工厂注入 `SofaWorkerExecutor.SidecarOpener` 并经 `/interact_task` 流式验证 NDJSON 推流（移除 PubSub/`SidecarEventSink`/`Sessions()` 断言） |
| Modify | `internal/cli/worker_qc_matrix_routes_test.go` | 切换路由鉴权矩阵至 `/interact_task` 并断言 `/sidecar_*` 返回 `404` |
| Modify | `internal/cli/worker_qc_regression_test.go` | 切换鉴权回归断言至 `/interact_task` 并断言 `/sidecar_*` 返回 `404` |
| Modify | `tests/arch/testdata/nib_dependency_snapshot.json` | 刷新 Track A 后的 `nib/` 依赖快照 |

---

## 3. 实施要点与验收门禁

1. **Track A 终验收零命中铁律**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；protobuf 删除字段号必须标记 `reserved 3; reserved "sessions";`；保留 `ClosedSidecarOpener` 与 `newWorkWorkspaceProbe`/`newQCWorkspaceProbe`；全仓严禁残留对 `RegisterSession`、`SessionRegistry` 或 `nib/worker/sidecar*` 的任何引用。
2. **验收命令**：
   - `go test -race ./nib/... ./pkg/nibexecutor/... ./cmd/sofa-executor/... ./internal/worker/runner/... ./internal/cli/... ./internal/server/... ./internal/actor/run/... ./tests/arch/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
   - **Track A 零命中核验（PowerShell，精准排除 `*_test.go` 与范围外 `nib/harness/runtime/types.go` 既有 `EventGatekeeper*` 常量，须返回 0 条命中）**：
     ```powershell
     Get-ChildItem -Recurse nib -Filter *.go |
       Where-Object { $_.Name -notlike '*_test.go' } |
       Select-String -CaseSensitive -Pattern 'sofa\.node\.sidecar|sofa\.worker\.outcome|SidecarManager|SidecarEvent|SidecarOpener|DaprSidecarEventSink|sidecar_ask|sidecar_get|sidecar_reset|RegisterSession|SessionRegistry|SessionRegistrar|SessionCapability|SessionRecord|SofaTaskAdapter|qc_verdict|ComposePatternMergeRegistry|NodeContainerSpec|RunGatekeepers|ToolSofa|OutcomeQCCompleted|Arbitrator'
     ```
     以及针对 Track A 治理目标包（`nib/{checkpoint,sandbox,session,spec,worker}`）的 `gatekeeper` 零命中核验（须返回 0 条命中）：
     ```powershell
     Get-ChildItem -Recurse nib\checkpoint,nib\sandbox,nib\session,nib\spec,nib\worker -Filter *.go |
       Where-Object { $_.Name -notlike '*_test.go' } |
       Select-String -Pattern 'gatekeeper'
     ```
