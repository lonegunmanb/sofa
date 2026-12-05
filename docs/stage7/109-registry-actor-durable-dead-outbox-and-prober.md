# 分片 109：`ProcessRegistryActor` 持久化失联发件箱与带 `ProbeNonce` 栅栏的锁外健康探测

## 1. 目标与边界

本分片改造全局单例 `internal/actor/registry`（`ProcessRegistryActor`），彻底根除集群级槽位管理器的两大可靠性与延迟隐患（H1, H4, P1-4）：

1. **持久化失联驱逐发件箱（`PendingDeadAcks`）替代易丢消息的裸 `go func`**：
   - 现有 `daprDeadNotifier` 在驱逐死亡 Worker 时仅启动无持久化的裸 Goroutine 重试 `5 × 200ms`（共 1s），一旦进程重启或目标 `NodeActor`/`MergeActor` 忙超 1s，`OnWorkerDead` 即永久丢失；
   - 在 `persistedRegistryState` 中新增持久化切片 `PendingDeadAcks []PendingDeadNotice`（随进程置 `DEAD` 及清理租约**同事务落盘**）；
   - 当注入 `RelayPublisher != nil` 时，通过 `RelayPublisher.PublishOutbox`（边界 `protocol.BoundaryRegistryToOwner`）异步投递 `OnWorkerDead`，并新增导出方法 `AckOutbox(ctx, req *protocol.AckOutboxReq) (*protocol.AckOutboxResp, error)` 消账，由现有的周期性健康检查 Reminder 兼任兜底补发器！
2. **疑似失联 Worker `Ping` 移出全局单例锁 + `ProbeNonce` 单调防重栅栏**：
   - 现有 `ReminderCall` 在全局唯一 `ProcessRegistryActor` 的 Dapr Turn 内串行网络 `Ping`，多台机器断网时会卡住全集群 `AllocateSlot` 与 `Heartbeat`；
   - 引入锁外异步探测回调 `ProbeDispatcher` 与带**心跳时间戳 + 单调 `ProbeNonce` 双重栅栏**的回写方法 `ReportProbeResults(ctx, req *ReportProbeResultsReq) (*ReportProbeResultsResp, error)`：确保网络 `Ping` 100% 在 Actor Turn 之外并发执行，且当慢 `Ping` 跨周期重叠或 `ReportProbeResults` 发生网络重传时，**绝不会双倍累加 `ConsecutiveFailures` 提前误判健康/抖动 Worker 死亡**！

**前置依赖**：`106`。

---

## 2. 涉及包与文件清单（严格限定 3 个文件）

- `internal/actor/registry/types.go`（扩展 `ProcessRecord` 探测栅栏字段，新增 `PendingDeadNotice`、`ProbeTargetSnapshot`、`ProbeResultItem`、`ReportProbeResultsReq/Resp`、`Options.RelayPublisher`、`Options.ProbeDispatcher`）
- `internal/actor/registry/actor.go`（实现 `PendingDeadAcks` 持久化与 `AckOutbox`、`ProbeNonce` 在途防重叠派发与 `ReportProbeResults`）
- `internal/actor/registry/registry_test.go`（保留既有全部单测兼容，新增崩溃重启不丢 `OnWorkerDead`、慢 `Ping` 零阻塞 `AllocateSlot`、重叠/重传探测不双倍扣减 `ConsecutiveFailures`、新鲜 `Heartbeat` 覆盖旧探测单测）

> **严禁越界修改**：本分片只修改 `internal/actor/registry/` 下的上述 3 个文件，严禁修改其他包！

---

## 3. 保姆级实现细则与防坑约束

### 3.1 新增持久化结构与 `ProbeNonce` 栅栏字段（`types.go`）

1. 在 `ProcessRecord` 中新增两个内部探测协调字段（向后兼容 JSON 序列化）：
   ```go
   ProbeNonce        uint64    `json:"probe_nonce,omitempty"`
   ProbeDispatchedAt time.Time `json:"probe_dispatched_at,omitempty"`
   ```
2. 新增发件箱与探测消息结构：
   ```go
   // PendingDeadNotice persists one unacknowledged OnWorkerDead delivery to an owner actor.
   type PendingDeadNotice struct {
       MessageID      string                 `json:"message_id"`
       OwnerActorType string                 `json:"owner_actor_type"`
       OwnerActorID   string                 `json:"owner_actor_id"`
       Notice         WorkerDeadNotification `json:"notice"`
       CreatedAt      time.Time              `json:"created_at"`
   }

   // ProbeTargetSnapshot captures one SUSPECT worker to probe outside the actor turn.
   type ProbeTargetSnapshot struct {
       ProcessID           string    `json:"process_id"`
       AppID               string    `json:"app_id"`
       ProbeNonce          uint64    `json:"probe_nonce"`
       SnapshotHeartbeated time.Time `json:"snapshot_heartbeated"`
   }

   // ProbeResultItem carries one out-of-turn Ping outcome back to ReportProbeResults.
   type ProbeResultItem struct {
       ProcessID           string    `json:"process_id"`
       ProbeNonce          uint64    `json:"probe_nonce"`
       SnapshotHeartbeated time.Time `json:"snapshot_heartbeated"`
       Healthy             bool      `json:"healthy"`
       ErrorMessage        string    `json:"error_message,omitempty"`
   }

   type ReportProbeResultsReq struct {
       Results []ProbeResultItem `json:"results"`
   }

   type ReportProbeResultsResp struct {
       DeadProcesses int `json:"dead_processes"`
   }
   ```
   - **确定性 `MessageID`**：`fmt.Sprintf("dead|%s|%s|%s|%s", ownerType, ownerID, notice.ProcessID, notice.LeaseID)`；
   - 在 `persistedRegistryState` 中新增 `PendingDeadAcks []PendingDeadNotice `json:"pending_dead_acks,omitempty"``，**必须在 `persistedRegistryState.clone()` 中执行 `slices.Clone(s.PendingDeadAcks)` 深拷贝**！

### 3.2 `ProbeNonce` 防重叠派发与 `ReportProbeResults` 双重栅栏（核心防坑点！）

1. **在 `Heartbeat` 收到新鲜心跳时**：
   - 将 `proc.ProbeDispatchedAt = time.Time{}` 清零（并递增 `proc.ProbeNonce++` 作废任何仍在飞行的旧探测！）。
2. **在 `ReminderCall` 收集 `SUSPECT` 探测目标时（当 `a.probeDispatcher != nil`）**：
   - 定义在途探测宽限期 `probeInFlightGrace := a.pingTimeout + 2*time.Second`（若 `pingTimeout <= 0` 则默认 `5s`）；
   - 遍历 `state.Processes`：当 `proc.Status == StatusSuspect` 时：
     - 若 `!proc.ProbeDispatchedAt.IsZero() && now.Sub(proc.ProbeDispatchedAt) < probeInFlightGrace`：**说明上一轮 `Ping` 仍在飞行未超时，本轮直接跳过不重复派发**！
     - 否则：递增 **`proc.ProbeNonce++`**，记录 `proc.ProbeDispatchedAt = now`，写回 `state.Processes[pid] = proc`，置 `changed = true`，并将 `{ProcessID, AppID, ProbeNonce: proc.ProbeNonce, SnapshotHeartbeated: proc.LastHeartbeatAt}` 加入 `targets`！
   - 若 `changed` 则 `saveState`；释放 `a.mu.Unlock()` 后：
     1. 若 `a.relayPublisher != nil` 且存量 `PendingDeadAcks` 非空，调用 `a.publishPendingDeadAcksAsync(ctx)` 补发待确认死亡通知；
     2. 若 `len(targets) > 0`，调用 `a.probeDispatcher(targets)` 非阻塞投递到锁外并发探测池，**`< 5ms` 立即退出 `ReminderCall`**！
   - **双模兼容**：当 `a.probeDispatcher == nil`（既有单元测试桩）时，保持原有的同步 `prober.Ping` 循环不变，老测试 100% 零改动通过！
3. **在 `ReportProbeResults(ctx, req *ReportProbeResultsReq)` 归约探测结果时**：
   - 加 `a.mu.Lock()` 加载 `state`，遍历 `req.Results`：
     1. 定位 `proc, ok := state.Processes[item.ProcessID]`；若 `!ok || proc.Status != StatusSuspect` → `continue`；
     2. **栅栏 1（心跳新鲜度）**：若 `proc.LastHeartbeatAt.After(item.SnapshotHeartbeated)` → `continue`；
     3. **栅栏 2（`ProbeNonce` 单调一次性核销）**：若 `item.ProbeNonce == 0 || item.ProbeNonce != proc.ProbeNonce || proc.ProbeDispatchedAt.IsZero()` → **`continue` 静默忽略**！（因为一旦某轮 `ProbeNonce` 已核销并把 `ProbeDispatchedAt` 置零，无论是重传的第二次 `ReportProbeResults` 还是已过期的上一代慢 `Ping`，都会在此被 100% 拦下，绝不会双倍累加 `ConsecutiveFailures`！）
     4. 核销在途标记：`proc.ProbeDispatchedAt = time.Time{}`；
     5. 若 `item.Healthy`：恢复 `proc.Status = StatusHealthy`、`proc.ConsecutiveFailures = 0`、`proc.LastProbeError = ""`；
     6. 若 `!item.Healthy`：`proc.ConsecutiveFailures++`；达到 `a.deadThreshold` 时置 `StatusDead`、调用 `purgeProcessLeasesLocked`；当 `a.relayPublisher != nil` 时将 `PendingDeadNotice` 追加进 `state.PendingDeadAcks`（按 `MessageID` 去重）；
   - `saveState` 解锁后，若 `a.relayPublisher != nil` 且本次新增了 `PendingDeadAcks`，立即调用 `a.publishPendingDeadAcksAsync(ctx)` 经 `RelayBus` 投递！

### 3.3 `AckOutbox` 消账实现

- `AckOutbox(ctx, req *protocol.AckOutboxReq) (*protocol.AckOutboxResp, error)`：
  - 查表 `LookupOutboxTransition(BoundaryRegistryToOwner, OutboxPendingAck, req.Verdict)`；
  - 当 `directive.ClearOutboxItem` 为真时，加锁移除 `state.PendingDeadAcks` 中匹配 `MessageID` 的项并 `saveState`，返回 `{Cleared: changed, Empty: len(state.PendingDeadAcks) == 0}`。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`TestProcessRegistryActor_DeadWorkerOutboxSurvivesRestartAndSettlesViaAckOutbox`**：
   - 注入 `RelayPublisher`，令持有 2 个租约的 Worker 探死产生 2 条 `PendingDeadAcks`；模拟首次目标不可用后销毁并基于同一 `StateManager` 重建 `ProcessRegistryActor`，触发 `ReminderCall` 验证 2 条 `OnWorkerDead` 均补发成功并经 `AckOutbox` 清空至 `0`。
2. **`TestProcessRegistryActor_ProbeNoncePreventsDoubleFailureOnOverlappingOrRetriedReport`**：
   - `deadThreshold = 2`：触发一次 `ReminderCall` 拿到 `ProbeNonce = 1`；在未过期窗口内再次触发 `ReminderCall` 断言不会重复派发；随后将同一份 `{ProbeNonce: 1, Healthy: false}` 提交 `ReportProbeResults` **连续调用 2 次**，断言第 2 次被 `ProbeNonce` 栅栏拦截，`ConsecutiveFailures` 严格等于 **`1`**（仍为 `SUSPECT`，绝不误判为 `DEAD`）！
3. **`TestProcessRegistryActor_AsyncProbeDispatcherDoesNotBlockAllocateSlotAndHonorsFreshHeartbeat`**：
   - 慢 `Ping` 在途期间 `AllocateSlot` `< 5ms` 成功；若慢 `Ping` 期间收到新鲜 `Heartbeat`，迟到的失败 `ReportProbeResults` 被忽略，进程保持 `HEALTHY`。
