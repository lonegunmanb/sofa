# 分片 288a：`cmd/sofa-executor` 升至 `v2` 协议、接入 `Interact` / `grpcSandboxManager` 并删除 `pkg/nibexecutor/v1`

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§3.3）与前置分片 [285b-executor-interact-proto-and-worker-endpoint.md](./285b-executor-interact-proto-and-worker-endpoint.md)、[285d-sofa-sidecar-migration-and-interact-bridge.md](./285d-sofa-sidecar-migration-and-interact-bridge.md)、[285e-purge-register-session-and-worker-sidecar.md](./285e-purge-register-session-and-worker-sidecar.md)、[286a-sandbox-manager-spi-and-runtime-rpcs.md](./286a-sandbox-manager-spi-and-runtime-rpcs.md)。
> **所属阶段**：Stage 17 Track B（`sofa-executor` 外部插件切流第 1 片：协议升级 `v2`、规范导入收口、实现 `Interact` 服务端与 7 个 Sandbox RPC 客户端，暂不改动 `SofaWorkerExecutor` 内部容器引擎路由）
> **前置依赖**：`285e`、`286a`。
> **工作量预算**：`C=3, B=2 (ExecutorPlugin v2 服务端 + RuntimeService Sandbox 7 RPC 客户端), L=1 (cmd/sofa-executor/main.go(1,116) + pkg/nibexecutor/v1/aliases.go(112) ≈ 1,228 LOC，新增 interact.go(~130) 与 sandbox_client.go(~240)), S=2, G=2 (跨进程 gRPC v2 握手与流式回归) => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **全仓收口至规范生成包 `nib/pkg/nibexecutor/v1` 并彻底删除 `pkg/nibexecutor/v1` 目录**：
     - 将全仓仅存的 3 处旧导入切换为 `nibexecutorv1 "github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1"`：
       1. `cmd/sofa-executor/main.go`（`L36`）；
       2. `cmd/sofa-executor/main_test.go`（`L30`）；
       3. `internal/worker/runner/revise_triage_operator_board_transport_test.go`（`L18`）；
     - **同时删除 `pkg/nibexecutor/v1/aliases.go` 与 `pkg/nibexecutor/v1/aliases_test.go`**（清零 `pkg/nibexecutor` 目录），并将原 `TestExecutorDescriptorCompatibility` 迁移至 **`nib/pkg/nibexecutor/v1/descriptor_test.go`** 持续守护 proto 全局描述符与 `ServiceDesc.Metadata` 回归。
  2. **升级 `cmd/sofa-executor` 至 `protocolVersion = 2` 并实现联动取消的 `ExecutorPlugin.Interact`（`cmd/sofa-executor/main.go` + `cmd/sofa-executor/interact.go`）**：
     - 在 `cmd/sofa-executor/main.go`：
       - 将 `const protocolVersion uint32 = 1`（`L42`）升级为 **`2`**（`Handshake` 接受 `req.GetProtocolVersion() == 2` 并返回 `ProtocolVersion: 2`，拒绝 `v1` 返回 `codes.FailedPrecondition`）；
       - 在 `executorServer`（`L69-74`）增加可选 `executors map[string]sofaexecutor.TaskExecutor`（保持既有 `newExecutorServer(handlers)` 签名对 `main_test.go` 零破坏，新增 `newExecutorServerWithExecutors` 或在 `newRuntimeExecutorHandlers` 一并绑定每个执行器名到 `exec`），并在 `activeExecution`（`L61-67`）保存不可变的 `ctx context.Context` 与 `exec sofaexecutor.TaskExecutor`（在 `registerActive` 之前赋值完成）；
       - 在 `newRuntimeExecutorHandlers()`（`L403-416`）为 `sofa.worker.v1` 的 `*runner.SofaWorkerExecutor` 显式注入活跃 `&runner.SofaSidecarOpener{Executor: &runner.SidecarExecutor{Installer: harnessinstaller.NewInstaller(), StartTimeout: 2 * time.Minute}}`（对齐 `285d` 工厂，避免外部插件退化为 `ClosedSidecarOpener` 或 `StartTimeout: 0`）；
       - 在 `grpcRuntime.Sandboxes()`（`L579`）加空指针守卫 `if r == nil || r.client == nil || !r.capabilities.GetSandboxes().GetAvailable() { return nil }`，可用时返回 `&grpcSandboxManager{client: r.client, caps: ...}`；
     - 新建 `cmd/sofa-executor/interact.go` 实现 `(s *executorServer) Interact(req *nibexecutorv1.InteractRequest, stream nibexecutorv1.ExecutorPlugin_InteractServer) error`：
       - 经 `strings.TrimSpace` 校验 `task_id`、`lease_id`、`method` 均非空（否则 `codes.InvalidArgument`）；
       - 在 `s.mu` 下按 `(taskID, leaseID)` 精确查找活跃执行：若未找到或 `execution.ctx != nil && execution.ctx.Err() != nil` 返回 `codes.FailedPrecondition`；若 `execution.exec == nil` 或未实现 `sofaexecutor.InteractiveExecutor`（如 `sofa.merge.v1`）返回 `codes.Unimplemented`；
       - **执行期取消联动**：派生 `interactCtx, cancelInteract := context.WithCancel(stream.Context()); defer cancelInteract()`，若 `execution.ctx != nil` 则挂载 `stop := context.AfterFunc(execution.ctx, cancelInteract); defer stop()`，确保 `Cancel` RPC 或 `Execute` 退出时立即取消全部在途 `Interact` 流；
       - 在 `emit` 中以 per-call `sendMu sync.Mutex` 串行化 `stream.Send`：空 `ev.InteractionID` 回落 `req.GetInteractionId()`、防御性拷贝 `Payload` 字节切片、对 `ErrorMessage` 执行 `strings.ToValidUTF8(..., "\uFFFD")`；若 `stream.Send` 返回错误，原样保留 gRPC `status.FromError(err)`（不包裹为 `codes.Internal`）并立即中止执行；
       - 返回错误处理：`errors.Is(err, sofaexecutor.ErrUnsupportedCapability)` → `codes.Unimplemented`；已有 gRPC status 错误直接透传；`context.Canceled`/`DeadlineExceeded` → 对应 gRPC 状态码；其余 → `codes.Internal`。
  3. **实现 7 个 `RuntimeService` Sandbox RPC 客户端（`cmd/sofa-executor/sandbox_client.go`）与完整单测**：
     - 新建 `cmd/sofa-executor/sandbox_client.go` 实现 `var _ sofaexecutor.SandboxManager = (*grpcSandboxManager)(nil)`：
       - `Capabilities()` 返回从 `DescribeRuntimeResponse.Capabilities.Sandboxes` 映射并深拷贝切片的 `sofaexecutor.SandboxCapabilities`；
       - 1:1 封装 `CreateSandbox`、`CreateContainer`、`StartContainer`、`ForwardEndpoint`、`RemoveContainer`（返回 `(resp.GetRemoved(), nil)`）、`DestroySandbox`（返回 `(resp.GetDestroyed(), nil)`）；**所有 Sandbox RPC 直接透传调用方 `ctx`（绝不强制夹紧至 `5s` `runtimeRPCTimeout`）**；
       - **`ExecStream` 精确协议与防静默截断**：派生 `streamCtx, cancel := context.WithCancel(ctx); defer cancel()`；逐帧 `stream.Recv()`：
         - 非终帧（`!chunk.GetTerminal()`）：仅当 `onChunk != nil` 时调用 `onChunk`；若 `onChunk` 返回非 nil 错误立即 `cancel()` 并原样返回该错误；
         - 终帧（`chunk.GetTerminal()`）：**不调用 `onChunk`**，直接返回 `sofaexecutor.ExecStreamResult{ExitCode: int(chunk.GetExitCode()), ErrorMessage: chunk.GetErrorMessage()}, nil`；
         - **遇 `io.EOF` 但尚未收到 `Terminal == true` 终帧**：必须返回非 nil 错误（`"exec stream closed without terminal chunk"`），**严禁静默返回 `ExitCode: 0`**；
       - **`mapSandboxRPCError` 双向哨兵与上下文错误还原**：`codes.PermissionDenied` → `ErrSandboxPermissionDenied`、`codes.InvalidArgument` → `ErrSandboxInvalidArgument`、`codes.NotFound` → `ErrSandboxNotFound`、`codes.Canceled` → `context.Canceled`、`codes.DeadlineExceeded` → `context.DeadlineExceeded`（均用 `fmt.Errorf("%w: %s", sentinel, st.Message())` 保留 `errors.Is`）；
     - 更新 `cmd/sofa-executor/main_test.go`（切至 `nib/pkg/nibexecutor/v1`，断言 `protocolVersion == 2` 且 `Handshake(1)` 返 `codes.FailedPrecondition`，新增 `Interact` 正常流式转发、未知任务/租约 `FailedPrecondition`、`sofa.merge.v1` `Unimplemented` 及 **`Cancel` 取消在途 `Interact` 流**单测）并新建 `cmd/sofa-executor/sandbox_client_test.go`（覆盖 7 个 RPC 往返、`ExecStream` 早停/终帧不调 `onChunk`/`onChunk == nil`/提前 `io.EOF` 报错、`Canceled`/`DeadlineExceeded`/3 哨兵还原与 `grpcRuntime.Sandboxes()` 判空守卫）。
- **严禁触碰的禁区**：
  - 严禁在本片修改 `SofaWorkerExecutor` / `SofaMergeTaskExecutor` 的容器引擎调用实现（留待紧邻分片 `288b`）；
  - 严禁修改 `nib/proto/nib/executor/v1/executor.proto` 或 `nib/worker/executor/process/plugin.go`；
  - 严禁 `nib/...` 导入 `internal/...`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Delete | `pkg/nibexecutor/v1/aliases.go` | 彻底删除冗余的旧 proto 别名包装包 |
| Delete | `pkg/nibexecutor/v1/aliases_test.go` | 删除旧别名包单测以彻底清除 `pkg/nibexecutor` 目录 |
| Create | `nib/pkg/nibexecutor/v1/descriptor_test.go` | 承接迁移 `TestExecutorDescriptorCompatibility` 守护全局描述符与 `ServiceDesc.Metadata` |
| Modify | `internal/worker/runner/revise_triage_operator_board_transport_test.go` | `L18` 切换导入至规范包 `nib/pkg/nibexecutor/v1` |
| Modify | `cmd/sofa-executor/main.go` | 切至规范包与 `protocolVersion = 2`；扩展 `activeExecution` / 注入 `SofaSidecarOpener` 并接线 `grpcRuntime.Sandboxes()` |
| Create | `cmd/sofa-executor/interact.go` | 实现 `executorServer.Interact`（`(task_id, lease_id)` 校验、`execution.ctx` 取消联动与 `sendMu` 流式发送） |
| Create | `cmd/sofa-executor/sandbox_client.go` | 实现 `*grpcSandboxManager`（7 个 Sandbox RPC 客户端、`ExecStream` 终帧/防静默 EOF 与错误码还原） |
| Modify | `cmd/sofa-executor/main_test.go` | 切至规范包、断言 `v2` 握手与拒绝 `v1`，并新增 `Interact` 流式/错误码/`Cancel` 联动单测 |
| Create | `cmd/sofa-executor/sandbox_client_test.go` | 覆盖 7 个 Sandbox RPC 往返、`ExecStream` 边界、`Canceled`/`DeadlineExceeded` 还原与 `Sandboxes()` 判空 |

---

## 3. 实施要点与验收门禁

1. **协议升级、流式安全与完整收口不变量**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；`pkg/nibexecutor` 目录必须彻底删除且全仓不得残留对 `github.com/lonegunmanb/sofa/pkg/nibexecutor` 的任何引用；`executorServer.Interact` 必须将 `interactCtx` 与 `execution.ctx` 联动并通过 `sendMu` 串行 `stream.Send`；`*grpcSandboxManager.ExecStream` 严禁在未见 `Terminal == true` 时把 `io.EOF` 视为 `ExitCode: 0`，也不得用 `runtimeRPCTimeout (5s)` 截断 Sandbox RPC。
2. **验收命令**：
   - `go test -race ./nib/pkg/nibexecutor/... ./cmd/sofa-executor/... ./nib/worker/executor/process/... ./internal/worker/runner/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
