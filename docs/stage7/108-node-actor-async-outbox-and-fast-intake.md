# 分片 108：`NodeActor` 异步发件箱、`TrapAnswer` 防丢去重与全入口极速唤醒

## 1. 目标与边界

本分片改造 `internal/actor/node` 的事件发件箱与槽位调度入口，彻底消除 `NodeActor` 上的发件箱丢事件漏洞（P0-2）与同步派发阻塞隐患（H1, H3, P1-2）：

1. **修复 `upsertPendingEventAck` 静默丢弃/覆盖 `TrapAnswer` 的致命漏洞**：
   - 现有 `SubmitDecision` 在回答 `trap "human"` 时构造 `{Epoch: E, Status: StatusRunning, TrapAnswer: card}` 并调用 `upsertPendingEventAck`；一旦异步模式下同 Epoch 前序 `StatusSucceeded` 尚未完成消账，现有代码会把该 `TrapAnswer` 误判为中间态 `RUNNING` 直接丢弃，或在同一 `after` 链存在多个 `trap` 时互相覆盖；
   - 重构 `upsertPendingEventAck`、`prunePendingIntermediateEventsBelowEpoch` 与删除逻辑：**凡 `TrapAnswer != nil` 的事件一律按 `(Epoch, TrapAnswer.CardID)` 独立入队、覆盖与消账，绝不走 `isIntermediateNodeEventStatus` 分支，也绝不被后续状态事件吞并或裁剪**！
2. **`PendingEventAcks` 队首异步投递 + `AckOutbox` 接力消账**：
   - 在 `NodeActor` 的 `Options` 中注入可选 `RelayPublisher relay.Publisher`；
   - 当 `RelayPublisher != nil` 时，`deliverPendingNodeEvents` 与 `ReminderCall(DefaultEventAckReminderName)` 仅将队首 `PendingEventAcks[0]` 封装为 `protocol.OutboxEnvelope` 发布至 `RelayPublisher.PublishOutbox` 后 `< 5ms` 退出 Turn；
   - 新增导出方法 `AckOutbox(ctx, req *protocol.AckOutboxReq) (*protocol.AckOutboxResp, error)`：按精确 `NodeOutboxMessageID` 消账，若队列仍有后续事件则立即接力投递新队首，为空则注销 `DefaultEventAckReminderName`。
3. **全唤醒入口（`StartOrResume` / `OnWorkerDead` / `SubmitDecision` / `EnqueueInterjection`）极速返回 + `TryDispatch` 分离**：
   - 当 `a.relayPublisher != nil` 时，上述全部 4 个将节点置为 `StatusQueuedSlot` 的入口一律只落盘状态、发事件 Outbox、注册槽位重试 Reminder 并发出 `PublishWake("TryDispatch")`，**`< 5ms` 立即返回（且 `OnWorkerDead` 固定返回 `nil` error 确保 `ProcessRegistryActor` 发件箱一次消账）**；
   - 新增导出方法 `TryDispatch(ctx, _ *TryDispatchReq) (*TryDispatchResp, error)` 供 `TopicActorWake` 异步执行 `dispatchCurrentEpoch`。

**前置依赖**：`106`。

---

## 2. 涉及包与文件清单（严格限定 3 个文件）

- `internal/actor/node/types.go`（扩展 `Options.RelayPublisher`、`TryDispatchReq/Resp`、`NodeOutboxMessageID`）
- `internal/actor/node/actor.go`（修复 `TrapAnswer` 发件箱合并规则，实现 `AckOutbox`、`TryDispatch`、队首接力投递与 4 个入口的异步唤醒）
- `internal/actor/node/node_test.go`（保留全部 3500+ 行既有单测 100% 兼容，新增 `TrapAnswer` 与未消账 `SUCCEEDED` 共存不丢失、双 `trap` 不互踩、`AckOutbox` 精确消账及 4 入口极速返回单测）

> **严禁越界修改**：本分片只修改 `internal/actor/node/` 下的上述 3 个文件（`NodeActor -> RunActor.RegisterManagedBranch` 上行分支注册解耦在紧随其后的独立微切片 `108b` 中完成），严禁修改其他包！

---

## 3. 保姆级实现细则与防坑约束

### 3.1 兼容现有单测的开关红线（必读！）

> **[!IMPORTANT] 严禁破坏既有测试 `TestNodeActor_DaprModePersistsAndSchedulesAckRelayWithoutCallingRunActor`（`node_test.go:920`）**
> 该既有测试设置了 `ClientProvider != nil` 但 **`RelayPublisher == nil`**，并断言 `StartOrResume` 同步返回 `StatusRunning`！
> 因此本分片的新异步路径开关**必须严格写为 `a.relayPublisher != nil`**（当 `a.relayPublisher == nil` 时，保持 `StartOrResume` / `ReminderCall` 原有路径不变；但 **3.2 节的 `TrapAnswer` 防丢修复对所有模式无条件生效**！）。

### 3.2 `TrapAnswer` 发件箱防丢与 `NodeOutboxMessageID` 精确规则

1. **导出确定性消息 ID 函数（`types.go`）**：
   ```go
   func NodeOutboxMessageID(ev NodeEventNotification) string {
       if ev.TrapAnswer != nil {
           return fmt.Sprintf("%s|%s|%d|TRAP|%s",
               ev.RunID, ev.NodeAddr, ev.Epoch, strings.TrimSpace(ev.TrapAnswer.CardID))
       }
       return fmt.Sprintf("%s|%s|%d|STATE|%s",
           ev.RunID, ev.NodeAddr, ev.Epoch, ev.Status)
   }
   ```
2. **修正 `upsertPendingEventAck` 与 `prunePendingIntermediateEventsBelowEpoch`（`actor.go` 约 L3528-L3590）**：
   - **情况 1：当新事件 `event.TrapAnswer != nil` 时**：
     - 仅在 `state.PendingEventAcks` 中查找是否存在 `pending.Epoch == event.Epoch && pending.TrapAnswer != nil && pending.TrapAnswer.CardID == event.TrapAnswer.CardID`：若存在则原位替换为 `event` 并 `return`；
     - 否则**直接追加 `state.PendingEventAcks = append(state.PendingEventAcks, event)` 并 `return`**！（绝不检查 `isIntermediateNodeEventStatus` 或 `isTerminalNodeEventStatus`，确保即使队列前部还有未消账的 `StatusSucceeded` 或前一张不同 `CardID` 的 `TrapAnswer`，也 100% 保留并排在队尾按序投递！）
   - **情况 2：当新事件 `event.TrapAnswer == nil`（普通状态事件）时**：
     - 遍历 `state.PendingEventAcks` 时，**遇到 `pending.TrapAnswer != nil` 的条目一律跳过不碰**（既不能拿普通 `StatusRunning` 覆盖 `TrapAnswer` 条目，也不能在插入 `StatusTerminal` 时把未消账的 `TrapAnswer` 条目过滤删掉！）；仅对 `pending.TrapAnswer == nil` 的同 Epoch 普通状态条目执行原有的替换/合并逻辑。
   - **修正 `prunePendingIntermediateEventsBelowEpoch`**：
     - 仅裁剪 `event.TrapAnswer == nil && event.Epoch < epoch && isIntermediateNodeEventStatus(event.Status)` 的普通中间态事件，**绝不裁剪 `event.TrapAnswer != nil` 的决策事件**！
   - 同步提供 `removePendingEventAckByID(state *persistedNodeState, msgID string) bool`（供 `AckOutbox` 使用；原同步 `flushPendingNodeEventAcks` 也统一改为按 `NodeOutboxMessageID(event)` 删除，避免同 Epoch 误删！）。

### 3.3 队首接力发布、`AckOutbox` 与 4 入口极速唤醒实现步骤

1. **队首发布 `publishPendingNodeEventsAsync(ctx)`**（`a.relayPublisher != nil` 时由 `deliverPendingNodeEvents` 和 `ReminderCall(DefaultEventAckReminderName)` 调用）：
   - 加 `a.mu.Lock()` 检查 `state.PendingEventAcks`：若为空则解锁调用 `a.unregisterEventAckReminder(ctx)` 返回；否则拷贝队首 `head := cloneNodeEventNotification(state.PendingEventAcks[0])` 解锁；
   - 先调用 `a.ensureEventAckReminder(ctx, protocol.DefaultOutboxRetryPeriod)` 注册 5s 兜底 Reminder；
   - 构造 `OutboxEnvelope`（`SenderActorID` 使用 `a.effectiveActorID()`，若为空则用 `NodeActorID(head.RunID, head.NodeAddr)` 兜底，`TargetActorType: "RunActor"`, `TargetActorID: head.RunID`, `TargetMethod: "OnNodeEvent"`）调用 `_ = a.relayPublisher.PublishOutbox(ctx, env)` 立即返回。
2. **`AckOutbox(ctx, req *protocol.AckOutboxReq) (*protocol.AckOutboxResp, error)`**：
   - 查表 `LookupOutboxTransition(BoundaryNodeToRun, OutboxPendingAck, req.Verdict)`；若 `!directive.ClearOutboxItem` 返回 `&protocol.AckOutboxResp{Cleared: false}, nil`；
   - 加锁调用 `changed := removePendingEventAckByID(&state, req.MessageID)`，若 `changed` 则 `saveStateLocked`；记录 `empty := len(state.PendingEventAcks) == 0` 解锁；
   - 若 `empty && directive.UnregisterTimer` 调用 `a.unregisterEventAckReminder(ctx)`；若 `!empty && changed` 立即调用 `a.publishPendingNodeEventsAsync(ctx)` 接力发布下一条！
3. **统一异步派发唤醒 `a.wakeTryDispatchAsync(ctx, reason)` 与 4 个入口改造**：
   - `wakeTryDispatchAsync`：注册槽位重试 Reminder（`RegisterSlotRetryReminder(..., a.reminderName, a.slotRetryInterval, a.slotRetryInterval)`）并调用 `a.relayPublisher.PublishWake(ctx, protocol.WakeEnvelope{TargetActorType: ActorType, TargetActorID: actorID, TargetMethod: "TryDispatch", Reason: reason})`；
   - 当 `a.relayPublisher != nil` 时：
     1. **`StartOrResume`**（L415 后）：若 `state.ManualPaused` 保持返回 `StatusPaused`；否则调用 `a.wakeTryDispatchAsync(ctx, "start_or_resume")` 并立即返回 `&StartOrResumeResp{Accepted: true, Epoch: targetEpoch, Status: StatusQueuedSlot}, nil`；
     2. **`OnWorkerDead`**（L502 后）：调用 `a.deliverPendingNodeEvents(ctx)` 与 `a.wakeTryDispatchAsync(ctx, "worker_dead")`，**直接返回 `&OnWorkerDeadResp{Handled: true, Epoch: newEpoch, Status: StatusQueuedSlot}, nil`**（绝不同步跑 `dispatchCurrentEpoch` 返回 `dispErr`！）；
     3. **`SubmitDecision`**（L1392 后，非暂停恢复分支）：调用 `a.deliverPendingNodeEvents(ctx)` 与 `a.wakeTryDispatchAsync(ctx, "submit_decision")`，立即返回 `&SubmitDecisionResp{Accepted: true, Card: &answeredCard, Epoch: newEpoch, Status: StatusQueuedSlot, AutoResumed: true}, nil`；
     4. **`EnqueueInterjection`**（L1900 `if wake` 分支）：调用 `a.deliverPendingNodeEvents(ctx)` 与 `a.wakeTryDispatchAsync(ctx, "interjection_wake")`，立即返回 `resp, nil`。
4. **导出方法 `TryDispatch(ctx, _ *TryDispatchReq) (*TryDispatchResp, error)`**：
   - 加锁检查 `state.Status == StatusQueuedSlot && !state.ManualPaused && state.Dispatch != nil`，取出 `targetEpoch := state.CurrentEpoch` 解锁调用 `a.dispatchCurrentEpoch(ctx, targetEpoch, true)`。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`TestNodeActor_TrapAnswerNotDroppedWhenPriorSucceededStillPendingInOutbox`**：
   - 节点完成产生 `(Epoch=1, StatusSucceeded)` 留在 `PendingEventAcks` 尚未消账时，调用 `RaiseTrapDecision` + `SubmitDecision` 回答 `trap "human"`（继而再回答第 2 张 `trap "human"`），断言 `PendingEventAcks` 完整保留 `[StatusSucceeded, TrapAnswer#1, TrapAnswer#2]` 共 3 条记录且按 FIFO 依次投递消账，零丢失、零覆盖！
2. **`TestNodeActor_AsyncOutboxHeadOfLineRelayAndExactMessageID`**：
   - 验证并发产生 `RUNNING` -> `SUCCEEDED` 时，队首接力保序送达，且对 `RUNNING` 的重复 `AckOutbox` 绝不误删 `SUCCEEDED`。
3. **`TestNodeActor_AllFourWakePathsReturnImmediatelyUnderSlowDispatcher`**：
   - 注入 `RelayPublisher` 并将 `WorkerDispatcher.StartNode` 设为阻塞 `300ms` 慢桩，依次验证 `StartOrResume`、`OnWorkerDead`（断言返回 `err == nil`！）、`SubmitDecision`、`EnqueueInterjection` 均在 `< 15ms` 内返回 `StatusQueuedSlot`，随后由异步 `TryDispatch` 推进至 `StatusRunning`。
