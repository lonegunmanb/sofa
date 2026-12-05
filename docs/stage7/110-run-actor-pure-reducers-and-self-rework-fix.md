# 分片 110：`RunActor` 纯状态归约化、两处自返工 Bug 修复、摘除 `GetMergeState` 与锁外投影广播

## 1. 目标与边界

本分片对 `internal/actor/run` 的所有入站事件回调与恢复入口做彻底手术，一次性解决 **Issue #16 残留调用、隐患 H2、审查漏洞 P0-3 / P0-5 / P1-5 / P2-1 / P2-2 / P2-4**：

1. **物理删除 `RunActor` 中全部两处同步 `MergeController.GetMergeState` 调用**：
   - 删除 `OnMergeCandidateResult`（`run_actor.go` 约 L4101–L4108）与 `Reconcile`（`run_actor.go` 约 L1603–L1609）中同步反查 `MergeActor.GetMergeState` 的代码，直接信赖 `MergeActor` 在票据和通知中自带的权威 `LatestTargetSHA`（回退 `MergedCommitSHA`），彻底根除 `MergeActor <-> RunActor` 30 秒死锁！
2. **修复两处宿主自返工漏写 `FallbackAdvancing` 与 `serialized_worker` 后缀重置的真实 Bug**：
   - 在 `routeTrapReworkLocked`（`run_actor.go` 约 L7653，`if target == "" || target == "caller"` 分支）**以及**独立函数 `applyTrapPRClosedAnswerLocked`（`run_actor.go` 约 L8071，`case "continue_rework":` 分支）中，完整补齐 `serializedSliceSuffix` 后缀重置与 `rec.FallbackAdvancing = &fallbackAdvanceGuard{...}` 持久化，并将 `applyTrapAnswerActions`（约 L8208）中传给 `completeFallbackAdvance` 的 `sourceEpoch` 从硬编码 `0` 修正为真实的 `act.sourceEpoch`！
3. **使 `OnNodeEvent`、`OnMergeCandidateResult` 与 `SubmitTrapDecision` 在异步模式下 100% 成为 `< 10ms` 纯状态归约器**：
   - 在 `a.isAsyncMode()`（`a.opts.RelayPublisher != nil || a.opts.ClientProvider != nil`）下，上述三个入口完成状态落盘后**无条件立即返回**（无论 `shouldReconcile` 真假或是否处于 `ManualPaused`），**绝不在回调 Turn 内同步调用 `NodeController`、`MergeController` 或 `a.Reconcile`**！
4. **完备的 At-Least-Once 同 Epoch 乱序单调守卫、`TrapAnswer` 按卡幂等与毒丸消账**：
   - 保护 `{SUCCEEDED, FAILED, FALLBACK_TRIGGERED, WAITING_HUMAN, PAUSED}` 及 `AfterChainResolved` 节点不被同 Epoch 迟到的普通 `{QUEUED_SLOT, RUNNING}` 倒退覆盖（防止待批卡片隐身，同时精确放行 `TrapAnswer != nil` 批准回 `RUNNING` 与 `WAITING_HUMAN -> PAUSED`）；
   - 按 `LastAckedTrapCardID` 幂等拦截重复 `TrapAnswer`（防双倍扣减 `TrapReworkCounts`）；对确定性非法输入返回结构化 `ErrorCode` 而非 Go `error`（防 `RelayBus` 毒丸死循环）。
5. **锁外轻量投影事件发布（`publishRunProjectionEvent`）与 `OperatorActor` 双保险非阻塞恢复**：
   - 拆分锁外发布的 `publishRunProjectionEvent`（子节点展开/状态/产物变化时在 `a.mu.Unlock()` **之后**仅发 `sofa.run.events`，不刷全局单例 `OperatorActor.UpsertRun`），为 `syncOperatorAndEvents` 加上 `5s`/`2s` 短超时，并在 `OperatorActor.RecoverActiveRuns` 中同时执行 `PublishWake` + `EnsureReconcileReminder` 双保险唤醒。

**前置依赖**：`106`（若 `108b` 已合入则保留其 `mergeBranchEntriesIntoLedgerLocked` 调用；若 `110` 先于 `108b` 执行亦完全正交独立）。

---

## 2. 涉及包与文件清单（严格限定 4 个文件）

- `internal/actor/run/types.go`（`RunOptions` 与 `OperatorOptions` 新增 `RelayPublisher relay.Publisher`、`OperatorOptions` 可选 `ReminderScheduler`、`OnNodeEventResp` 补齐 `Duplicate bool`）
- `internal/actor/run/run_actor.go`（删除两处 `GetMergeState`、修复 `routeTrapReworkLocked` 与 `applyTrapPRClosedAnswerLocked`、收口纯归约器、补齐乱序/幂等/毒丸防线与锁外 `publishRunProjectionEvent`）
- `internal/actor/run/operator_actor.go`（`RecoverActiveRuns` 改为 `PublishWake` + `EnsureReconcileReminder` 非阻塞唤醒）
- `internal/actor/run/run_actor_test.go`（新增删除 `GetMergeState` 防死锁、`routeTrapReworkLocked` 与 `trap_pr_closed` 自返工异步推进、`WAITING_HUMAN` 防迟到 `RUNNING` 覆盖隐身、重复 `TrapAnswer` 不双扣预算、锁外投影广播不刷 `OperatorActor` 单测）

> **严禁越界修改**：本分片只修改 `internal/actor/run/` 下的上述 4 个文件，严禁修改其他包！

---

## 3. 保姆级实现细则与防坑约束

### 3.1 删除两处 `MergeController.GetMergeState`（`run_actor.go`）

1. **`OnMergeCandidateResult`（约 L4101–L4108）**：整段删除 `a.opts.MergeController.GetMergeState(...)` 及其前后的临时解锁重加锁（`mRec` 校验后无需释放锁去调外部 RPC，直接在同一次锁内一气呵成完成归约与 `saveStateLocked`！），`completedTip` 直接取 `nonEmptyString(strings.TrimSpace(rawNoticeLatest), strings.TrimSpace(notice.Result.MergedCommitSHA))`。
2. **`Reconcile`（约 L1602–L1609）**：同样删除 `EnqueueCandidate` 返回 `TicketStatusCompleted` 分支里的 `a.opts.MergeController.GetMergeState(...)`，直接取 `nonEmptyString(strings.TrimSpace(ticket.LatestTargetSHA), strings.TrimSpace(ticket.MergedCommitSHA))`。

### 3.2 修复两处宿主自返工漏写 `FallbackAdvancing`（`run_actor.go`）

1. `trapAnswerActions` 新增字段：`sourceEpoch uint64`。
2. **第一处：`routeTrapReworkLocked`（约 L7653，`if target == "" || target == "caller"` 分支）**：
   - 在重置完 `rec` 与 `suffix` 后、返回 `act` 前，**必须写入持久化守卫 `rec.FallbackAdvancing`**：
     ```go
     expectedEpoch := rec.CurrentEpoch + 1
     rec.FallbackAdvancing = &fallbackAdvanceGuard{
         FallbackName:    "trap:" + rework.name,
         TriggerNodeAddr: rec.CanonicalAddress,
         SourceEpoch:     sourceEpoch,
         TargetNodeAddr:  rec.CanonicalAddress,
         ExpectedEpoch:   expectedEpoch,
         Reason:          reason,
         ResetNodeAddrs:  slices.Clone(suffix),
     }
     act.sourceEpoch = sourceEpoch
     act.resetActs = slices.Clone(suffix)
     act.advance = &struct {
         canonAddr string
         req       *node.AdvanceForReworkReq
     }{
         canonAddr: rec.CanonicalAddress,
         req: &node.AdvanceForReworkReq{
             BaseSHA:       rec.BaseSHA,
             BasedSource:   rec.BasedSource,
             Reason:        reason,
             ExpectedEpoch: expectedEpoch,
         },
     }
     act.reconcile = !st.ManualPaused
     act.resetReason = reason
     return act, nil
     ```
   - 在同函数的 `target != ""` 分支末尾同步补上 `act.sourceEpoch = sourceEpoch`。
3. **第二处：`applyTrapPRClosedAnswerLocked`（约 L8071，`case "continue_rework":` 分支）**：
   - 原代码既漏了 `serializedSliceSuffix` 后缀重置，又漏了 `rec.FallbackAdvancing`！必须补齐：
     ```go
     suffixParent, _, suffix := serializedSliceSuffix(st, rec.CanonicalAddress)
     for _, addr := range suffix {
         inst := st.Nodes[addr]
         if inst == nil || inst.Kind != "worker" {
             continue
         }
         resetWorkerRecordForCascade(inst, true)
         inst.WorkBranch = ""
     }
     if suffixParent != nil && len(suffix) > 0 {
         updateDynamicAggregateStatus(st, suffixParent)
     }
     if rec.CurrentEpoch == 0 {
         rec.CurrentEpoch = 1
     }
     expectedEpoch := rec.CurrentEpoch + 1
     sourceEpoch := rec.CurrentEpoch
     rec.FallbackAdvancing = &fallbackAdvanceGuard{
         FallbackName:    "trap_pr_closed:" + card.TrapName,
         TriggerNodeAddr: rec.CanonicalAddress,
         SourceEpoch:     sourceEpoch,
         TargetNodeAddr:  rec.CanonicalAddress,
         ExpectedEpoch:   expectedEpoch,
         Reason:          reason,
         ResetNodeAddrs:  slices.Clone(suffix),
     }
     act.sourceEpoch = sourceEpoch
     act.resetActs = slices.Clone(suffix)
     act.advance = &struct { ... }{ ... ExpectedEpoch: expectedEpoch }
     act.reconcile = !st.ManualPaused
     act.resetReason = reason
     return act, nil
     ```
4. **第三处：`applyTrapAnswerActions`（约 L8208，供非异步纯内存老单测使用）**：
   - 将 `a.completeFallbackAdvance(ctx, hostAddr, 0, ...)` 中的 `0` 改为 `act.sourceEpoch`。

### 3.3 同 Epoch 乱序单调守卫、`TrapAnswer` 幂等、毒丸拦截与纯归约收口

1. **同 Epoch 迟到非终态拦截（精确规则 — 防卡片隐身且不误拦合法转移！）**：
   ```go
   func isSupersededSameEpochProgressEvent(rec *nodeStateRecord, notice *node.NodeEventNotification) bool {
       if rec == nil || notice == nil || notice.TrapAnswer != nil || notice.Epoch != rec.CurrentEpoch {
           return false
       }
       if notice.Status != node.StatusQueuedSlot && notice.Status != node.StatusRunning {
           return false
       }
       switch rec.Status {
       case node.StatusSucceeded,
           node.StatusFailed,
           node.StatusFallbackTriggered,
           node.StatusWaitingHuman,
           node.StatusPaused:
           return true
       }
       return rec.AfterChainResolved
   }
   ```
   - 在 `OnNodeEvent` 校验完 `isDuplicateAckedNodeEvent` 与 `rec.CurrentEpoch > notice.Epoch` 后立即检查 `isSupersededSameEpochProgressEvent(rec, notice)`：若为真，解锁直接返回 `&OnNodeEventResp{Accepted: true, Duplicate: true, RunStatus: st.Status}, nil`！
2. **`TrapAnswer` 按 `CardID` 幂等与毒丸错误结构化返回**：
   - 在 `nodeStateRecord` 新增 `LastAckedTrapCardID string `json:"last_acked_trap_card_id,omitempty"``；
   - 在 `OnNodeEvent` 处理 `notice.TrapAnswer != nil` 前：若 `cardID := strings.TrimSpace(notice.TrapAnswer.CardID); cardID != "" && rec.LastAckedTrapCardID == cardID`，直接解锁返回 `&OnNodeEventResp{Accepted: true, Duplicate: true, RunStatus: st.Status}, nil`；并在 `applyTrapAnswerLocked` 开头同时检查 `step.Status == node.StatusSucceeded || step.Status == node.StatusFailed` 时直接幂等返回；处理成功后置 `rec.LastAckedTrapCardID = cardID`！
   - **毒丸防死循环**：若 `applyTrapAnswerLocked` 返回错误 `tErr != nil`，当 `errors.Is(tErr, node.ErrInvalidInput) || errors.Is(tErr, node.ErrInvalidDecision)` 时，解锁返回 **`&OnNodeEventResp{Accepted: false, RunStatus: st.Status, ErrorCode: ErrCodeInvalidInput, ErrorMessage: tErr.Error()}, nil`**（仅在 `!a.isAsyncMode()` 老单测下若原有测试断言 Go error 再按需保持，或检查 `run_actor_test.go`：若老单测直接调 `OnNodeEvent` 期望 `err != nil`，则仅在 `a.isAsyncMode()` 下转为结构化 `ErrorCode: ErrCodeInvalidInput` 返回 `nil` error，兼顾 100% 老单测兼容与 `RelayBus` 毒丸消账！）。
3. **三个入口在 `a.isAsyncMode()` 下的纯归约统一收口**：
   - **`OnNodeEvent`**：
     - 在重复 `StatusFallbackTriggered` 分支（L3461 & L3504）：当 `a.isAsyncMode()` 时不调 `a.retryFallbackAdvance`，仅当 `guard != nil && !st.ManualPaused` 时调用 `a.wakeReconcileAsync` 并返回 `{Accepted: true, Duplicate: true, RunStatus: runStatus}`；
     - 在 `saveStateLocked` 解锁后：若 `statusChanged` 调 `a.syncOperatorAndEvents(ctx, st)`，否则调用 `a.publishRunProjectionEvent(ctx, st)`（见 3.4 节）；当 **`a.isAsyncMode()`** 为真时，若 `shouldReconcile && !isTerminalRunStatus(st.Status) && st.Status != RunStatusDeleted` 则调用 `a.wakeReconcileAsync`，随后**无条件立即 `return &OnNodeEventResp{Accepted: true, RunStatus: st.Status}, nil`**（绝不往下执行 `CancelByRun` / `ResetForRerun` / `AdvanceForRework` / `a.Reconcile`）！
   - **`OnMergeCandidateResult`**：`saveStateLocked` 解锁后同步事件，当 `a.isAsyncMode()` 时按需 `wakeReconcileAsync` 并立即返回！
   - **`SubmitTrapDecision`（约 L8033）**：当 `a.isAsyncMode()` 时，不调 `a.applyTrapAnswerActions`（因为 `FallbackAdvancing` 已落盘交由 `Reconcile` 执行！）：若 `act.pollReminder != nil && act.pollReminder.unregister` 则注销对应轮询 Reminder；若 `act.terminalPublish` 则调 `a.publishTerminalRun(ctx)`；若 `act.reconcile && !isTerminalRunStatus(runStatus)` 则调 `a.wakeReconcileAsync(ctx, "trap_decision")`；立即返回！

### 3.4 锁外轻量投影事件发布（`publishRunProjectionEvent`）与 `syncOperatorAndEvents` 超时保护

> **[!WARNING] 铁律：严禁在持有 `a.mu`（如 `saveStateLocked` 内部）调用任何 Dapr PubSub 或跨 Actor RPC！**

1. **`syncOperatorAndEvents(ctx, st)`（仅顶层 `Run.Status` / `ErrorMessage` 变更或启停时调用）**：
   - 调用 `OperatorIndex.UpsertRun` 时使用 `opCtx, cancel := protocol.NewStepContext(context.WithoutCancel(ctx), protocol.DefaultFastActorRPCTimeout)`（`5s` 超时）；
   - 调用 `a.publishRunProjectionEvent(ctx, st)`。
2. **新增锁外方法 `publishRunProjectionEvent(ctx, st)`**：
   - **绝不调用 `OperatorActor.UpsertRun`**（避免子节点高频流转打爆全局单例 `OperatorActor`！）；
   - 仅当 `a.opts.EventPublisher != nil` 时，使用 `pubCtx, cancel := protocol.NewStepContext(context.WithoutCancel(ctx), protocol.DefaultRelayPublishTimeout)`（`2s` 超时）向 `sofa.run.events` 发布 `{"run_id": st.RunID, "namespace": st.Namespace, "status": st.Status, "error_message": st.ErrorMessage, "updated_at": st.UpdatedAt}`；
   - 在 `Reconcile`（当 `planResult.mutated` 落盘解锁后且未走 `syncOperatorAndEvents` 时）、`OnNodeEvent` 与 `OnMergeCandidateResult`（状态未跨顶层 `RunStatus` 但节点状态/展开/产物已更新落盘解锁后）调用 `a.publishRunProjectionEvent(ctx, st)`，确保 `112` 的 `RunStateCache` 与前端 `300ms` 防抖画布实时感知节点展开与新产物！
3. **`OperatorActor.RecoverActiveRuns` 双保险唤醒**：
   - 当 `a.opts.RelayPublisher != nil` 时，对每个待恢复 `runID`：先调用 `_ = a.opts.RelayPublisher.PublishWake(...)`，若同时配置了 `a.opts.ReminderScheduler != nil`，再调用 `_ = a.opts.ReminderScheduler.EnsureReconcileReminder(stepCtx, RunActorType, runID, DefaultReconcileReminderName, protocol.DefaultRelayWakeDelay, DefaultReconcileInterval)` 保底（防止 `--dev` 刚启动瞬态 `pubsub.in-memory` 尚未挂载订阅时漏掉唯一唤醒），记录至 `resp.RecoveredRunIDs` 后立即返回。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`TestRunActor_OnMergeCandidateResultNeverCallsGetMergeState`**：
   - 注入“若被调 `GetMergeState` 立即 `t.Fatal`”的 `MergeController` 桩，验证 `OnMergeCandidateResult` 与 `Reconcile` 在合并完成时均零 `GetMergeState` 调用并正确推进 `LatestTargetSHA`。
2. **`TestRunActor_AsyncSelfReworkInBothHumanTrapAndPRClosedPersistsGuard`**：
   - 分别在异步模式下验证 `trap "human"`（`target == ""` 及 `target == "caller"`）与 `trap_pr_closed`（`continue_rework`，含 `serialized_worker` 切片后缀）均正确写入 `FallbackAdvancing`、不在回调内调 `NodeController`，并在随后的 `Reconcile` 中精确执行一次 `ResetForRerun` + `AdvanceForRework`；重复送达同一 `CardID` 不双倍扣减预算。
3. **`TestRunActor_OnNodeEventProtectsWaitingHumanAndPausedFromLateRunningWhileAllowingTrapPass`**：
   - 验证同 Epoch 内：① `WAITING_HUMAN` 后收到迟到的普通 `RUNNING` 被忽略（返回 `Duplicate: true`，`ListDecisions(status=PENDING)` 仍能查到卡片）；② `WAITING_HUMAN` 后收到 `PAUSED` 正常生效；③ `WAITING_HUMAN` 后收到带 `TrapAnswer != nil` 的 `RUNNING` 正常通过推进。
4. **`TestRunActor_NodeProgressPublishesRunEventOutsideLockWithoutCallingOperatorUpsert`**：
   - 子节点状态变化或 `dynamic_worker` 展开但顶层 `RunStatus` 仍为 `RUNNING` 时，断言 `sofa.run.events` 收到广播而 `OperatorIndex.UpsertRun` 未被额外调用。
