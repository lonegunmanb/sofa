# Stage 5 P0 微切片 4：`bugfix-handoff-04-worker-delivery-ack`（底层工人交作业签收制与槽位租约保护）

> **所属批次**：[bugfix-handoff-protocol-overview.md](./bugfix-handoff-protocol-overview.md)（第 4 / 4 片）
> **前置依赖**：`bugfix-handoff-01-protocol-table`（与切片 `02`、`03` 修改文件完全正交）
> **独占文件范围**：
> - `internal/worker/daemon/daemon.go`
> - `internal/worker/daemon/daemon_test.go`（或新建 `internal/worker/daemon/delivery_ack_test.go`）
> - `specs/bugfix-handoff-04-worker-delivery-ack/`（Spec Kit 规范产物）
>
> **范围红线**：本切片仅修改 `internal/worker/daemon/`，将 `BoundaryWorkerToActor` 接入 `internal/protocol` 统一签收制，不改动控制面 Actor 代码。

---

## 1. 问题定位与设计目标

在现有 `WorkerDaemon` 中，普通节点任务（`internal/worker/daemon/daemon.go:811-816`）与合并候选任务（`daemon.go:1005-1010`）存在完全相同的交接漏洞：
```go
repCtx, repCancel := context.WithTimeout(context.Background(), 5*time.Second)
_ = d.opts.NodeReporter.ReportNodeOutcome(repCtx, report) // 失败直接吞掉！
repCancel()
d.releaseSlotBestEffort(req.LeaseID, req.LeaseKey)        // 没交上作业就把工位退了！
```
一旦控制面瞬时繁忙、Dapr sidecar 短暂抖动或 SQLite 写锁竞争超过 5 秒：
1. `WorkerDaemon` 直接丢弃刚跑完几十分钟才产出的结果，并释放槽位去接别的活；
2. 因为 `WorkerDaemon` 进程本身依然健康、持续发送心跳，`ProcessRegistryActor` 永远不会判定其 `DEAD`，上游 `NodeActor` / `MergeActor` 也就永远收不到结果或 `OnWorkerDead` 接管信号，导致永久卡死。

---

## 2. 精确改动设计契约

### 2.1 接入 `internal/protocol` 统一交作业重试器
在 `internal/worker/daemon/daemon.go` 中抽取统一辅助方法 `deliverWithAckRetry(generation uint64, deliverFn func(stepCtx context.Context) error) bool`：
1. **单步独立 30 秒秒表**：
   - 每次尝试通过 `protocol.NewStepContext(d.stopCtxOrBackground(), protocol.DefaultStepRPCTimeout)`（`30s`；测试可通过 `DaemonOptions` 可选覆盖退避初值/单步超时以实现毫秒级快速单测，未配置时取 `protocol` 默认常量）发起单次汇报调用。
2. **签收裁决与协议表查表驱动**：
   - 若 `deliverFn(stepCtx)` 返回 `nil`（代表 `NodeActor.ReportNodeOutcome` 或 `MergeActor.ReportCandidateResult` 已成功落盘并返回结构化响应——无论其业务语义为首次 `Accepted`、重复幂等、还是 `StaleEpoch`/`IgnoredStale`/`IgnoredAborted` 作废免签章）：映射为 `protocol.AckAccepted`；
   - 若返回 `err != nil`（网络断连、超时、Actor 暂不可达或状态库瞬时写失败）：映射为 `protocol.AckRetryableError`；
   - 调用 `dir := protocol.LookupOutboxTransition(protocol.BoundaryWorkerToActor, protocol.OutboxPendingAck, verdict)`：
     - 当 `dir.ClearOutboxItem && dir.ReleaseWorkerLease` 为 `true` 时，退出重试循环，随后安全调用 `d.releaseSlotBestEffort(leaseID, leaseKey)` 释放工位下班！
     - 当 `dir.EnsureRetryTimer` 为 `true` 时，**严禁提前释放工位租约**；按 `protocol.NextBackoff(attempt, initialBackoff, maxBackoff)`（默认 `500ms -> 1s -> 2s -> 4s -> 5s` 封顶）等待下一次重打。
3. **安全退场边界（绝不阻塞守护进程停机或世代隔离）**：
   - 在每次重试前与退避 `select` 等待期间，持续检查两项退场条件：
     1. `!d.isGenerationCurrent(generation)`：守护进程已因心跳失联触发自我世代围栏（Self-Fencing），此时控制面已按 `DEAD` 接管重派，立即终止重试且**不触碰旧租约**（保持第 792/984 行既有自围栏安全契约）；
     2. 守护进程收到 `Close()` / 停机信号：立即中断退避退出，避免进程优雅退出挂起。
   - **重要细节**：在等待签收重试期间，该任务对应的 `liveTask` / 槽位保持占用，直至签收完成或守护进程停机后再移除并释放槽位，确保“账未交清前工位绝不提前悬空”。

### 2.2 同时覆盖两类任务入口
1. `runNodeTask`（`daemon.go:797-817`）：将 `d.opts.NodeReporter.ReportNodeOutcome` 切入 `deliverWithAckRetry`，仅在返回 `true`（且世代仍有效）后执行 `d.releaseSlotBestEffort(req.LeaseID, req.LeaseKey)`。
2. `runMergeTask`（`daemon.go:988-1011`）：将 `d.opts.MergeReporter.ReportCandidateResult` 切入同一个 `deliverWithAckRetry`，仅在签收确认后执行 `d.releaseSlotBestEffort(req.LeaseID, req.LeaseKey)`。

---

## 3. 强制 Red → Green TDD 测试清单

1. **`TestWorkerDaemon_NodeOutcomeRetriesUntilAckBeforeReleasingSlot`**：
   - 构造 `fakeNodeReporter` 前 3 次返回 `context.DeadlineExceeded`，第 4 次返回 `nil`；
   - 断言：① 在前 3 次失败期间，`ReleaseSlot` 调用次数严格为 `0`（槽位未提前释放）；② 第 4 次签收成功后，结果完整送达且 `ReleaseSlot` 精确执行 `1` 次。
2. **`TestWorkerDaemon_MergeOutcomeRetriesUntilAckBeforeReleasingSlot`**：
   - 对 `run_merge_candidate` 注入前 2 次 `ReportCandidateResult` 网络错误、第 3 次成功，断言重试期间不丢合并结果、不提前释放槽位，签收后正常释放槽位。
3. **`TestWorkerDaemon_OutcomeRetryAbortsImmediatelyOnGenerationFence`**：
   - 在 `ReportNodeOutcome` 重试退避期间模拟心跳失联触发 `generation` 自增（Self-Fencing），断言重试协程立即退出，不再向控制面发送旧世代结果，也不调用 `ReleaseSlot`。
4. **`TestWorkerDaemon_OutcomeRetryRespectsDaemonShutdown`**：
   - `ReportCandidateResult` 持续返回可重试错误时调用守护进程 `Close`/`Shutdown`，断言在毫秒级内干净退出不泄漏 goroutine。

---

## 4. 验收门禁
- `gofmt -l .` 输出为空
- `go vet ./...` 零告警
- `go test ./... -count=1` 全绿
