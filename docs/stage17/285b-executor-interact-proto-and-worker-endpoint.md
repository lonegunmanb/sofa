# 分片 285b：增量新增 `ExecutorPlugin.Interact` v2 协议、`v2 -> v1` 降级与 `nib/worker` `/interact_task`

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§1、§2、§3.3）与前置分片 [285a-purge-sofa-adapter-and-gatekeeper-marker-from-nib-worker.md](./285a-purge-sofa-adapter-and-gatekeeper-marker-from-nib-worker.md)。
> **所属阶段**：Stage 17 Track A（`Interact` 旁路交互协议第 1 片，增量引入、零破坏既有 `sidecar_*` 与 `RegisterSession`）
> **前置依赖**：`285a`。
> **工作量预算**：`C=3, B=2, L=1 (增量修改面 executor.proto(320) + aliases.go(112) + spi.go(199) + grpccontrol/control.go(251) + process/plugin.go 握手与 Interact 段(~150) + worker/{interact.go 新增, handlers/execute/emergency_stop/worker 局部接线} ≈ 1,400 LOC), S=2, G=2 (proto 生成与跨进程 gRPC 流式回归) => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **增量扩展 `nib/proto/nib/executor/v1/executor.proto` 新增 `ExecutorPlugin.Interact`（暂保留 `RegisterSession` 直至 `285e`）与 `v2 -> v1` 握手协商**：
     - 在 `executor.proto` 新增 `rpc Interact(InteractRequest) returns (stream InteractEvent)`、`InteractRequest{task_id, lease_id, interaction_id, channel, method, payload_json}` 与 `InteractEvent{interaction_id, event_type, payload_json, terminal, error_code, error_message}`；重新生成 `nib/pkg/nibexecutor/v1/{executor.pb.go, executor_grpc.pb.go}`；在 `pkg/nibexecutor/v1/aliases.go` 增量补充 `ExecutorPlugin_Interact_FullMethodName`、`InteractRequest`、`InteractEvent`、`ExecutorPlugin_Interact{Client,Server}` 别名；
     - 在 `nib/worker/executor/grpccontrol/control.go:20` 的 **`freeTextFields`** 映射中新增 **`"nib.executor.v1.InteractEvent": {6: true}`**（自动修复 `error_message` 非法 UTF-8，防止 gRPC `InvalidArgument` 中断流）；
     - 在 `nib/worker/executor/spi.go` 新增 `ErrUnsupportedCapability`、`InteractRequest`、`InteractEvent` 与可选 SPI 接口 `InteractiveExecutor`：
       ```go
       var ErrUnsupportedCapability = errors.New("nib worker: executor does not support capability")

       type InteractiveExecutor interface {
           Interact(ctx context.Context, req InteractRequest, emit func(InteractEvent) error) error
       }
       ```
     - **精确 `v2 -> v1` 握手降级策略（`nib/worker/executor/process/plugin.go`）**：
       - `ProtocolVersion = 2`；`pluginInstance.handshake` 先发 `ProtocolVersion: 2`，若收到 `codes.FailedPrecondition`（如尚未切流的 `cmd/sofa-executor` `v1` 二进制）则**精确重试一次 `ProtocolVersion: 1`**；
       - 仅接受协商版本 `1` 或 `2`（仍拒绝 `0` 或 `> 2`，保障 `TestProcessExecutorExcludesFailedPluginsAndReaps` 全绿），在 `pluginInstance` 持久化 `negotiatedProtocolVersion uint32`；
       - `pluginInstance` 实现 `executor.InteractiveExecutor`：当 `negotiatedProtocolVersion < 2` 时直接短路返回 `executor.ErrUnsupportedCapability`；当 `v2` 插件返回 gRPC `codes.Unimplemented` 时映射为 `executor.ErrUnsupportedCapability`。
  2. **实现 `nib/worker` 通用租约围栏端点 `POST /interact_task`（含严格防密钥竞态释放顺序、精确线协议与 JSON 安全脱敏）**：
     - **捕获并统一调度确切执行器实例**：在 `nib/worker/handlers.go:234`（`beginStartReserve`）将 `w.executors.Lookup(req.Spec.Executor)` 返回的具体 `executor.TaskExecutor` 实例存入 `activeTask.exec`；在 `nib/worker/execute.go:45` 优先经 `act.exec.Execute(act.ctx, act.assign, rt)` 执行（仅 `act.exec == nil` 时回落 `w.executors.Execute`），彻底消除 `CompositeExecutor` 双实例分叉风险；
     - **零竞态任务退出与防密钥释放顺序（关键安全不变量）**：
       - 在 `activeTask` 新增 `interactWG sync.WaitGroup` 与在途交互取消表；`/interact_task` 在持有 `w.mu.Lock()` 验证 `act.phase == domain.PhaseRunning && !act.fenced` 后**立即在同一临界区内执行 `act.interactWG.Add(1)`**（并 `defer act.interactWG.Done()`），使 `Add` 与 `Wait` 严格串行、零 `-race` panic；
       - 每次交互上下文均从 `act.ctx` 派生（从而 `handleAbortTask` 调用 `act.cancel()` 时自动取消在途交互），同时在 `reset`、`emergency_stop.go`（E-Stop）、`worker.go`（`selfFence`/`stopActive`）显式调用 `cancelInteracts()`；
       - 调整 `nib/worker/execute.go:32-34` `runTask` 的 `defer` 顺序，保证 **LIFO 退出执行顺序严格为**：
         1. `w.settleActive(act)`（在 `w.mu` 下将 `act` 移出 `w.active`，阻断任何新 `/interact_task` 调用 `interactWG.Add(1)`）；
         2. `act.cancelAndWaitInteracts()`（取消全部在途交互并阻塞 `act.interactWG.Wait()`，直至所有 `StreamScrubber.Flush()` 与 `Clear()` 完成）；
         3. `act.clearSecrets()`（此时零并发读取者，彻底消除 `ResolvedSecrets.Clear()` 与流式脱敏竞态导致明文泄漏的安全洞）；
         4. `act.closeDone()`。
     - **精确围栏校验、并发锁与线协议（`nib/worker/interact.go` + `handlers.go` 注册 `POST /interact_task`）**：
       - **准入校验**（复用 `handlers.go:711` `writeError`）：
         - `w.stopping || w.stateMachine == nil` → `503 WORKER_STOPPING`；
         - `req.ProcessID != "" && req.ProcessID != w.processID` → `409 STALE_PROCESS`；
         - `TaskID == ""` 或 `Method == ""` → `400 INVALID_INPUT`；
         - `InteractionID == ""` 时由 Worker 自动生成 UUID 填入后再调用 `exec.Interact`，保证每帧 `InteractEvent.InteractionID` 非空；
         - `act` 不存在、非 `PhaseRunning`、`fenced` 或 `(Generation, Attempt, LeaseID)` 不匹配 → `409 TASK_NOT_RUNNING`；
       - **并发锁**：`method == "get"` 不占独占忙锁（允许与在途 `ask` 并发）；`method == "reset"` 抢占取消 `(TaskID, Channel)`（`channel == ""` 时取消该任务全部通道）在途交互后转发；其他方法按 `(TaskID, strings.ToLower(strings.TrimSpace(Channel)))`（空 channel 归一为 `"_default"`）加独占忙锁，冲突返回 `409 INTERACT_BUSY`；单次交互默认超时 `DefaultInteractTurnTimeout = 10m`；
       - **响应契约与流中错误兜底**：
         - **预检优先（首帧前）**：在写出 HTTP `200 OK` NDJSON 头之前，先完成准入校验与 `InteractiveExecutor` 断言；对于 `Stream == true` 模式，延迟到收到首帧 `InteractEvent` 时才写出 `200 OK` + `Content-Type: application/x-ndjson`（若 `v2` 插件在发出首帧前即返回 `ErrUnsupportedCapability`，仍以预检 `422 UNSUPPORTED_CAPABILITY` JSON 报错返回）；
         - **已发头后流中超时/失败**：一旦已写出 `200 OK` NDJSON 头，若在 `Terminal == true` 之前触发超时或错误，Worker 必须先 flush 全部活跃 `StreamScrubber`，再补发一帧合法的合成终端帧 `InteractEvent{InteractionID, EventType: "failed", Terminal: true, ErrorCode: "INTERACT_TIMEOUT" | "INTERNAL", ErrorMessage: scrubbed}`，绝不截断流；
         - **同步模式（`Stream == false`）固定返回结构**：返回 `Content-Type: application/json` 与固定信封 `InteractTaskResp{InteractionID string, Events []executor.InteractEvent, Terminal *executor.InteractEvent}`（若超时且未收到终端帧则返回 `504 INTERACT_TIMEOUT` 错误信封）；
       - **JSON 安全叶字段流式脱敏（绝不破坏 JSON 结构）**：
         - 仅对 `event_type ∈ {"delta", "reasoning_delta"}` 解码 JSON 对象并对其流式文本叶字段（`text`、`delta`、`content`、`message`）按 `(event_type, field)` 分配 `*secrets.StreamScrubber`（`act.secrets.StrictStream()`），**同一对象中的其余非流式兄弟字符串字段（以及非对象载荷）统一经 `ScrubJSON`/`ScrubStrict` 一次性脱敏**，每帧重编码为合法 JSON；
         - 对离散事件（`completed`/`failed`/`tool_event`/同步 `get`/`reset` 响应）与 `InteractEvent.ErrorMessage` 使用 `ScrubJSON`/`ScrubStrict` 一次性脱敏；
         - 发出 `Terminal == true` 前强制 flush 全部活跃 `StreamScrubber`（非空尾文本以合法 JSON 增量帧补发），且无条件 `defer scrubber.Clear()` 清零缓冲。
  3. **跨进程与安全边界单测**：
     - 扩展 `nib/worker/executor/process/helper_test.go`（`L195-295` `helperPluginServer` 新增 `v1`-only `FailedPrecondition` 握手模式与 `Interact` RPC 测试桩），并在 `process_test.go` 验证 `v2` 流式 `Interact`、`v2 -> v1` 降级与 `codes.Unimplemented -> ErrUnsupportedCapability`；
     - 在 `nib/worker/executor/grpccontrol/control_test.go` 补充 `InteractEvent.ErrorMessage` 非法 UTF-8 自动修复用例；
     - 新增 `nib/worker/interact_test.go`：验证全部准入码（`400`/`409`/`422`/`503`/`504`）、`get`/`reset`/`ask` 并发锁、已发头流中超时合成终端帧、跨 chunk 切分密钥的 JSON 叶字段脱敏 + 兄弟字段脱敏 + 尾部 flush、以及任务退出 `settleActive -> cancelAndWaitInteracts -> clearSecrets` 在 `-race` 下零明文泄漏。
- **严禁触碰的禁区**：
  - 严禁在本片删除 `RegisterSession`、`nib/worker/sidecar*.go`、`nib/worker/executor/sessions.go` 或改动 `internal/server/sidecar_handlers.go`（依次由 `285c` → `285d` → `285e` 渐进切换）；
  - 严禁触碰 `nib/server` 与 `nib/client`（留待紧邻分片 `285c`）；严禁 `nib/...` 导入 `internal/...`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/proto/nib/executor/v1/executor.proto` | 增量新增 `ExecutorPlugin.Interact`、`InteractRequest`、`InteractEvent`（暂保留 `RegisterSession`） |
| Modify | `nib/pkg/nibexecutor/v1/executor.pb.go` | 由 `protoc` 重新生成（严禁手改） |
| Modify | `nib/pkg/nibexecutor/v1/executor_grpc.pb.go` | 由 `protoc` 重新生成（严禁手改） |
| Modify | `pkg/nibexecutor/v1/aliases.go` | 增量补充 `Interact*` 方法名与类型别名 |
| Modify | `nib/worker/executor/grpccontrol/control.go` | `L20` `freeTextFields` 新增 `"nib.executor.v1.InteractEvent": {6: true}` |
| Modify | `nib/worker/executor/grpccontrol/control_test.go` | 补充 `InteractEvent.ErrorMessage` 非法 UTF-8 修复用例 |
| Modify | `nib/worker/executor/spi.go` | 新增 `ErrUnsupportedCapability`、`InteractRequest`、`InteractEvent` 与 `InteractiveExecutor` |
| Modify | `nib/worker/executor/process/plugin.go` | `ProtocolVersion = 2` 配合 `FailedPrecondition -> v1` 降级协商并实现 `InteractiveExecutor.Interact` |
| Modify | `nib/worker/executor/process/helper_test.go` | `L195-295` `helperPluginServer` 新增 `v1`-only 握手模式与 `Interact` 测试桩 |
| Modify | `nib/worker/executor/process/process_test.go` | 新增 `v2` `Interact` 流式传输、`v2 -> v1` 降级与 `Unimplemented` 映射单测 |
| Create | `nib/worker/interact.go` | 实现租约围栏 `/interact_task`、`InteractTaskResp`、并发锁、延迟发头/合成终端帧与 JSON 叶字段流式脱敏 |
| Modify | `nib/worker/types.go` | 新增 `InteractTaskReq`/`InteractTaskResp` 及 `activeTask.{exec, interactWG, interacts}` 字段 |
| Modify | `nib/worker/handlers.go` | `L234` 保存具体 `exec` 至 `activeTask`；注册 `POST /interact_task` |
| Modify | `nib/worker/execute.go` | `L32-34` 重排 LIFO `defer` 为 `settleActive -> cancelAndWaitInteracts -> clearSecrets -> closeDone`；`L45` 优先经 `act.exec.Execute` 派发 |
| Modify | `nib/worker/emergency_stop.go` | E-Stop 时取消全部在途 `Interact` 上下文 |
| Modify | `nib/worker/worker.go` | `selfFence` 与 `stopActive` 时取消全部在途 `Interact` 上下文 |
| Create | `nib/worker/interact_test.go` | 覆盖全部准入围栏、并发锁、流中超时终端帧、JSON 安全脱敏/flush 及退出竞态防明文泄漏 |

---

## 3. 实施要点与验收门禁

1. **安全与向后兼容铁律**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；`runTask` 必须严格满足 `settleActive -> cancelAndWaitInteracts -> clearSecrets` 顺序，杜绝退出窗口明文泄漏；流式脱敏仅作用于解码后的 JSON 叶字段并同步脱敏兄弟字段，`defer scrubber.Clear()` 无条件执行；`v2 -> v1` 降级保障现有 `cmd/sofa-executor` 二进制与全部 Stage-11 测试 100% 零回归。
2. **验收命令**：
   - `go test -race ./nib/worker/... ./pkg/nibexecutor/... ./cmd/sofa-executor/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
