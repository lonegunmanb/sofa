# Stage 5 P0 微切片 2：`bugfix-handoff-02-merge-and-rework`（合并链路签收制、幂等升版与单步超时接入）

> **所属批次**：[bugfix-handoff-protocol-overview.md](./bugfix-handoff-protocol-overview.md)（第 2 / 4 片）
> **前置依赖**：`bugfix-handoff-01-protocol-table`（建议在 `bugfix-merge-conflict-retry-ref-alignment` 之后或一并校验 `(BasedSource, BaseSHA)` 原子性）
> **修改文件范围**：
> - `internal/actor/merge/types.go`、`internal/actor/merge/actor.go`、`internal/actor/merge/merge_test.go`
> - `internal/actor/node/types.go`、`internal/actor/node/actor.go`、`internal/actor/node/node_test.go`（仅限 `AdvanceForRework` 的 `ExpectedEpoch` 幂等保护）
> - `internal/actor/run/types.go`、`internal/actor/run/run_actor.go`、`internal/actor/run/run_test.go`
> - `specs/bugfix-handoff-02-merge-and-rework/`（Spec Kit 规范产物）
>
> **范围红线**：本切片聚焦打通 **`MergeActor` ↔ `RunActor` 协议闭环与冲突打回幂等升版**；`NodeActor` 普通节点结果 Outbox 留给切片 `03`，`WorkerDaemon` 交作业重试留给切片 `04`，严禁跨片大包大揽。

---

## 1. 精确改动设计契约

### 1.1 `MergeActor`：持久化待签收箱（Outbox）+ `FAILED` 终态去重 + 记账即挂断
1. **持久化 `PendingAcks` 与催收闹钟**（`internal/actor/merge/actor.go` & `types.go`）：
   - 在 `persistedMergeState` 中新增 `PendingAcks []MergeCandidateNotification`（按产生顺序去重保存尚未收到 `RunActor` 签收章或作废章的候选结果通知），新增催收闹钟名常量 `DefaultAckRetryReminderName = "merge-ack-retry"`。
   - 当候选进入终态（`ReportCandidateResult` 或 `failHeadTicket` / 派发硬失败）生成 `notice` 时，**在同一次 `saveStateLocked` 事务中将 `notice` 写入 `state.PendingAcks`**，彻底消灭 `_ = notifier.OnMergeCandidateResult(...)` 失败即丢失的漏洞。
2. **基于 `internal/protocol` 驱动签收销账**：
   - 升级 `RunMergeNotifier.OnMergeCandidateResult` 返回签收响应（或精确解析 `run.OnMergeCandidateResultResp` + `error` 为 `protocol.AckVerdict`）：
     - `err != nil` → `protocol.AckRetryableError`；
     - `resp.Accepted == true` → `protocol.AckAccepted`（或 `AckDuplicateNoOp`）；
     - `resp.IgnoredStale == true || resp.ErrorCode == "NOT_FOUND" || resp.RunStatus == "DELETED"` → `protocol.AckStaleOrDeleted`。
   - 将 `verdict` 送入 `protocol.LookupOutboxTransition(protocol.BoundaryMergeToRun, protocol.OutboxPendingAck, verdict)`：
     - 当 `ClearOutboxItem == true` 时，从 `state.PendingAcks` 移除该 `RequestID` 并落盘；若 `PendingAcks` 已空则注销 `merge-ack-retry` 闹钟安心休眠；
     - 当 `EnsureRetryTimer == true` 时，保留 `PendingAcks` 并确保注册 `merge-ack-retry` 闹钟（周期 `protocol.DefaultOutboxRetryPeriod = 5s`）。
   - `ReminderCall` 同时识别 `a.reminderName`（槽位重试）与 `"merge-ack-retry"`（遍历冲刷 `PendingAcks`，每跳使用 `protocol.NewStepContext(..., 30s)`）。
3. **记账即挂断（Relay Detach）**：
   - 在生产 Dapr 模式（`a.clientProvider != nil`）下，`ReportCandidateResult` 落盘 `History` + `PendingAcks` 并释放槽位后，注册 `DueTime = 10ms, Period = 5s` 的 `"merge-ack-retry"` 闹钟，**立即向 `WorkerDaemon` 返回 `&ReportCandidateResultResp{Accepted: true}`**，不在 `WorkerDaemon` 的请求上下文里同步阻塞串联 `RunActor`；
   - 在纯内存单元测试模式（`a.clientProvider == nil`）下，使用 `protocol.NewStepContext(..., 30s)` 同步执行一次 `flushPendingAcks`，若返回 `AckRetryableError` 则保留在 `PendingAcks` 供测试显式调用 `ReminderCall("merge-ack-retry", ...)` 验证重发。
4. **修复 `findActiveOrTerminalTicket` 硬故障去重漏洞**（`internal/actor/merge/actor.go:1138-1143`）：
   - 历史匹配条件由 `Completed || ReworkRequired` 扩展为 **`Completed || ReworkRequired || Failed`**（注意：`TicketStatusCancelled` 仍**不**作为终态拦截，以保证 `PauseRun(immediate)` 取消后的 `ResumeRun` 能正常为同一 `(MergeEpoch, SourceEpoch)` 重新入队！）。

### 1.2 `NodeActor.AdvanceForRework`：幂等版本号保护（防重发跳两版）
- 在 `node.AdvanceForReworkReq`（`internal/actor/node/types.go:373`）中新增可选字段：
  ```go
  ExpectedEpoch uint64 `json:"expected_epoch,omitempty"`
  ```
- 在 `NodeActor.AdvanceForRework`（`internal/actor/node/actor.go:520-575`）中：
  - 若 `req.ExpectedEpoch > 0`：
    - 当 `state.CurrentEpoch == req.ExpectedEpoch && state.Status == StatusPending`（说明前一次 `AdvanceForRework` 实际已成功落盘，只是回包超时触发了 `RunActor` 重试）：仅幂等对齐 `(BaseSHA, BasedSource)`，**绝不再次执行 `state.CurrentEpoch++`，也绝不重复追加第二条 `[Rework Required]` interjection**，直接返回 `Epoch: state.CurrentEpoch, Status: state.Status`；
    - 当 `state.CurrentEpoch > req.ExpectedEpoch`：同样不自增，直接返回当前状态供调用方按过期感知处理；
  - 若 `req.ExpectedEpoch == 0`：保持原有无条件 `state.CurrentEpoch++` 兼容既有调用。

### 1.3 `RunActor`：接入 `internal/protocol` 合并状态机、尖端保护与单步 30 秒秒表
1. **结构化候选跟踪账本**（`internal/actor/run/run_actor.go`）：
   - 在 `nodeStateRecord` 中新增 `MergeCandidates map[string]MergeCandidateTrack`（同时在读写时保持 `EnqueuedSources` 镜像同步以兼容旧持久化快照平滑升级）：
     ```go
     type MergeCandidateTrack struct {
         SourceEpoch       uint64                   `json:"source_epoch"`
         TargetSourceEpoch uint64                   `json:"target_source_epoch,omitempty"`
         RequestID         string                   `json:"request_id,omitempty"`
         State             protocol.MergeTrackState `json:"state"`
         ReworkBaseSHA     string                   `json:"rework_base_sha,omitempty"`
         ReworkBasedSource string                   `json:"rework_based_source,omitempty"`
         ReworkReason      string                   `json:"rework_reason,omitempty"`
     }
     ```
2. **统一通过 `protocol.LookupMergeTransition` 消费入队回包、工头通知与对账结果**：
   - **彻底修复 `EnqueueCandidate` 返回值消费（`run_actor.go:867-896`）**：
     - 根据返回的 `resp.Ticket.Status` 映射为 `MergeEvTicketActive` / `MergeEvTicketCompleted` / `MergeEvTicketReworkRequired` / `MergeEvTicketFailed` 送入 `protocol.LookupMergeTransition`；
     - 若命中 `MergeEvTicketCompleted`（如本次线上故障重试命中去重历史单）：直接置为 `MERGED`、擦除 `mRec.ErrorMessage = ""`、单调更新尖端 SHA，并置 `WakeReconcileImmediate` 让 `Reconcile` 当轮立即进入下一迭代把 `merge.integrate` 结算为 `SUCCEEDED`！
     - 若 `EnqueueCandidate` 返回时该候选已被并发通知推进到 `MERGED` / `REWORK_ADVANCING` / 新 `SourceEpoch`，协议表自动拒绝倒退覆盖。
   - **冲突打回两阶段推进（`REWORK_ADVANCING` → `AdvanceForRework`）**：
     - 无论是 `OnMergeCandidateResult` 还是 `EnqueueCandidate` 收到 `REWORK_REQUIRED`，统一查表：仅当协议表返回 `IncrementReworkCount == true` 时扣减 1 次 `ReworkCounts`（超出 `max_reworks` 则置 `FAILED`）；重复到达返回 `Accepted: true`（补盖签收章）且不扣次数；
     - 进入 `REWORK_ADVANCING` 时记录 `TargetSourceEpoch = SourceEpoch + 1` 与对齐的 `(ReworkBasedSource, ReworkBaseSHA)`，**此时还不将 `srcRec.Status` 放回可派发的 `PENDING`**；
     - 在锁外（及后续 `Reconcile` 巡检遇到残留 `REWORK_ADVANCING` 时）调用 `NodeController.AdvanceForRework(..., ExpectedEpoch: TargetSourceEpoch)`：仅当 RPC 成功确认源节点已达 `TargetSourceEpoch` 后，触发 `MergeEvSourceEpochAdvanced` 才将 `srcRec` 原子更新为 `(CurrentEpoch: TargetSourceEpoch, Status: PENDING, BasedSource, BaseSHA)` 准备重派！
3. **合并尖端 SHA 单调保护**：
   - 非共享分支（`!mRec.SharedTargetBranch`）：始终优先采用 `MergeActor` 汇报的最新 `LatestTargetSHA`（若去重历史单携带的 `MergedCommitSHA` 旧于已知 `mRec.LatestTargetSHA`，保留 `mRec.LatestTargetSHA` 不倒退；必要时通过 `GetMergeState` 对齐 `LatestTargetSHA`）；
   - 共享分支：仅在新完成单推进尖端时前推 `CommitSHA`。
4. **`PAUSING` 在途收尾与级联重置清理**：
   - `hasInFlightExecution` 将 `ENQUEUING | ENQUEUED | REWORK_ADVANCING` 视为在途；在 `PAUSING` 期间允许已完成签收的 `merge` 节点正常完成 `allMerged -> SUCCEEDED` 结算，避免卡死在 `PAUSING`；
   - `resetMergeRecordForCascade` 执行 `MergeEpoch++` 时，同步清空 `MergeCandidates`、`EnqueuedSources`、`ReworkCounts`、`BasedSource` 与 `BaseSHA`。
5. **单步独立 30 秒秒表 & Dapr 记账即挂断**：
   - `Reconcile` 中每一次调用 `NodeController.StartOrResume`、`MergeController.EnqueueCandidate`、`NodeController.AdvanceForRework` 及状态落盘均使用 `protocol.NewStepContext(..., 30s)`，彻底斩断上游超时传染；
   - Dapr 模式（`a.opts.ClientProvider != nil`）下，`OnMergeCandidateResult` 完成状态落盘后通过 `EnsureReconcileReminder(..., dueTime=10ms, period=ReconcileInterval)` 接力触发 `Reconcile` 并立即返回签收章。

---

## 2. 强制 Red → Green TDD 测试清单

1. **`TestRunActor_MergeEnqueueCanceledThenDeduplicatedCompletedSettlesSucceeded`（线上原发故障精准复现）**：
   - 4 个子切片中第 4 个切片首次 `EnqueueCandidate` 返回 `context.Canceled`（但 `MergeActor` 已落盘完成 `7ebf1c62b`），同时模拟 `OnMergeCandidateResult` 首次超时失败；
   - 验证：① `MergeActor` `PendingAcks` 保留未签收通知并在 `ReminderCall("merge-ack-retry")` 时重发成功；② 即使在重发前 `RunActor` 先触发 `Reconcile` 重试 `EnqueueCandidate` 拿到 `Deduplicated: true, Status: COMPLETED`，`merge.integrate` 也当场清空 `ErrorMessage`、置为 `SUCCEEDED`、产出最新尖端 SHA `7ebf1c62b`。
2. **`TestMergeActor_OutboxStopsRetryingOnStaleOrDeletedRun`**：
   - 当 `RunActor` 返回 `IgnoredStale: true` 或 `ErrorCode: NOT_FOUND`（作废免签章）时，断言 `MergeActor` 立即清空 `PendingAcks` 并注销 `"merge-ack-retry"` 闹钟。
3. **`TestRunActor_MergeReworkDuplicateDeliveryAndFailedAdvanceNeverDoubleCountsOrDispatchesStaleEpoch`**：
   - 模拟同一 `(SourceEpoch=1)` 的冲突通知重复投递 3 次，且第 1 次 `NodeController.AdvanceForRework` 超时失败：
   - 断言 `ReworkCounts` 只加 1（绝不误爆 `max_reworks`）、在 `AdvanceForRework` 成功前 `Reconcile` 绝不派发 `epoch=1` 的旧节点、第 2 次 `AdvanceForRework(ExpectedEpoch=2)` 幂等升至 `epoch=2`（绝不升到 `3`）后正常重派。
4. **`TestRunActor_OutOfOrderMergeRecoveryPreservesLatestTargetSHA`**：
   - `b(sha1) -> c(sha2) -> d(sha3) -> a(sha4)` 依次合入，`c/d/a` 先完成签收（`LatestTargetSHA = sha4`），`b(sha1)` 的通知最后补签收，断言最终 `merge` 节点的 `CommitSHA == sha4` 而非倒退为 `sha1`。
5. **`TestMergeActor_DeduplicatesFailedTicketButAllowsRetryAfterCancelled`**：
   - 验证 `TicketStatusFailed` 被 `EnqueueCandidate` 幂等识别并使 Run 立即 `FAILED`（不无限重排）；而 `PauseRun(immediate)` 产生的 `TicketStatusCancelled` 在 `ResumeRun` 后允许重新入队合并成功。

---

## 3. 验收门禁
- `gofmt -l .` 输出为空
- `go vet ./...` 零告警
- `go test ./... -count=1` 全绿
