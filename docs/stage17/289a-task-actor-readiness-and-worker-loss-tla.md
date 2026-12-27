# 分片 289a：`TaskSpec`/`TaskActor` `RequeueOnWorkerLoss`、`ReportReadiness` 与 TLA+ 形式化证明

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§4.1）。
> **所属阶段**：Stage 17 Track C（通用长任务控制面原语第 1 片：`nib/model` + `TaskActor` 领域状态机 + 存量信封升级迁移 + TLA+ 形式化证明与负控测试，不触碰 `executor.proto` 或 `nib/worker`）
> **前置依赖**：`285e`（与 Track B 相互独立、可并行推进）。
> **工作量预算**：`C=3, B=2 (nib/model 契约 + TaskActor 正式规约与双生成边界), L=3 (实测存量非测试代码: task.go(396) + task/types.go(467) + domain 7 文件(1,071) + task_spec.go(748) + gen/task/logic.go(430) + gen/task/actor.go(805) = 3,917 LOC), S=2 (WorkerDead/ReportReadiness 围栏与 Outbox 回滚 + 升级前信封迁移), G=2 (sofa-spec-gen 双生成 + scripts/verify-tla.sh --update-lock 与负控测试) => SWU=12`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **增量扩展 `nib/model` 与 `nib/actor/task` 契约（全部 `omitempty`，100% 向后兼容）**：
     - `nib/model/task.go`：
       - `TaskSpec` 新增 `RequeueOnWorkerLoss *bool \`json:"requeue_on_worker_loss,omitempty"\`` 及辅助方法 `func (t TaskSpec) EffectiveRequeueOnWorkerLoss() bool`（`nil` 或 `*true` 返回 `true`；仅显式 `*false` 返回 `false`）；
       - 新增标准原因常量 `TerminationReasonWorkerLost = "WORKER_LOST"`、`AttemptReasonWorkerLost = "WORKER_LOST"`、`AttemptReasonEvacuated = "EVACUATED"`；
     - `nib/actor/task/types.go`：
       - `TerminalReceipt` 新增 `TerminationReason string \`json:"termination_reason,omitempty"\``；
       - `WorkerDeadResp` 新增 `Failed bool \`json:"failed,omitempty"\``、`TerminationReason string \`json:"termination_reason,omitempty"\``；
       - `GetTaskResp` 新增 `LastAttemptReason string`、`Ready bool`、`ReadinessMessage string`、`StatusAnnotations map[string]string`（均 `omitempty`）；
       - 新增 `ReportReadinessReq{TaskID, Generation, Attempt, LeaseID, Ready, Message, Annotations, ReportedAt}`、`ReportReadinessResp{Accepted, Changed, Ready, Reason}` 及 `ReadinessChangedPayload{TaskID, Generation, Attempt, Owner, Ready, ReadinessMessage, StatusAnnotations, ChangedAt}`。
  2. **实现纯领域状态机扩展（`nib/actor/task/domain/`，严格满足 `hookspurity` `[HP001]`–`[HP005]`）**：
     - **`State.Clone()` 与 `cloneSpec()` 深拷贝防回滚污染（`state.go`、`query.go`）**：
       - `TaskRecord` 新增 `LastAttemptReason`、`AttemptStarted bool`、`Ready bool`、`ReadinessMessage string`、`StatusAnnotations map[string]string`；
       - `State.Clone()`（`L135-167`）深拷贝 `StatusAnnotations`（`maps.Clone`），`cloneSpec()` 深拷贝 `*bool` `RequeueOnWorkerLoss`，防止 `ErrOutboxBackpressure`/`SaveAtomic` 失败回滚时污染内存状态；
       - `clearTaskLease`（`L70`）统一清零 `rec.Ready = false` 与 `rec.ReadinessMessage = ""`（`StatusAnnotations` 在终态保留供排障查询，仅在新 attempt `BindLease` 时清零）；
       - `StartExecution`（`start_execution.go`）与 `Checkpoint`（`checkpoint.go`）在成功受理时置 `rec.AttemptStarted = true`；`BindLease`、`Pause`、`WaitForHuman`、`WaitHuman`、`ConfirmRelease`（离开 `PAUSING`）、`finalizeTerminal` 均置 `rec.AttemptStarted = false`；`Project`（`query.go`）深拷贝输出新增字段；
     - **`WorkerDead` 策略分叉与防僵尸重复结算（`verdicts.go`、`bind.go`、`terminal.go`、`bind_test.go`）**：
       - `WorkerDeadVerdict` 新增 `WorkerDeadFailed WorkerDeadVerdict = "failed"`；`domain.WorkerDead` 扩展签名为 `(WorkerDeadVerdict, *tasktypes.WorkerDeadResp, error)`（同步更新 `bind_test.go:55,81,88`）；
       - **`LAUNCHING` 或 `rec.Spec.EffectiveRequeueOnWorkerLoss() == true`**：保持 `rec.AttemptStarted` 原值（`LAUNCHING` 时为 `false`），执行重排，写入 `rec.LastAttemptReason`（空时默认 `"WORKER_LOST"`，`"EVACUATED"` 原样保留），返回 `WorkerDeadRequeued`；
       - **`RUNNING` 且 `!rec.Spec.EffectiveRequeueOnWorkerLoss()`**：调用 `finalizeTerminal(st, model.TaskStatusFailed, "", nil, "worker lost (requeue_on_worker_loss=false)", now, now)`，写入 `receipt.TerminationReason = model.TerminationReasonWorkerLost`（严格保持 `ArtifactPin` + `PendingRelease` + `TerminalEvent` Outbox，Outbox 满时返 `ErrOutboxBackpressure` 回滚），置 `rec.AttemptStarted = false`，返回 `(WorkerDeadFailed, &WorkerDeadResp{Accepted: true, Failed: true, TerminationReason: "WORKER_LOST"}, nil)`；
       - **封堵僵尸 Worker `completeDuplicate` 覆写漏洞（`terminal.go:46`）**：`completeDuplicate` 除守卫 `rec.TerminalFromCancel` 外，**必须同步守卫 `receipt.TerminationReason != ""`**——任何控制面终结（含 `WORKER_LOST`）后到达的迟到 `CompleteTask` 一律返回 `CompleteStale`，绝不返回 `CompleteDuplicate`；
     - **`ReportReadiness` 与防头阻塞 `ReadinessChangedEvent`（新建 `readiness.go` + `events.go`）**：
       - 签名 `ReportReadiness(st *State, req *tasktypes.ReportReadinessReq, now time.Time) (ReportReadinessVerdict, *tasktypes.ReportReadinessResp, error)`（`ReadinessAccepted`/`ReadinessStale`/`ReadinessRejected`）；
       - 校验 `req.TaskID == rec.TaskID`、`rec.Status == model.TaskStatusRunning`、`requireActiveFence` 与 `rec.EstopGeneration == 0`；
       - **`StatusAnnotations` 硬约束（遵守 `hookspurity` `[HP003]` 严禁包级 `var keyRE = regexp.MustCompile(...)`，必须用纯 ASCII 字节循环校验）**：`len <= 32`、key 符合 `^[A-Za-z0-9][A-Za-z0-9._:/-]{0,63}$`、全部 key/value 有效 UTF-8、JSON 序列化字节 `<= 8192`；通过后全量替换 `rec.StatusAnnotations`（空 map 置 `nil`），规范化 `rec.ReadinessMessage`；
       - **同值 `Ready` 幂等更新**：若 `oldReady == req.Ready`，仍更新 `ReadinessMessage`/`StatusAnnotations`/`UpdatedAt` 返回 `(ReadinessAccepted, {Accepted: true, Changed: false, Ready: req.Ready}, nil)` 且不写 Outbox；
       - **翻转 `oldReady != req.Ready` 时追加防头阻塞 `ReadinessChangedEvent`（`events.go`）**：
         - `TargetActorType: "nib.event_journal"`（带点逻辑非 Dapr 目标，既不会被 `RelayBus` 误发至无此方法的 `RunActor` 导致队头毒丸死锁、阻断 `OnTaskTerminal`，又为 Slice `293` 提供精确事件入库路由键）、`TargetActorID: rec.TaskID`、`TargetMethod: "task.readiness_changed"`、`Boundary: string(protocol.BoundaryWorkerToActor)`；
         - `EventID`: 先递增 `st.NextEventSeq++`，构造 `fmt.Sprintf("%s/readiness/%d/%d/%d", rec.TaskID, rec.Generation, rec.Attempt, st.NextEventSeq)`（杜绝同一 attempt 多次翻转碰撞）；`Payload` 序列化 `ReadinessChangedPayload`；Outbox 满时返 `ErrOutboxBackpressure` 回滚。
  3. **更新 `contracts/actors/task_spec.go`、修复升级前信封迁移并完成 TLC 形式化与负控证明**：
     - **`TaskCtrl` 精确控制投影（`contracts/actors/task_spec.go:171-187`）**：新增 3 个极简标量位（不放任何富字符串）：
       - `RequeueOnWorkerLoss bool`（`SubmitAccepted` 置 `true`；新增 `SubmitAcceptedNoRequeue` 置 `false`）；
       - `AttemptStarted bool`（仅 `OnStartExecution`/`OnCheckpoint` 置 `true`；`OnSubmitTask`/`OnBindLease`/`OnPauseTask`/`OnWaitForHuman`/`OnWaitHuman`/`OnCompleteTask`/`OnCancelTask`/`WorkerDeadFailed`/`OnConfirmRelease` 离开 `PAUSING` 均置 `false`；`WorkerDeadRequeued` 保持原值）；
       - `Ready bool`（仅新增 `//sofa:rpc method=ReportReadiness req=*tasktypes.ReportReadinessReq resp=*tasktypes.ReportReadinessResp` 在 `ctrl.Status == "RUNNING" && ctrl.LeaseHeld && ctrl.TerminalStatus == "none"` 下设为 `req.Ready`；**所有其他转换——包含 `task_spec.go:381-387` 无守卫的 `CompleteDuplicate` 与 `L530-544` `CancelTerminal`——均显式置 `ctrl.Ready = false`**）；
     - **`HandleWorkerDead` 守卫与精确单态安全不变量**：
       - `case WorkerDeadRequeued:` 守卫 `ctrl.TerminalStatus == "none" && ctrl.LeaseHeld && (ctrl.RequeueOnWorkerLoss || ctrl.Status != "RUNNING")`；
       - `case WorkerDeadFailed:` 守卫 `ctrl.TerminalStatus == "none" && ctrl.LeaseHeld && ctrl.Status == "RUNNING" && !ctrl.RequeueOnWorkerLoss`，置 `Status = "FAILED"`、`TerminalStatus = "FAILED"`、`LeaseHeld = false`、`ClaimPending = false`、`Ready = false`、`AttemptStarted = false`、`ArtifactPinned = true`、`RequeueAfterRelease = false`、`WaitForHumanAfterRelease = false` 并入队 `PendingReleases`；
       - `Inv_ReadyOnlyWhileRunning(ctrl *TaskCtrl) bool`: `return actorspec.Implies(ctrl.Ready, ctrl.Status == "RUNNING" && ctrl.LeaseHeld && ctrl.TerminalStatus == "none")`；
       - `Inv_NonReplayableNeverRequeuesAfterStart(ctrl *TaskCtrl) bool`: `return actorspec.Implies(!ctrl.RequeueOnWorkerLoss && ctrl.RequeueAfterRelease, !ctrl.AttemptStarted)`（`WorkerDeadFailed` 的 pin/零租约/释放已由既有 `Inv_PinnedUntilAck`/`Inv_TerminalZeroLease`/`Inv_PendingReleaseConverging` 自动覆盖）；
     - **升级前存量信封迁移与 `VerifyDomainParity`（`nib/actor/gen/task/actor.go`、`logic.go`、`task_actor_test.go`）**：
       - 在 `actor.go:536-652` `normalizeTaskEnvelopeOnLoad` 中：若 `dom.Task == nil` 清零 `ctrl.Ready`/`ctrl.AttemptStarted`；若 `dom.Task != nil`，同步 `ctrl.RequeueOnWorkerLoss = rec.Spec.EffectiveRequeueOnWorkerLoss()`（防旧信封 JSON 缺省反序列化为 `false` 导致 `OnWorkerDead` 校验失败砖死）、`ctrl.Ready = rec.Ready` 与 `ctrl.AttemptStarted = rec.AttemptStarted || rec.Status == model.TaskStatusRunning`；在 `applyClosedRelease`（`L467-516`）离开 `PAUSING` 时清零 `ctrl.Ready`/`ctrl.AttemptStarted`；
       - 在 `logic.go` 接入 `SubmitAcceptedNoRequeue`、`WorkerDeadFailed` 错误透传、`ReportReadiness`，并在 `VerifyDomainParity`（`L298-430`）核验 `ctrl.Ready == rec.Ready`、`ctrl.RequeueOnWorkerLoss == rec.Spec.EffectiveRequeueOnWorkerLoss()` 及 `dom.Task == nil => !ctrl.Ready`；
     - 运行 `sofa-spec-gen` 重生成 `domain_iface.gen.go`/`task_actor.gen.go`，新增 `//go:build formal` 负控单测 `nib/specgen/task_worker_loss_formal_test.go`（3 条负控：1. 去掉 `WorkerDeadRequeued` 的 `!RUNNING` 守卫验证 `Inv_NonReplayableNeverRequeuesAfterStart` 触发违例；2. 漏清 `ctrl.Ready` 验证 `Inv_ReadyOnlyWhileRunning` 触发违例；3. `WorkerDeadFailed` 漏设 `ArtifactPinned = true` 验证 `Inv_PinnedUntilAck` 触发违例），并运行 `SOFA_TLC_MAX_HEAP=1536m SOFA_TLC_WORKERS=2 GOMEMLIMIT=3GiB bash ./scripts/verify-tla.sh --update-lock` 刷新 `proofs.lock.json`（注：`ControllerTask`/`TaskWorkerCluster`/`TaskRegistryCluster` 使用固定组合模板，状态数基本不变且均远低于预算 `50k`/`500k`/`750k`，`Task <= 50k`）。
- **严禁触碰的禁区**：
  - 严禁在本片修改 `executor.proto`、`nib/worker`、`nib/server/dispatcher.go` 或 `nib/worker/executor/container`（留待紧邻分片 `289b`）；
  - 严禁在 `nib/actor/task/domain/` 使用包级 `regexp.MustCompile`（触发 `hookspurity` `[HP003]`），严禁向 `RunActor` 等无对应方法的业务 Actor 发送 `ReadinessChangedEvent`；
  - 严禁手改 `*.gen.go` 或跳过 `scripts/verify-tla.sh --ci`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/model/task.go` | `TaskSpec` 新增 `RequeueOnWorkerLoss *bool`、`EffectiveRequeueOnWorkerLoss()` 与原因常量 |
| Modify | `nib/actor/task/types.go` | 扩展 `TerminalReceipt`/`WorkerDeadResp`/`GetTaskResp`，新增 `ReportReadinessReq/Resp` 与 `ReadinessChangedPayload` |
| Modify | `nib/actor/task/domain/verdicts.go` | 新增 `WorkerDeadFailed` 与 `ReportReadinessVerdict` |
| Modify | `nib/actor/task/domain/state.go` | `TaskRecord` 新增状态字段、`clearTaskLease` 清零 `Ready`/`ReadinessMessage`，`State.Clone()`/`cloneSpec()` 深拷贝 |
| Modify | `nib/actor/task/domain/bind.go` | `WorkerDead` 扩展返回 `error` 并实现 `LAUNCHING` 重排 vs `RUNNING && !RequeueOnWorkerLoss` 终态 `FAILED(WORKER_LOST)` |
| Modify | `nib/actor/task/domain/start_execution.go` | `StartExecution` 成功受理时置 `rec.AttemptStarted = true` |
| Modify | `nib/actor/task/domain/checkpoint.go` | `Checkpoint` 成功受理时置 `rec.AttemptStarted = true` |
| Modify | `nib/actor/task/domain/control.go` | `Pause`/`WaitForHuman`/`WaitHuman`/`ConfirmRelease` 同步清零 `rec.AttemptStarted = false` |
| Modify | `nib/actor/task/domain/terminal.go` | `finalizeTerminal` 写 `TerminationReason` 并清零 `Ready`/`AttemptStarted`；`completeDuplicate` 守卫 `TerminationReason != ""` |
| Create | `nib/actor/task/domain/readiness.go` | 实现 `ReportReadiness`（围栏、纯 ASCII `StatusAnnotations` 全量替换校验、幂等与翻转事件） |
| Modify | `nib/actor/task/domain/events.go` | 新增指向 `"nib.event_journal"` 且带单调 `EventID` 的 `ReadinessChangedEvent` |
| Modify | `nib/actor/task/domain/query.go` | `Project` 深拷贝投影 `LastAttemptReason`/`Ready`/`ReadinessMessage`/`StatusAnnotations` |
| Modify | `nib/actor/task/domain/bind_test.go` | `L55,81,88` 适配 `domain.WorkerDead` 新三返回值签名 |
| Create | `nib/actor/task/domain/readiness_and_worker_loss_test.go` | 覆盖 `WorkerDead` 分叉/僵尸 `CompleteStale`/`ErrOutboxBackpressure` 回滚与 `ReportReadiness` 全边界 |
| Modify | `contracts/actors/task_spec.go` | `TaskCtrl` 新增 `RequeueOnWorkerLoss`/`AttemptStarted`/`Ready`、`OnReportReadiness`、`WorkerDeadFailed` 与两条单态不变量 |
| Modify | `nib/actor/gen/task/logic.go` | 对接 `SubmitAcceptedNoRequeue`、`WorkerDeadFailed`、`ReportReadiness` 与 `VerifyDomainParity` |
| Modify | `nib/actor/gen/task/actor.go` | `normalizeTaskEnvelopeOnLoad` 迁移旧信封与 `applyClosedRelease` 清零 `Ready`/`AttemptStarted` |
| Modify | `nib/actor/gen/task/domain_iface.gen.go` | 由 `sofa-spec-gen` 重新生成（严禁手改） |
| Modify | `nib/actor/gen/task/task_actor.gen.go` | 由 `sofa-spec-gen` 重新生成（严禁手改） |
| Modify | `nib/actor/gen/task/task_actor_test.go` | 新增 `ReportReadiness`、`WorkerDeadFailed` 与旧信封 `OnLoad` 迁移防砖死回归单测 |
| Create | `nib/specgen/task_worker_loss_formal_test.go` | `//go:build formal` 3 条 TLC 负控测试（违例验证） |
| Modify | `verification/tla/generated/proofs.lock.json` | 随 4 个受影响 `.tla`/`.cfg` 由 `scripts/verify-tla.sh --update-lock` 同步刷新 |

---

## 3. 实施要点与验收门禁

1. **形式化可证性、防毒丸与旧信封兼容铁律**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30` 且通过 `hookspurity`（`nib/actor/task/domain/` 禁用包级 `regexp.MustCompile`）；`TaskCtrl` 必须包含 `AttemptStarted` 以支撑单态不变量 `Inv_NonReplayableNeverRequeuesAfterStart` 与负控可检；`normalizeTaskEnvelopeOnLoad` 必须同步 `RequeueOnWorkerLoss` 防升级砖死；`ReadinessChangedEvent` 必须路由至 `"nib.event_journal"` 杜绝 `RelayBus` 队头阻塞；`completeDuplicate` 必须对 `TerminationReason != ""` 返 `CompleteStale`。
2. **验收命令**：
   - `go test -race ./nib/model/... ./nib/actor/task/... ./nib/actor/gen/task/...`
   - `go run ./cmd/hookspurity ./nib/actor/task/domain/...`
   - `SOFA_TLC_MAX_HEAP=1536m SOFA_TLC_WORKERS=2 GOMEMLIMIT=3GiB bash ./scripts/verify-tla.sh --ci`
   - `go test -tags=formal -run TestFormalTaskWorkerLossNegativeControls ./nib/specgen/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
