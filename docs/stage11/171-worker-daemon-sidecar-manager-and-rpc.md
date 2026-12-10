# 分片 171：WorkerDaemon 单旁路会话管理器、流式 PubSub 与 3 个 Dapr RPC（`internal/worker/daemon`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [sidecar-ask-native-fork-design.md](./sidecar-ask-native-fork-design.md)（尤其 D3、D4、D5、D8）。
> **前置依赖**：`170`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 定义独立 PubSub 主题常量 `SidecarEventsTopic = "sofa.node.sidecar"` 与结构化事件 DTO `SidecarEvent`（`run_id`、`node_addr`、`epoch`、`sidecar_session_id`、`source_role`、`source_session_id`、`turn_id`、`kind`、`text`、`tool_call_id`、`tool_name`、`error`、`timestamp`）：
     - `kind` 枚举：`sidecar.turn_started`、`sidecar.delta`、`sidecar.reasoning_delta`、`sidecar.tool_start`、`sidecar.tool_complete`、`sidecar.turn_completed`（**必须在 `Text` 字段携带本轮完整脱敏后的最终 `answer` 全文**，供背压丢帧兜底）、`sidecar.turn_failed`、`sidecar.session_closed`；
     - **流式滑窗脱敏**：消费 `harnessruntime.Event` 时，针对 `sidecar.delta` 与 `sidecar.reasoning_delta` 严禁逐块调无状态 `Redactor.Scrub`；必须按流通道维护 `pending []byte` 尾缓冲并调用 `Redactor.ScrubStreamChunk(buf, maxHoldback)`，在 turn 结束/失败收尾时将残余 `pending` 经 `Redactor.Scrub` 一次性 flush；
     - **`turn_id` 唯一关联**：`SidecarManager.Ask` 预生成 `sidecarTurnID := "sturn-" + uuid.NewString()`，在 `202` 响应、`SidecarTurnRecord.TurnID` 与所有 `SidecarEvent.TurnID` 中全程使用该值（忽略 `GRPCSession.RunTurn` 内部自建的 `TurnSummary.TurnID`）。
  2. 新增 **`SidecarManager`**（归属 `WorkerDaemon`，按 `(run_id, node_addr, epoch)` 索引，每节点槽位自带独立生命周期串行锁 **`opMu`**）：
     - **每节点单旁路会话 + 前置占位防并发双容器**：`Ask` 在释放主锁执行耗时的容器启动与 `OpenSession` 同步握手之前，必须先占位 `busy` 与 `turnCancel`；
     - **同角色防重入 vs 一步抢占重置**：
       - 同角色普通追问（`reset == false` 且解析后的目标 `session_role` 与当前活跃旁路一致）遇 `busy` 立即返回 `ErrSidecarBusy`（`SIDECAR_BUSY`）；
       - **`POST` 携带 `reset: true`**、**`POST` 切换到不同 `session_role`** 以及 **`DELETE`（`Reset`）** 在节点槽位 `opMu` 下执行**一步抢占**（防双抢占并发踩踏，且绑定有界握手/清理超时如 `30s`）：立即 `turnCancel()` 取消在途握手或 `RunTurn`、等待旧实例 `Close` 完成并发布 `sidecar.session_closed`、清空内存 `turns`，随后对 `Ask` 立即从目标源会话最新状态重新 fork；
       - **Epoch 围栏失配与同角色跨轮连续性**：
         - 当请求携带的 `(run_id, node_addr, req.Epoch)` 在 Worker `SidecarManager` 中未注册或已清理（如控制面读完 `NodeActor` 后节点刚退出或进入新 Epoch）：`Ask` 统一返回结构化错误码 `NODE_NOT_RUNNING`；`Get` 返回 `{Running: false, Supported: false, Roles: []}`；`Reset` 幂等返回 `{Closed: false}`，绝不返回未分类的内部错误；
         - 当同一 Epoch 内主会话经历多轮重做/重开更新了 `LiveSessionRegistry` 中某角色的 `SessionID` 时：若当前活跃旁路会话正处于该角色且新 `Ask` 请求 `reset == false`，**继续复用当前活跃旁路会话执行多轮追问**以保持上下文连续；仅在 `reset == true` 或切换到另一角色时，才读取 `LiveSessionRegistry` 当前最新 `SessionID` 重新 fork；
     - **双超时保护**：每次后台 `RunTurn` 强制使用 `context.WithTimeout(nodeExecCtx, m.turnTimeout)`（默认 `DefaultSidecarTurnTimeout = 10 * time.Minute`，可配置/注入），超时自动取消、标记 `failed`、发布 `sidecar.turn_failed` 并释放 `busy`；轮次结束后启动空闲计时器（默认 `10m`，可配置），到期自动 `Close` 并发布 `sidecar.session_closed`；
     - **原始问题与 LLM 围栏分离**：`SidecarAskRequest` 携带原始 `Question`（经脱敏存入 `SidecarTurnRecord.Question`）与可选 `LLMQuestion`（非空时作为实际传给 `SidecarSession.RunTurn` 的 prompt，供 `174` MCP 围栏与原始展示解耦）；
     - **4 路径全量清理**：`runNodeTask` 的 `defer CleanupNode`、`handleAbortNodeInvocation`、`WorkerDaemon.selfFenceAndRotate`（清理全部在跑旁路容器防止跨代僵尸容器）与 `WorkerDaemon.Stop`。
  3. 在 `WorkerDaemon` 中将 `reg := runner.NewLiveSessionRegistry()` 接入 `nodeTask`、`SidecarManager.RegisterNode(...)` 及 `execReq.LiveSessions = reg`（经 `RunnerNodeExecutor.ExecuteNode` 传入 `WorkerRunner.Run`），并注册 3 个 Dapr Service Invocation 服务端处理器：
     - `sidecar_ask` → `SidecarAskRequest` / `SidecarAskResponse`
     - `sidecar_get` → `SidecarGetRequest` / `SidecarGetResponse`
     - `sidecar_reset` → `SidecarResetRequest` / `SidecarResetResponse`
     - **Dapr 业务错误信封契约（防被吞为传输层 `503`）**：上述 3 个 Response DTO 均内置可选字段 `ErrorCode string`（`json:"error_code,omitempty"`）与 `Error string`（`json:"error,omitempty"`）。凡属业务前置校验或状态拒绝（`INVALID_ARGUMENT`、`NODE_NOT_RUNNING`、`SESSION_NOT_FOUND`、`UNSUPPORTED_CAPABILITY`、`SIDECAR_BUSY`），服务端 Handler **必须返回 `(marshalInvocationContent(resp), nil)`**（通过正常 JSON 载荷传回 `error_code`），不得返回非 `nil` 的 Go `error`（否则会被 Dapr Sidecar 包装为通用 gRPC `Internal` 错误而与 Worker 失联混淆）。
  4. 新增纯客户端调用封装 **`internal/worker/daemon/sidecar_client.go`**（导出 `*SidecarRPCError{Code, Message}` 及 `InvokeSidecarAsk` / `InvokeSidecarGet` / `InvokeSidecarReset`，直接基于 `daprclient.Client`）：
     - 当 `c.InvokeMethodWithContent` 本身返回非 `nil` 错误（Dapr 路由不可达、超时、连接拒绝）时，直接返回底层传输错误供 `172` 映射为 `503 WORKER_UNAVAILABLE`；
     - 当 JSON 解码成功且 `resp.ErrorCode != ""` 时，还原并返回 `*SidecarRPCError{Code: resp.ErrorCode, Message: resp.Error}` 供 `172` 精确映射为 `400`/`404`/`409`/`422`，**零触碰禁区 `internal/actor/**`**。
- **严禁触碰的禁区**：
  - 严禁向 `nodeLogPipeline`、BlobStore 主日志、`sofa-events`（`daemon.EventsTopic`）或 `NodeActor` 写入任何旁路事件；
  - 严禁修改 `internal/actor/**`、`internal/server/**`（留给 `172`）、`internal/cli/**`、`internal/mcpserver/**`、`web/**`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `internal/worker/daemon/sidecar_types.go` | `SidecarEventsTopic`、`SidecarEvent`、`SidecarTurnRecord`、3 组 RPC Request/Response DTO（含 `Question` / `LLMQuestion`）与结构化错误码常量（`NODE_NOT_RUNNING`、`SESSION_NOT_FOUND`、`UNSUPPORTED_CAPABILITY`、`SIDECAR_BUSY`） |
| Create | `internal/worker/daemon/sidecar_manager.go` | `SidecarManager`（`opMu` 串行锁、前置 `busy` 占位、一步抢占重置、单轮硬超时 + 空闲回收、`ScrubStreamChunk` 滑窗脱敏、`sofa.node.sidecar` 发布、`CleanupNode` / `CleanupAll`） |
| Create | `internal/worker/daemon/sidecar_client.go` | `InvokeSidecarAsk` / `InvokeSidecarGet` / `InvokeSidecarReset` Dapr Service Invocation 客户端封装 |
| Modify | `internal/worker/daemon/daemon.go` | `nodeTask` 挂接 `LiveSessionRegistry` 与 `execReq.LiveSessions`；注册 `sidecar_ask`/`sidecar_get`/`sidecar_reset`；在 `runNodeTask` defer、`handleAbortNodeInvocation`、`selfFenceAndRotate` 与 `Stop` 全路径回收旁路 |
| Create | `internal/worker/daemon/sidecar_manager_test.go` | 覆盖全部关键路径的 Tier 1 单测（见 §3） |

---

## 3. 必测场景与验收标准

1. **单会话 + 多轮追问**：第 1 次提问触发 1 次 `Open(ForkFromSessionID)`；第 2 次同角色提问复用同一个 `SidecarSession`，`Get` 返回 2 条完整 turn 记录且 `turn_id` 与所有事件一致。
2. **同角色防重入 vs 一步抢占**：Turn 1 在途（含首次握手窗口）时，同角色普通 `Ask` 返回 `SIDECAR_BUSY`；而 `reset: true`、切换 `session_role` 或 `Reset`（`DELETE`）均立即取消旧轮次、关闭旧容器、发布 `sidecar.session_closed` 并（对 `Ask`）立刻启动新 fork，双抢占并发时受 `opMu` 串行化不拉起双容器。
3. **双超时与 4 路径回收**：单轮硬超时自动标记 `failed` 并释放 `busy`；空闲超时自动 `Close`；节点退出、`abort_node`、`selfFenceAndRotate` 与 `Stop` 均立即清理旁路容器。
4. **跨 chunk 滑窗脱敏与零主线污染**：跨两个 delta chunk 切开的密钥被 `ScrubStreamChunk` 完整脱敏；`sidecar.turn_completed.Text` 携带完整脱敏后 `answer`；断言 `daemon.EventsTopic`（`"sofa-events"`）收到 0 条旁路事件，所有旁路事件只发往 `"sofa.node.sidecar"`。
5. **测试验证**：`gofmt` + `go vet ./...` + `go test ./internal/worker/... -count=1` + 全仓 `go test ./... -count=1` 全绿。
