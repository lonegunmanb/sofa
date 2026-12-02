# Stage 5 P0 微切片 3：`bugfix-handoff-03-node-outbox-and-relay`（普通节点签收制 Outbox、防双扣与接力唤醒）

> **所属批次**：[bugfix-handoff-protocol-overview.md](./bugfix-handoff-protocol-overview.md)（第 3 / 4 片）
> **前置依赖**：`bugfix-handoff-01-protocol-table`, `bugfix-handoff-02-merge-and-rework`
> **修改文件范围**：
> - `internal/actor/node/types.go`、`internal/actor/node/actor.go`、`internal/actor/node/node_test.go`
> - `internal/actor/run/run_actor.go`、`internal/actor/run/run_test.go`
> - `specs/bugfix-handoff-03-node-outbox-and-relay/`（Spec Kit 规范产物）
>
> **范围红线**：本切片专职将 **`NodeActor` ↔ `RunActor` 交接边界** 纳入 `internal/protocol` 签收制闭环，严禁触碰 `internal/worker/daemon/*`（留给切片 `04`）。

---

## 1. 问题定位与设计目标

在现有 `NodeActor`（`internal/actor/node/actor.go:859` 等位置）中，节点执行完 `SUCCEEDED`、`WAITING_HUMAN`、`FALLBACK_TRIGGERED` 或 `FAILED` 后，仅执行一次无签收保障的 `_ = notifier.NotifyNodeEvent(ctx, notify)` 即告结束：
1. 一旦该次通知遇到网络抖动、`RunActor` 忙或上游 5s 超时传染，`NodeActor` 以为汇报完毕进入休眠，而 `RunActor` 再也不会感知该节点完结，导致普通 `worker` / `dynamic_worker` 实例同样出现永久假 `RUNNING` 卡死；
2. 反过来，一旦为 `NodeActor` 加上未签收重发，若 `RunActor.OnNodeEvent` 缺少幂等水位线保护，重复投递同一 `Epoch` 的 `FALLBACK_TRIGGERED` 会导致 `rec.FallbackCounts[fbName]++`（`internal/actor/run/run_actor.go:1693`）被重复累加并再次触发级联 `ResetForRerun`。

本切片将 `BoundaryNodeToRun` 完整接入 `internal/protocol` 表驱动闭环。

---

## 2. 精确改动设计契约

### 2.1 `NodeActor`：持久化 `PendingEventAcks` 与催收闹钟
1. **持久化 Outbox 状态**（`internal/actor/node/actor.go` & `types.go`）：
   - 在 `persistedNodeState` 中新增 `PendingEventAcks []NodeEventNotification`（按 `(Epoch, Status)` 去重保序：同一 `Epoch` 若产生更新的终态事件则覆盖旧的中间态 `QUEUED_SLOT`/`RUNNING` 通知；若 `ResetForRerun` / `AdvanceForRework` 使 `CurrentEpoch++`，旧 `Epoch` 的未发送中间态自动清理）；
   - 新增催收闹钟名常量 `DefaultEventAckReminderName = "node-ack-retry"`。
2. **协议表驱动签收与退场**：
   - 升级 `daprRunNotifier.NotifyNodeEvent` 解码 `run.OnNodeEventResp`（或扩展内部回执解析辅助函数）并映射为 `protocol.AckVerdict`：
     - `err != nil` → `protocol.AckRetryableError`；
     - `resp.Accepted == true` → `protocol.AckAccepted`（或 `AckDuplicateNoOp`）；
     - `resp.StaleEpoch == true || resp.ErrorCode == "NOT_FOUND" || resp.RunStatus == "DELETED"` → `protocol.AckStaleOrDeleted`（作废免签章）。
   - 调用 `protocol.LookupOutboxTransition(protocol.BoundaryNodeToRun, protocol.OutboxPendingAck, verdict)`：
     - `ClearOutboxItem == true`：从 `PendingEventAcks` 移除并保存状态；队列为空时注销 `"node-ack-retry"` 闹钟休眠；
     - `EnsureRetryTimer == true`：保留队列并确保注册 `"node-ack-retry"` 闹钟（周期 `protocol.DefaultOutboxRetryPeriod = 5s`）。
   - `NodeActor.ReminderCall` 同时处理槽位重试闹钟与 `"node-ack-retry"` 催收冲刷（每跳独立使用 `protocol.NewStepContext(..., 30s)`）。
3. **记账即挂断（Relay Detach）**：
   - Dapr 模式（`a.clientProvider != nil`）下，`ReportNodeOutcome`（及 `SubmitDecision`、`OnWorkerDead` 等产生节点事件的路径）在 `saveStateLocked` 落盘 `PendingEventAcks` 后，注册 `DueTime = 10ms, Period = 5s` 的 `"node-ack-retry"` 闹钟并**立即返回响应**，使 `WorkerDaemon` 不必等待 `RunActor` 处理完成；
   - 内存单测模式（`a.clientProvider == nil`）下，使用 `protocol.NewStepContext(..., 30s)` 同步冲刷一次以保持既有同步单测零改动兼容，失败时保留在 `PendingEventAcks` 供测试驱动 `ReminderCall("node-ack-retry", ...)`。

### 2.2 `RunActor.OnNodeEvent`：幂等补盖章（防 `FallbackCounts` 双扣）与接力唤醒
1. **已处理事件幂等水位线**（`internal/actor/run/run_actor.go`）：
   - 在 `nodeStateRecord` 中记录 `LastAckedEventEpoch uint64` 与 `LastAckedEventStatus node.NodeStatus`（以及 `FallbackAdvancing` 过渡保护）：
   - 当收到同一 `(Epoch, Status)` 的重复 `NodeEventNotification`（例如 `SUCCEEDED`、`WAITING_HUMAN`、`FAILED` 或同一 `Epoch` 已登记过的 `FALLBACK_TRIGGERED`）：
     - **绝不二次递增 `rec.FallbackCounts[fbName]`，绝不二次执行下游 `ResetForRerun` / `CancelByRun` 级联破坏**；
     - 若上一次锁外 `AdvanceForRework` 尚未完成（目标节点 `CurrentEpoch` 尚未推进），仅幂等补做带 `ExpectedEpoch` 的 `AdvanceForRework`；
     - 直接返回 `&OnNodeEventResp{Accepted: true, RunStatus: st.Status}`（补盖签收章放行 `NodeActor` 销账下班！）。
2. **Dapr 模式记账即挂断**：
   - 当 `a.opts.ClientProvider != nil` 且 `shouldReconcile == true` 时，`OnNodeEvent` 落盘状态后通过 `EnsureReconcileReminder(..., dueTime = 10ms, period = ReconcileInterval)` 触发独立 Actor Turn 执行 `Reconcile`，立即向 `NodeActor` 返回签收响应；所有锁外 `NodeController` / `MergeController` 调用统一采用 `protocol.NewStepContext(..., 30s)` 单步独立秒表。

---

## 3. 强制 Red → Green TDD 测试清单

1. **`TestNodeActor_OutboxRetriesNotifyNodeEventUntilRunActorAcks`**：
   - 模拟 `NotifyNodeEvent` 前 2 次返回超时错误、第 3 次返回 `Accepted: true`；
   - 验证 `ReportNodeOutcome` 后 `PendingEventAcks` 非空且 `"node-ack-retry"` 闹钟已注册；连续触发 `ReminderCall` 在第 3 次成功后清空 `PendingEventAcks` 并注销闹钟，最终 `RunActor` 正常推进至 `SUCCEEDED`。
2. **`TestNodeActor_OutboxClearsImmediatelyOnStaleEpochOrDeletedRun`**：
   - 当 `RunActor` 返回 `StaleEpoch: true` 或 `ErrorCode: "NOT_FOUND"` 时，断言 `NodeActor` 一步销账并注销催收闹钟，不产生死循环重试。
3. **`TestRunActor_DuplicateFallbackNodeEventNeverDoubleCountsOrDoubleResets`**：
   - 同一 `(NodeAddr, Epoch=1, Status=FALLBACK_TRIGGERED)` 连续投递 3 次（`max_reworks = 1`）：
   - 断言 `FallbackCounts[fbName] == 1`（若无幂等保护，第 2 次就会超过 `max_reworks = 1` 误判 `FAILED`！），目标节点只升版 1 次（`epoch=2`），3 次调用均返回 `Accepted: true`。

---

## 4. 验收门禁
- `gofmt -l .` 输出为空
- `go vet ./...` 零告警
- `go test ./... -count=1` 全绿
