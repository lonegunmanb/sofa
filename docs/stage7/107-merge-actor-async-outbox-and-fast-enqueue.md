# 分片 107：`MergeActor` 异步发件箱消账、全入口极速唤醒与反向注册摘除

## 1. 目标与边界

本分片改造 `internal/actor/merge`，彻底消除 `MergeActor` 上的全部 Dapr Turn-Lock 阻塞与反向调用环路隐患（H1 & H3）：

1. **发件箱队首异步投递 + `AckOutbox` 接力消账**：
   - 在 `MergeActor` 的 `Options` 中注入可选 `RelayPublisher relay.Publisher`；
   - 当 `RelayPublisher != nil` 时，`ReportCandidateResult`、`CancelByRun` 与 `ReminderCall(DefaultAckRetryReminderName)` **绝不在 `MergeActor` Turn 内同步调用 `RunActor.OnMergeCandidateResult`**，而是仅将队首 `PendingAcks[0]` 封装为 `protocol.OutboxEnvelope`（并在同 `MergeEpoch` 下自动刷新 `Result.LatestTargetSHA`）发布至 `RelayPublisher.PublishOutbox`，Turn 耗时 `< 5ms`；
   - 新增导出 Actor 方法 `AckOutbox(ctx context.Context, req *protocol.AckOutboxReq) (*protocol.AckOutboxResp, error)`：幂等移除匹配 `MessageID` 的条目；若剩余队列非空则立即接力发布新队首，若为空则注销 `DefaultAckRetryReminderName`。
2. **全入口受理与执行分离（`EnqueueCandidate` / `ReportCandidateResult` / `OnWorkerDead` / `CancelByRun`）**：
   - 在异步模式（`a.isAsyncMode()`）下，**所有四个可能触发下一张票据派发的入口**（`EnqueueCandidate`、`ReportCandidateResult`、`OnWorkerDead`、`CancelByRun`）一律只做内存状态落盘 + `scheduleSlotRetryWake` + `PublishWake("TryDispatch")` 并立即返回，**绝不在入站/回调 Turn 内同步调用 `tryDispatchNext`**（不阻塞 `RunActor` 或 `RelayBus` 等待 `ConfigActor`、`ProcessRegistryActor` 和 `WorkerDaemon`）！
   - 新增导出 Actor 方法 `TryDispatch(ctx context.Context, _ *TryDispatchReq) (*TryDispatchResp, error)` 供 `TopicActorWake` 唤醒调用。
3. **异步模式下物理禁用反向调用 `RunActor.RegisterManagedBranch`**：
   - 在 `a.isAsyncMode()` 下，若 `EnqueueCandidate` 收到 `!req.BranchPreRegistered`，直接返回校验错误拒绝入队，`tryDispatchNext` 永不在生产环境反调 `RunActor.RegisterManagedBranch`。

**前置依赖**：`106`。

---

## 2. 涉及包与文件清单（严格限定 3 个文件）

- `internal/actor/merge/types.go`（扩展 `Options.RelayPublisher`、`TryDispatchReq/Resp`、`mergeOutboxMessageID` 辅助）
- `internal/actor/merge/actor.go`（实现 `AckOutbox`、`TryDispatch`、队首异步发件箱、同 Epoch `LatestTargetSHA` 刷新及全入口异步唤醒）
- `internal/actor/merge/merge_test.go`（保留全部既有纯内存单测零回归，新增配合 `NewTurnLockedInvoker` 的异步消账、跨 Epoch 不误刷 SHA、全入口零阻塞派发单测）

> **严禁越界修改**：本分片只修改 `internal/actor/merge/` 下的上述 3 个文件，严禁修改其他包！

---

## 3. 保姆级实现细则与防坑约束

### 3.1 双模兼容红线（确保现有 `merge_test.go` 1500+ 行单测零回归！）

> **[!IMPORTANT] 必读防坑规则**
> 现有 `merge_test.go` 中的历史单测通过 `newTestMergeActor` 构造 Actor，此时 `opts.ClientProvider == nil && opts.RelayPublisher == nil`。
> 统一定义辅助方法：
> ```go
> func (a *MergeActor) isAsyncMode() bool {
>     return a.relayPublisher != nil || a.clientProvider != nil
> }
> ```
> - 当 `!a.isAsyncMode()`（历史纯内存单测桩）时：`EnqueueCandidate`、`OnWorkerDead`、`CancelByRun`、`ReportCandidateResult` 与 `ReminderCall` 保持原有同步调用 `tryDispatchNext` / `flushPendingAcks` 行为不变（老测试 `TestMergeActor_AlwaysRegistersManagedMergeBranchAndRequeuesAfterEpochBump` 等 100% 原样全绿）；
> - 当 `a.isAsyncMode()`（生产环境及注入 `RelayPublisher` 的新测试）时：启用下面的全异步零阻塞路径！

### 3.2 `OutboxEnvelope` 组装与 `MergeEpoch` 保护守卫

1. `Options` 新增字段：`RelayPublisher relay.Publisher`，以及导出请求/响应 `TryDispatchReq` / `TryDispatchResp`。
2. **刷新 `LatestTargetSHA` 的 Epoch 栅栏红线**：
   - 仅当该通知为 `runner.MergeStatusSucceeded`、当前 `state.LatestTargetSHA != ""` **且 `notice.MergeEpoch == state.LatestTargetEpoch`** 时，才用 `state.LatestTargetSHA` 刷新出站副本的 `notice.Result.LatestTargetSHA`！（**防坑**：若期间该合并节点因 `RerunNode` 升级到了新的 `MergeEpoch`，绝不能把新 Epoch 的分支 tip 塞进旧 Epoch 的迟到通知里！）
   ```go
   func buildMergeOutboxEnvelope(actorID string, notice MergeCandidateNotification, latestTargetSHA string, latestTargetEpoch uint64) (protocol.OutboxEnvelope, error) {
       if notice.Result.Status == runner.MergeStatusSucceeded &&
           strings.TrimSpace(latestTargetSHA) != "" &&
           notice.MergeEpoch == latestTargetEpoch {
           notice.Result.LatestTargetSHA = latestTargetSHA
       }
       raw, err := json.Marshal(notice)
       if err != nil {
           return protocol.OutboxEnvelope{}, err
       }
       return protocol.OutboxEnvelope{
           MessageID:       mergeOutboxMessageID(notice),
           Boundary:        protocol.BoundaryMergeToRun,
           SenderActorType: ActorType,
           SenderActorID:   actorID,
           TargetActorType: "RunActor",
           TargetActorID:   notice.RunID,
           TargetMethod:    "OnMergeCandidateResult",
           Payload:         raw,
           CreatedAt:       notice.OccurredAt,
       }, nil
   }
   ```
   （同步路径 `flushPendingAcks` 取出队首时也执行完全一致的 `notice.MergeEpoch == state.LatestTargetEpoch` 刷新逻辑。）

### 3.3 队首接力投递、全入口异步唤醒与 `AckOutbox` 实现步骤

1. **统一异步调度唤醒辅助 `a.wakeTryDispatchAsync(ctx, reason)`**：
   ```go
   func (a *MergeActor) wakeTryDispatchAsync(ctx context.Context, reason string) {
       a.scheduleSlotRetryWake(ctx)
       actorID := a.effectiveActorID()
       if a.relayPublisher != nil && actorID != "" {
           _ = a.relayPublisher.PublishWake(ctx, protocol.WakeEnvelope{
               TargetActorType: ActorType,
               TargetActorID:   actorID,
               TargetMethod:    "TryDispatch",
               Reason:          reason,
           })
       }
   }
   ```
2. **四个派发触发点在 `a.isAsyncMode()` 下的统一收口**：
   - **`EnqueueCandidate`**（原 L284）：校验若 `a.isAsyncMode() && !req.BranchPreRegistered` 直接返回错误；保存 `TicketStatusPending` 释放锁后，当 `a.isAsyncMode()` 时调用 `a.wakeTryDispatchAsync(ctx, "enqueue")` 并**直接返回 `&EnqueueCandidateResp{Accepted: true, Ticket: ticket}, nil`**；
   - **`ReportCandidateResult`**（原 L484）：将原 `if a.clientProvider != nil` 升级为 `if a.isAsyncMode()`——调用 `a.deliverPendingMergeAcks(ctx)`，且当 `hasQueued` 为真时调用 `a.wakeTryDispatchAsync(ctx, "candidate_done")`，直接返回 `resp, nil`；
   - **`CancelByRun`**（原 L596-603）：当 `a.isAsyncMode()` 时，先 `a.deliverPendingMergeAcks(ctx)`，若取消了 `InFlight` 且队列仍有待处理票据则调用 `a.wakeTryDispatchAsync(ctx, "cancel_by_run")` 并直接返回；
   - **`OnWorkerDead`**（原 L659）：当 `a.isAsyncMode()` 时，将重入队的票据持久化后调用 `a.wakeTryDispatchAsync(ctx, "worker_dead")`，**直接返回 `&OnWorkerDeadResp{Handled: true, RequestID: ticket.RequestID}, nil`**（绝不在 `OnWorkerDead` 内跑 `tryDispatchNext` 阻塞 `RelayBus` 消账！）。
3. **发件箱队首发布 `deliverPendingMergeAcks(ctx)` 与 `AckOutbox`**：
   - 当 `a.relayPublisher != nil` 时，`deliverPendingMergeAcks` 与 `ReminderCall(DefaultAckRetryReminderName)` 均只读取队首 `state.PendingAcks[0]`（及 `LatestTargetSHA`, `LatestTargetEpoch`），确保 `scheduleAckRetry(ctx)` 已注册后，调用 `a.relayPublisher.PublishOutbox(ctx, env)` 立即退出 Turn；
   - 当 `a.relayPublisher == nil && a.clientProvider != nil` 时，`deliverPendingMergeAcks` 仅调用 `a.scheduleAckRetry(ctx)` 交由 Reminder 处理；
   - `AckOutbox`：查表 `LookupOutboxTransition(BoundaryMergeToRun, OutboxPendingAck, req.Verdict)`；若 `ClearOutboxItem` 为真则加锁删除匹配 `MessageID` 的项并 `saveStateLocked`；解锁后若队列为空则注销 `DefaultAckRetryReminderName`，若非空且本次确有删除则立即调用 `a.deliverPendingMergeAcks(ctx)` 接力投递新队首！
4. **`TryDispatch(ctx, _ *TryDispatchReq) (*TryDispatchResp, error)`**：
   - 调用 `_ = a.tryDispatchNext(ctx, false)` 并返回 `&TryDispatchResp{Dispatched: true}, nil`。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`TestMergeActor_AsyncOutboxSettlesViaTurnLockedRelayWithoutDeadlock`**：
   - 使用 `relay.NewInMemoryBus(relay.NewTurnLockedInvoker(...))` 连接 `MergeActor` 与在 `OnMergeCandidateResult` 中故意反调 `MergeActor.GetState` 的测试桩，验证零死锁、`< 30ms` 完成消账且 `DefaultAckRetryReminderName` 被注销。
2. **`TestMergeActor_RetryRefreshesLatestTargetSHAOnlyForMatchingMergeEpoch`**：
   - 同 `MergeEpoch=1` 下 `t1(sha2)` 未消账、`t2(sha3)` 完成后重发 `t1`，断言刷新为 `sha3`；若 `MergeEpoch` 已升至 `2`（`LatestTargetEpoch=2, sha4`），重发 `MergeEpoch=1` 的 `t1` 时断言其 `LatestTargetSHA` 保持 `sha2` 不被跨代污染。
3. **`TestMergeActor_AsyncAllIntakePathsReturnWithoutBlockingOnSlowSlotManager`**：
   - 注入 `RelayPublisher` 并将 `SlotManager.AllocateSlot` 设为阻塞 `300ms` 的慢桩，依次验证 `EnqueueCandidate`、`OnWorkerDead`、`CancelByRun`、`ReportCandidateResult` 均在 `< 15ms` 内立即返回，随后由异步 `TryDispatch` 完成实际派发。
