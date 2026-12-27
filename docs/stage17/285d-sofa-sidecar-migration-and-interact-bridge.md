# 分片 285d：`sofa` SidecarManager 迁入 `internal/worker/runner` 并经 `Interact` 桥接 REST/MCP 控制面

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§1、§3.3）与前置分片 [285b-executor-interact-proto-and-worker-endpoint.md](./285b-executor-interact-proto-and-worker-endpoint.md)、[285c-nib-server-and-client-streaming-interact-api.md](./285c-nib-server-and-client-streaming-interact-api.md)。
> **所属阶段**：Stage 17 Track A（`Interact` 旁路交互协议第 3 片：`sofa` 业务与 REST/MCP 切流，零改动 `nib/worker` 存量代码）
> **前置依赖**：`285c`。
> **工作量预算**：`C=3, B=2, L=3 (迁移 nib/worker/sidecar*.go(1,694) 精简适配至 internal/worker/runner/{sidecar_manager.go, sofa_worker_interact.go} + 改造 sofa_worker_executor.go 局部 + internal/server/{nib_proxy.go, sidecar_handlers.go(335), mcp_port.go(L514-604), server.go} + internal/cli/{server_cmd.go, worker_cmd.go, worker_emergency_cleanup.go} ≈ 2,400 LOC), S=3, G=0 => SWU=11`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **将单节点只读 Sidecar 会话状态机迁入 `internal/worker/runner/sidecar_manager.go`（直接复用 `daemon_sidecar_types.go` 与 `executor_sidecar.go` 既有类型，完整保持 Stage 11 安全与时序不变量）**：
     - 新建 `internal/worker/runner/sidecar_manager.go`，实现按 `taskID` 索引的 `SidecarManager`：
       - `RegisterTask(taskID, runID, nodeAddr string, epoch int64, taskCtx context.Context, sessions *LiveSessionRegistry, secrets nibexecutor.SecretAccess)` / `UnregisterTask(taskID string)` / `SnapshotCleanup() func(context.Context) int`（生成代数安全的在途 sidecar 快照清理闭包，不误杀后续新会话）/ `CloseAll(ctx context.Context) int`；
       - `AskStream(ctx context.Context, taskID string, req SidecarAskRequest, emit func(SidecarEvent) error) (SidecarAskResponse, error)`：
         - 以 per-task `opMu` 串行化状态变更；完整保留 Stage 11 并发策略：**同角色且 `reset == false` 正在运行 → 返回 `SidecarErrorBusy` (`SIDECAR_BUSY`)；切换角色（`work <-> qc`）或 `reset == true` → 一步抢占取消旧 turn 并关闭旧 session，先经 `emit` 发出 `SidecarEventSessionClosed`，再复用/重新 fork 目标角色**；
         - **MCP 提示词隔离与双层脱敏（防 `proxy.virtualToken` 与 `inlineSecrets` 泄漏）**：驱动模型 `RunTurn` 使用 `prompt := req.LLMQuestion`（空时回落 `req.Question`），而 `SidecarTurnRecord.Question` **仅持久化脱敏后的 `req.Question`**；每轮独立分配流式脱敏器（基于任务 `bundle.secrets` 的流式脱敏 + `ScrubStrict`）对增量 delta、累积 `Answer`、`Error` 与离散事件脱敏（与 `285b` `nib/worker` 形成双层兜底）；
         - **严格时序不变量（满足 `mcpserver/tools_sidecar.go:323-325` 与 `cli/runs_ask.go:452-456`）**：
           1. 将新 fork 好的 `slot.session` 挂入槽位并追加 `Status: SidecarTurnRunning` 的 `SidecarTurnRecord` **之后**，才通过 `emit` 发出 `SidecarEventTurnStarted`（确保紧随 `202` 的 `GET` 必见 `Running == true`）；
           2. 将 `slot.turns` 对应记录更新为 `completed`/`failed` **之后**，才通过 `emit` 发出 `SidecarEventTurnCompleted`（其 `Text` 携带完整脱敏最终回答供丢帧补齐）或 `SidecarEventTurnFailed`；
           3. 保留 `DefaultSidecarTurnTimeout (10m)`、`DefaultSidecarIdleTimeout (10m)` 与 `DefaultSidecarLifecycleTimeout (30s)`；`emit` 返回非 nil 错误时立即取消本轮 turn 上下文防止僵尸 LLM 消耗；
       - `Get(ctx context.Context, taskID string) (SidecarGetResponse, error)`（非阻塞只读投影，`Roles` 恒返回非 nil 切片且按 `work` → `qc` 确定性排序，与 `LiveSessionRegistry.Snapshot()` `executor_sidecar.go:220-233` 一致）与 `Reset(ctx context.Context, taskID string) (SidecarResetResponse, error)`（幂等拆毁并返回 `Closed` 与可选 `SidecarEventSessionClosed`）。
  2. **为 `SofaWorkerExecutor`、`embeddedTempRootExecutor` 与 Priority #2 E-Stop 接入 `InteractiveExecutor` 和 Sidecar 清理**：
     - 新建 `internal/worker/runner/sofa_worker_interact.go`，定义线协议握手载体 `SidecarTurnStartedPayload{Response SidecarAskResponse, Event SidecarEvent}` 并为 `*SofaWorkerExecutor` 实现 `var _ nibexecutor.InteractiveExecutor = (*SofaWorkerExecutor)(nil)`：
       - `req.Method == "ask"`：解码 `SidecarAskRequest`，调用 `e.ensureSidecarManager().AskStream(...)`：
         - **预检业务拒绝**（`INVALID_ARGUMENT`/`NODE_NOT_RUNNING`/`SESSION_NOT_FOUND`/`UNSUPPORTED_CAPABILITY`/`SIDECAR_BUSY`）：发出单帧 `InteractEvent{InteractionID: req.InteractionID, EventType: "rejected", Terminal: true, ErrorCode: code, ErrorMessage: msg}` 后返回 `nil`；
         - **事件流映射**：抢占关闭旧会话发 `EventType: "session_closed"`（可在 `turn_started` 之前出现）；接单发 `EventType: "turn_started"`（载荷 `SidecarTurnStartedPayload`）；后续映射 `SidecarEventDelta` → `"delta"`、`SidecarEventReasoningDelta` → `"reasoning_delta"`（均以 `"text"` 为叶字段自动享受 `285b` 流式脱敏）、`SidecarEventToolStart`/`Complete` → `"tool_event"`、`SidecarEventSessionClosed` → `"session_closed"`、`SidecarEventTurnCompleted` → `"completed" (Terminal: true)`、`SidecarEventTurnFailed` → `"failed" (Terminal: true, ErrorCode, ErrorMessage)`；
       - `req.Method == "get"`：调用 `Get(ctx, req.TaskID)`，发单帧 `EventType: "completed", Terminal: true`（载荷 `SidecarGetResponse`）；
       - `req.Method == "reset"`：调用 `Reset(ctx, req.TaskID)`，若实际关闭了旧会话先发一帧 `EventType: "session_closed"`（载荷 `SidecarEvent`），再发终帧 `EventType: "completed", Terminal: true`（载荷 `SidecarResetResponse`）；
       - 未知 `method`：发 `EventType: "rejected", Terminal: true, ErrorCode: SidecarErrorInvalidArgument`。
     - 在 `internal/worker/runner/sofa_worker_executor.go`（`L1986`, `L2008-2051`, `L2664`）：
       - 新增可选字段 `SidecarOpener SidecarOpener`、懒初始化 `*SidecarManager` 及 `PlanSidecarEmergencyCleanup() func(context.Context) int`；
       - **杜绝双 `LiveSessionRegistry` 分裂**：在 `Execute` 中**必须位于 `e.prepareRun(...)` 之后**复用 `bundle.request.LiveSessions`（严禁二次调用 `runtimeLiveSessions` 构造副本！），并传入 `bundle.secrets`、`bundle.payload.RunID`、`bundle.payload.NodeAddr` 及 `epoch`（`bundle.payload.Epoch`，为 0 时回落 `task.Generation` 并夹紧至 `int64`）注册到 `e.ensureSidecarManager().RegisterTask(...)`，`defer e.ensureSidecarManager().UnregisterTask(task.TaskID)` 保证任务结束/取消时同步关闭；
       - 在 `EmergencyCleanup(ctx)` 补充调用 `e.closeAllSidecars(ctx)` 供裸 `BuiltinExecutor` 路径使用。
     - 在 `internal/cli/server_cmd.go`（`L915-965`）、`internal/cli/worker_cmd.go`（`L676-702`）与 `internal/cli/worker_emergency_cleanup.go`（`L23-47`）：
       - `embeddedTempRootExecutor` 透传实现 `InteractiveExecutor.Interact`、`EmergencyCleaner.EmergencyCleanup` 与 `PlanSidecarEmergencyCleanup`；
       - 在 `newEmbeddedSofaWorkerExecutor`（`server_cmd.go:915-928`）与 `buildSofaRuntimeExecutors`（`worker_cmd.go:676-702`）中通过共享工厂**无条件注入活跃的 `*runner.SofaSidecarOpener`**（`workerExecutor.SessionLauncher != nil` 时复用作为 `ContainerLauncher`，为 `nil` 时如 `sofa server --dev` 与无 `--state-dir` 的 `sofa worker` 回落 `&runner.SidecarExecutor{Installer: harnessinstaller.NewInstaller(), StartTimeout: 2 * time.Minute}`，保留 `SidecarExecutor.hostLauncher()` 的 `GIT_OPTIONAL_LOCKS=0` 隔离，绝不误退化为 `ClosedSidecarOpener{}`）；
       - 在 `internal/cli/worker_emergency_cleanup.go` 的 `newEmergencyWorkloadCleanupPlan` 中，从 `executors.Lookup(runner.SofaWorkerExecutorName)` 捕获 `PlanSidecarEmergencyCleanup()` 快照闭包并与 `engine.PlanForceCleanupContainers()` 组合执行（**绝不重复调用 `SofaWorkerExecutor.EmergencyCleanup` 避免二次清扫容器**），保障 `285e` 删除 `w.sidecar.SnapshotCleanup()` 后生产 E-Stop 仍能精确清理在途 sidecar。
  3. **将 `internal/server` 的 REST（`sidecar_handlers.go`）与 MCP（`mcp_port.go`）统一桥接至 `nib/client.InteractTask` / `InteractTaskStream`**：
     - 在 `internal/server/nib_proxy.go` 新增可选子接口 **`NibInteractClient`**（**严禁修改 `NibClient` 既有 6 个方法**，零破坏 9+ 处测试桩；`*nibclient.Client` 直接满足）：
       ```go
       type NibInteractClient interface {
           InteractTask(ctx context.Context, taskID string, req nibclient.InteractTaskRequest) (*nibclient.InteractTaskResponse, error)
           InteractTaskStream(ctx context.Context, taskID string, req nibclient.InteractTaskRequest, onEvent func(nibclient.InteractEvent) error) error
       }
       ```
     - 在 `internal/server/server.go` 为 `Server` 增加懒初始化且带 `closed` 门闩的 `sidecarStreamCtx`/`sidecarStreamCancel`/`sidecarStreamsWG`（裸 `&Server{}` 测试字面量零 panic），并在 **`Server.StopPublic()` 与 `Server.Stop()` 两处均调用 `s.stopSidecarStreams()`**（避免 `shutdownDevServer` Stage 2 停止内嵌 `nib/server` 时被活跃 SSE 卡死）；`s.emitSidecarEvent` 必须对 `s == nil || s.hub == nil` 判空保护；
     - 在 `internal/server/sidecar_handlers.go` 与 `internal/server/mcp_port.go`（`L514-604`）：
       - 扩展 `sidecarTarget` 增加 `taskID string`、`generation uint64` 与 `isNib bool`（由 `resolveNibSidecarTarget` 填充，转发至 `InteractTaskRequest.Generation`）；
       - 抽取共享 `*Server` 辅助方法 `sidecarAsk` / `sidecarGet` / `sidecarReset` 供 REST（`handleSidecarAsk/Get/Reset`）与 MCP（`MCPSidecarAsk/Get/Reset`）共同调用（非 nib 传统节点回落 `s.cfg.Backend.Sidecar*` 零回归）；
       - **`sidecarAsk`（nib 模式完整 SSE 握手与帧还原协议）**：
         - 生成 `interactionID := "sc-" + uuid.NewString()`，以唯一通道 `Channel: "sidecar-" + interactionID`、`Method: "ask"`、`Generation: target.generation` 发起 `InteractTaskStream`（避免 `nib/worker` 通用通道忙锁误拒合法 `reset: true` 与角色抢占）；
         - 派生 `streamCtx, streamCancel := context.WithTimeout(s.sidecarStreamContext(), runner.DefaultSidecarTurnTimeout+30*time.Second)`；**若 `r.Context().Done()` 在收到 `turn_started` 之前触发，必须立即调用 `streamCancel()` 防止僵尸 turn 泄漏**；
         - **握手前循环**：容忍 `turn_started` 之前到达的 `session_closed` 帧并即时转发 `s.emitSidecarEvent`；收到 `turn_started` 后转发 `payload.Event` 并向 REST 返回 `202 Accepted + SidecarAskResponse`（向 MCP 返回 `SidecarAskResult`）；若握手前收到 `rejected`/`failed`/非空 `ErrorCode`/流提前 EOF/`*nibclient.APIError`，精确映射至 Stage 11 冻结的 8 错误码（`INVALID_INPUT` → `400 INVALID_ARGUMENT`；`STALE_PROCESS`/`TASK_NOT_RUNNING`/`TASK_NOT_FOUND` → `409 NODE_NOT_RUNNING`；`INTERACT_BUSY` → `409 SIDECAR_BUSY`；`UNSUPPORTED_CAPABILITY` → `422 UNSUPPORTED_CAPABILITY`；`SESSION_NOT_FOUND` → `404 SESSION_NOT_FOUND`；`INTERACT_TIMEOUT`/`WORKER_STOPPING`/`TASK_SERVICE_*`/`BAD_GATEWAY`/传输错 → `503 WORKER_UNAVAILABLE`）；
         - **握手后帧元数据回填与断流兜底**：对后续帧反序列化 `SidecarEvent` 时，若遇 `285b` `StreamScrubber.Flush()` 产生的仅含 `{"text":"<tail>"}` 的 `delta`/`reasoning_delta` 帧，或 `285b`/`285c` 产生的空载荷合成 `failed` 帧，**必须用 `turn_started` 记录的 `RunID`/`NodeAddr`/`Epoch`/`TurnID`/`SidecarSessionID`/`SourceRole`/`SourceSessionID` 及 `ev.EventType`（`"delta"` → `SidecarEventDelta`、`"reasoning_delta"` → `SidecarEventReasoningDelta`、`"failed"` → `SidecarEventTurnFailed` + `ev.ErrorMessage`）补全信封后再推送 `s.emitSidecarEvent`**（防止 `WSHub` 或 `runs_ask.go:383` 因空 `RunID`/`TurnID` 丢弃回答尾部）；若流在未收到终端帧前异常中断且服务端未关闭，补发完整元数据的合成 `SidecarEventTurnFailed`；
       - **`sidecarGet`**：调用同步 `InteractTask(Method: "get", Channel: "sidecar", Generation: target.generation)`，解码 `SidecarGetResponse`（确保 `Roles != nil`）；遇 `TASK_NOT_RUNNING`/`TASK_NOT_FOUND`/`STALE_PROCESS` 返回 Stage 11 乐观空响应 `emptySidecarGetResponse()`；
       - **`sidecarReset`**：调用同步 `InteractTask(Method: "reset", Channel: "", Generation: target.generation)`，先转发 `resp.Events` 中任何 `session_closed` 事件至 `s.emitSidecarEvent`，再解码 `SidecarResetResponse`；遇 `TASK_NOT_RUNNING`/`TASK_NOT_FOUND`/`STALE_PROCESS` 返回幂等 `SidecarResetResponse{Closed: false}`。
- **严禁触碰的禁区**：
  - 严禁在本片删除 `nib/worker/sidecar*.go`、`nib/worker/executor/sessions.go`、`RegisterSession` 或 `internal/worker/runner/sofa_sidecar_bridge.go`（全部留待紧邻分片 `285e` 一次性清净）；
  - 严禁修改 `internal/server.NibClient` 既有 6 个方法签名；严禁改动 Stage 11 冻结的 8 个错误码或 `sofa.node.sidecar` WebSocket 事件格式。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `internal/worker/runner/sidecar_manager.go` | 按 `taskID` 索引的 `SidecarManager`（并发/抢占/idle/`LLMQuestion` 与 `bundle.secrets` 脱敏/严格落盘序/`SnapshotCleanup`） |
| Create | `internal/worker/runner/sofa_worker_interact.go` | `SidecarTurnStartedPayload` 与 `SofaWorkerExecutor.Interact`（`ask`/`get`/`reset` 及事件映射） |
| Modify | `internal/worker/runner/sofa_worker_executor.go` | `L1986`/`L2008-2051`/`L2664` 挂载 `SidecarOpener`、`Execute` 复用 `bundle.request.LiveSessions` 注册与 `PlanSidecarEmergencyCleanup`/`EmergencyCleanup` |
| Modify | `internal/cli/server_cmd.go` | `L915-965` `embeddedTempRootExecutor` 透传 `Interact`/`EmergencyCleanup`/`PlanSidecarEmergencyCleanup`；`newEmbeddedSofaWorkerExecutor` 注入 `SidecarOpener` |
| Modify | `internal/cli/worker_cmd.go` | `L676-702` `buildSofaRuntimeExecutors` 无条件为 `SofaWorkerExecutor` 注入活跃 `SidecarOpener` |
| Modify | `internal/cli/worker_emergency_cleanup.go` | `L23-47` `newEmergencyWorkloadCleanupPlan` 组合 `PlanSidecarEmergencyCleanup()` 快照闭包与容器清理计划 |
| Modify | `internal/server/nib_proxy.go` | 新增可选子接口 `NibInteractClient` 与 `proxy.supportsInteract` / `interactTask` / `interactTaskStream` |
| Modify | `internal/server/server.go` | 懒初始化 `sidecarStreamCtx`/`sidecarStreamsWG`，并在 `StopPublic()` 与 `Stop()` 两处排空；`emitSidecarEvent` 判空保护 |
| Modify | `internal/server/sidecar_handlers.go` | 抽取共享 `sidecarAsk/Get/Reset`（含 `generation`、握手前 `session_closed` 容忍与取消、flush 尾部与合成 `failed` 元数据回填、8 错误码映射） |
| Modify | `internal/server/mcp_port.go` | `L514-604` `MCPSidecarAsk/Get/Reset` 改为复用共享 `sidecarAsk/Get/Reset`，完整保持 MCP 提示词围栏与错误映射 |
| Create | `internal/worker/runner/sofa_worker_interact_test.go` | 覆盖 `SidecarManager` 并发/抢占/`LLMQuestion`+`bundle.secrets` 脱敏/时序/`SnapshotCleanup` 与 `Interact` 帧映射 |
| Create | `internal/server/sidecar_interact_bridge_test.go` | 覆盖 REST 与 MCP nib 桥接、`202`+握手前 `session_closed`+取消、`285b` flush 尾部回填、断流合成 `turn_failed`、8 错误码、`StopPublic`/`Stop` 零泄漏 |

---

## 3. 实施要点与验收门禁

1. **Stage 11 契约零回归与并发安全不变量**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；`Execute` 严禁构造第二个 `LiveSessionRegistry` 必须复用 `bundle.request.LiveSessions`；`sidecarAsk` 握手前取消 `r.Context()` 必须立即 `streamCancel()`，握手后后台 SSE 协程解绑 `r.Context()` 并在 `StopPublic()`/`Stop()` 排空；对 `285b` flush 尾帧与空载荷 `failed` 帧必须回填完整 `SidecarEvent` 信封字段；`embeddedTempRootExecutor` 与 `worker_emergency_cleanup.go` 必须完整接线 `Interact` 与 `PlanSidecarEmergencyCleanup`。
2. **验收命令**：
   - `go test -race ./internal/worker/runner/... ./internal/server/... ./internal/cli/... ./internal/mcpserver/...`
   - `go run ./scripts/check-go-quality.go`
