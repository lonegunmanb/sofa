# 分片 290c：`POST /api/v1/tasks:batch` 批量提交、Subscribe-Before-Snapshot 接线与 `nib/client.SubmitTasks`

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§4.2）与前置分片 [290a-task-actor-waiting-deps-tla.md](./290a-task-actor-waiting-deps-tla.md)、[290b-dependency-gate-actor-and-tla.md](./290b-dependency-gate-actor-and-tla.md)。
> **所属阶段**：Stage 17 Track C（批量提交与依赖门控第 3 片：控制面路由、Dapr Actor 宿主注册、事件驱动放行/级联、Dispatcher 适配与 `nib/client` SDK）
> **前置依赖**：`290a`、`290b`。
> **工作量预算**：`C=3, B=2 (nib/server REST 路由与 Actor 客户端 + nib/client SDK), L=3 (实测存量非测试代码: host.go(86) + interfaces.go(51) + adapters.go(473) + server.go(581) + handlers.go(1,241) + actor.go(805) + cmd/nib/server_cmd.go(318) = 3,555 LOC，另含 internal/cli/server_cmd.go ~25 行与 nib/client/{types,client}.go ~8 行精准接线 + 新增 batch.go/depgate_forwarder.go/client/batch.go), S=2 (Register-Before-Submit、非 ACID 幂等提交顺序、Subscribe-Before-Snapshot 与懒启动异步转发停机排空), G=0 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **打通 `TaskActor` 锁外 `ReadinessNotifier`、双模式宿主注册与懒启动异步门控转发器**：
     - **`nib/actor/gen/task/actor.go`（镜像 `pendingPin` 暂存模式，绝不假设不存在的 `afterSave` 或在 `materializeOutbox` 清空后再读 `PendingEvents`）**：
       - 导出 `type ReadinessNotifier func(payload tasktypes.ReadinessChangedPayload)` 与 `Options.ReadinessNotifier`；
       - 在 `beforeSave`（**在 `materializeOutbox` 清空 `env.Domain.PendingEvents` 之前**）重置并在 `d.mirrorMu` 下抽取本次全部 `TargetMethod == "task.readiness_changed"` 的载荷至 `d.pendingReadiness`；
       - 在 `afterSaveError` 清空 `d.pendingReadiness`（回滚绝不误发）；
       - 在 `afterCommit`（`turnMu` 锁外）原子排空 `d.pendingReadiness` 并逐条调用 `d.readinessNotifier(payload)`（在 `SuppressNonDaprOutbox: true` 下正常工作，且严格每次已提交翻转仅触发一次、绝不在后续 `Checkpoint` 保存或重激活时重发）；
     - **双模式（独立 `nib server` 与嵌入式 `sofa server --dev`）完整注册**：
       - 在 `nib/server/interfaces.go` 新增两个独立可选接口 `TaskDepsClient`（`DependenciesSatisfied`、`DependencyFailed`）与 `DepGateClient`（`RegisterBatch`、`EvaluateUpstream`），**严禁修改 `TaskClient` 既有方法签名**；在 `nib/server/adapters.go` 为 `DaprTaskClient` 实现 `TaskDepsClient` 并新增 `DaprDepGateClient`（`ActorType = depgate.ActorType`、`ActorID = req.Namespace`）；
       - 在 `nib/server/host.go` `ActorHostConfig` 新增 `ReadinessNotifier gentask.ReadinessNotifier`，在 `RegisterActors` 透传给 `gentask.NewTaskActor` 并注册 `depgatert.NewDependencyGateActor(...)`；
       - 在 `nib/server/server.go` `Config` 新增可选 `DepGate DepGateClient`，导出 **`TaskTerminalNotifier() gentask.TerminalNotifier`** 与 **`TaskReadinessNotifier() gentask.ReadinessNotifier`**（`s.registerActorHost` 自动将调用方传入的 notifier 与两者组合），并在 `cmd/nib/server_cmd.go` 注入 `DepGate: server.DaprDepGateClient{ClientProvider: provider}`；
       - 在 `internal/cli/server_cmd.go`：于 `newEmbeddedNibServer`（`L814-824`）注入 `DepGate: nibserver.DaprDepGateClient{ClientProvider: cpClientProvider}`；为 `controlPlaneActorOptions`（`L1768-1778`）新增可选 `terminalNotifier` 与 `readinessNotifier`（在 `newDevServer` `L1254-1305` 从 `plane.server` 获取，`newDistributedServer` `L1623` 保持 `nil`）；在 `registerEmbeddedNibActors`（`L1821-1860`）透传两个 notifier 给 `gentask.NewTaskActor` 并注册 `depgatert.NewDependencyGateActor(...)`；
     - **懒启动异步门控转发器（新建 `nib/server/depgate_forwarder.go`）**：
       - 仅在 `s.cfg.DepGate != nil` 且**首次入队事件时懒启动**单个后台协程（`Server.New()` 0 启动 goroutine，避免存量单测泄漏），使用有界队列（`cap = 1024`）与 `stopCh` 非阻塞入队（绝不阻塞 `TaskActor.afterCommit`）；
       - 快照构造：`TaskTerminalNotifier(receipt, owner)` 跳过空 `owner.Namespace`，置 `Status: receipt.Status, Ready: false, Reason: firstNonEmpty(receipt.ErrorMessage, receipt.TerminationReason)`；`TaskReadinessNotifier(payload)` 跳过空 `payload.Owner.Namespace`，置 `Status: model.TaskStatusRunning, Ready: payload.Ready`；
       - `applyGateActions`：`ActionKindRelease` 调 `TaskDepsClient.DependenciesSatisfied`，若 `Accepted && !AlreadyReleased` 且 `s.cfg.Dispatcher != nil`，调 `EnsureQueuedDurable`（即使返回瞬时错误仍调 `TrackTask` + `Wake()` 兜底重试）并发布 `task_released` 事件；`ActionKindFail` 调 `TaskDepsClient.DependencyFailed(Policy, Reason)`；
       - **精确停机排空顺序（`nib/server/server.go`）**：**不在 `StopPublic()` 中取消转发器**（保障公网停流期间在途内部任务仍能放行/级联），而在 `Stop(ctx)` 中**置于 `if !notStarted` 之外且在 `internalSvc.Stop()` / `s.actorBus.Shutdown()` 之前**关闭队列并受 `ctx` 约束排空退出（确保 `ResponseRecorder` 单测直接调 `Stop(ctx)` 也零泄漏）。
  2. **实现 `POST /api/v1/tasks:batch`（`nib/server/batch.go`）与单任务 `handleSubmitTask` Register-Before-Submit 改造（`nib/server/handlers.go`）**：
     - **`handleSubmitTask`（`nib/server/handlers.go:49-85`）严格 Register-Before-Submit**：
       - 当 `len(req.Spec.DependsOn) > 0` 时，**必须在调用 `s.cfg.Tasks.SubmitTask` 之前**完成：校验 `req.Spec.Validate()`、`validateTaskSecretRefs`（`422 INVALID_SECRET_REF`）、确定性 `req.Spec.TaskID == model.TaskID(req.Spec.Owner, req.Spec.Generation)`（`400 INVALID_ARGUMENT`）与提交时间窗；要求 `s.cfg.DepGate != nil` 且 `s.cfg.Tasks` 实现 `TaskDepsClient`（否则 `503 DEPGATE_SERVICE_UNAVAILABLE`）；解析 `KnownUpstreams`（传输错 `502 TASK_SERVICE_ERROR`，缺失或跨 NS `400 UNKNOWN_DEPENDENCY`）并先调 `s.cfg.DepGate.RegisterBatch`（成环 `400 DEPENDENCY_CYCLE` + `cycle_path`）；通过后再调 `SubmitTask`；若 `resp.Status == model.TaskStatusWaitingDeps`，**跳过 `EnsureQueuedDurable`**，执行 Subscribe-Before-Snapshot（`probeAndApplyUpstreams`）并同步刷新 `resp.Status` 返回；
     - **`POST /api/v1/tasks:batch`（`nib/server/server.go` `mountAuthedRoutes` 挂载 `/tasks:batch` + 新建 `nib/server/batch.go`）**：
       1. **Step 1 全量前置校验**：校验 `requireTaskClient`、`s.cfg.DepGate != nil` 与 `s.cfg.Tasks` 实现 `TaskDepsClient`（否则 `503 DEPGATE_SERVICE_UNAVAILABLE`）；`1 <= len(req.Tasks) <= depgate.MaxBatchTasks (256)`（`400 INVALID_ARGUMENT`）；逐条校验 `TaskSpec.Validate()`、`spec.TaskID == model.TaskID(spec.Owner, spec.Generation)`（`400 INVALID_ARGUMENT`）、`validateTaskSecretRefs`（`422 INVALID_SECRET_REF`）及默认/合法提交时间窗；确认全部属于同一非空 `Owner.Namespace`（跨 NS 返 `400 MIXED_NAMESPACE`）且批内无重复 `TaskID`；
       2. **Step 2 外部存量上游校验**：对批外依赖 `TaskID` 调用 `GetTask`（传输错 `502 TASK_SERVICE_ERROR`；不存在或跨 NS `400 UNKNOWN_DEPENDENCY`），构造 `KnownUpstreams{TaskID, Generation, Status, Ready, Reason: firstNonEmpty(terminal.ErrorMessage, terminal.TerminationReason, snap.Reason)}`；
       3. **Step 3 Namespace 串行环检测与登记**：调用 `s.cfg.DepGate.RegisterBatch`；若 `!regResp.Accepted`，用结构化 JSON 错误助手输出 `400 DEPENDENCY_CYCLE`（携带 `cycle_path`）、`400 UNKNOWN_DEPENDENCY`（携带 `unknown_task_id`）或 `400 INVALID_ARGUMENT`；
       4. **Step 4 先下游后根幂等提交 + Subscribe-Before-Snapshot 对账 + 保持原序返回**：
          - 先提交全部含 `DependsOn` 下游（`WAITING_DEPS`，跳过 `EnsureQueuedDurable`），再提交全部无依赖根任务（`QUEUED`，调 `EnsureQueuedDurable`）；任意任务 `!resp.Accepted` 返 `409 TASK_REJECTED`，传输或 `EnsureQueuedDurable` 失败返 `503 BATCH_PARTIAL_RETRYABLE`；
          - 对 `regResp.UpstreamToProbe` 执行 `probeAndApplyUpstreams`（读取最新 `GetTask` 快照调 `EvaluateUpstream` 并执行 `applyGateActions`），刷新响应中已被即时放行/失败任务的 `Status`；
          - 严格**按原始 `req.Tasks[0..N-1]` 索引顺序**返回 `200 OK` + `client.SubmitTasksResponse{Tasks}`。
  3. **实现 `nib/client` 批量提交与 `CyclePath` 错误还原及全量单测**：
     - 在 `nib/client/types.go` 为 `APIError` 新增 `CyclePath []string \`json:"cycle_path,omitempty"\`` 与 `UnknownTaskID string \`json:"unknown_task_id,omitempty"\``；在 `nib/client/client.go` `decodeAPIError`（`L255-272`）同步解码上述两个字段；
     - 新建 `nib/client/batch.go` 冻结 `SubmitTasksRequest`/`SubmitTasksResponse` 并实现 `Client.SubmitTasks(ctx, specs, opts)`（自动填充 `IssuedAt`/`SubmitDeadline`、`POST /api/v1/tasks:batch`）；
     - 新增 `nib/server/batch_test.go` 与 `nib/client/batch_test.go`：覆盖三条件与 `on_ready` 锁存、级联失败、超 256/跨 NS/非法 `TaskID` 前置拦截、跨批并发成环 `400 DEPENDENCY_CYCLE` + `cycle_path`、`handleSubmitTask` 携带 `DependsOn` 的 Register-Before-Submit（零孤儿 `WAITING_DEPS`）、Subscribe-Before-Snapshot 零漏唤醒、原始顺序保持、以及未 `Start()` 单测调 `Stop(ctx)` 零 goroutine 泄漏。
- **严禁触碰的禁区**：
  - 严禁修改 `nib/server.TaskClient` 既有方法签名（新增功能一律走 `TaskDepsClient`/`DepGateClient` 可选接口）；
  - 严禁在 `TaskActor` `turnMu` 内同步调 `DependencyGateActor`，严禁在 `Server.New()` 急切启动后台协程或在 `StopPublic()` 中提前掐断门控转发器；
  - 严禁在本片实现多主体 Namespace 鉴权（留待紧邻分片 `291`）或 Run 分组（留待 Track D `294`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/actor/gen/task/actor.go` | 新增 `ReadinessNotifier`，镜像 `pendingPin` 在 `beforeSave`/`afterSaveError`/`afterCommit` 锁外精确派发一次 |
| Modify | `nib/server/host.go` | `ActorHostConfig` 新增 `ReadinessNotifier`；`RegisterActors` 透传并注册 `DependencyGateActor` |
| Modify | `nib/server/interfaces.go` | 新增可选接口 `TaskDepsClient` 与 `DepGateClient`（零改动既有 `TaskClient`） |
| Modify | `nib/server/adapters.go` | `DaprTaskClient` 实现 `TaskDepsClient`；新增 `DaprDepGateClient` |
| Modify | `nib/server/server.go` | 挂载 `POST /tasks:batch`、新增 `Config.DepGate`/导出 `Task{Terminal,Readiness}Notifier` 并在 `Stop(ctx)` 正确顺序排空 |
| Create | `nib/server/depgate_forwarder.go` | 实现懒启动有界队列异步门控转发器与 `applyGateActions`（含 `EnsureQueuedDurable` 失败兜底 `TrackTask+Wake`） |
| Modify | `nib/server/handlers.go` | `L49-85` `handleSubmitTask` 对 `len(DependsOn) > 0` 实施 Register-Before-Submit、跳过 `EnsureQueuedDurable` 与对账 |
| Create | `nib/server/batch.go` | 实现 `POST /api/v1/tasks:batch`（全量前置校验、`KnownUpstreams`、先下游后根幂等提交、对账与原序响应） |
| Modify | `cmd/nib/server_cmd.go` | 注入 `DepGate: server.DaprDepGateClient{ClientProvider: provider}` |
| Modify | `internal/cli/server_cmd.go` | `L814-824`/`L1254-1305`/`L1768-1860` 嵌入式 `--dev` 注入 `DepGate`、注册 `DependencyGateActor` 与透传双 notifier |
| Modify | `nib/client/types.go` | `L16-20` `APIError` 新增 `CyclePath` 与 `UnknownTaskID` 字段 |
| Modify | `nib/client/client.go` | `L255-272` `decodeAPIError` 解码 `cycle_path` 与 `unknown_task_id` |
| Create | `nib/client/batch.go` | 冻结 `SubmitTasksRequest`/`SubmitTasksResponse` 并实现 `Client.SubmitTasks` |
| Create | `nib/server/batch_test.go` | 覆盖 `:batch` 与单任务 `DependsOn`、Subscribe-Before-Snapshot、原序响应、`cycle_path` 与停机排空零泄漏 |
| Create | `nib/client/batch_test.go` | 覆盖 `Client.SubmitTasks`、默认时间窗填充与 `APIError.CyclePath` 还原 |

---

## 3. 实施要点与验收门禁

1. **防死锁、防孤儿与停机排空铁律**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；`ReadinessNotifier` 必须在 `beforeSave`（`materializeOutbox` 前）暂存、`afterSaveError` 清除、`afterCommit` 锁外单次派发；单任务与批量提交携带 `DependsOn` 均须严格 Register-Before-Submit；异步转发器必须懒启动、不在 `StopPublic()` 取消，而在 `Stop(ctx)` 中于 `if !notStarted` 之外且在 `internalSvc.Stop()` 之前排空；`SubmitTasksResponse.Tasks` 必须保持原始 `req.Tasks` 顺序。
2. **验收命令**：
   - `go test -race ./nib/actor/gen/task/... ./nib/actor/depgate/... ./nib/server/... ./nib/client/... ./cmd/nib/... ./internal/cli/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
