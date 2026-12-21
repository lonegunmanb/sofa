# 分片 262：跨边界防漂移审计与加固（`TaskActor` 域围栏、`Dispatcher` 过期世代停摆与 `Server`/`RunActor` 暂停竞态收口）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [task-dispatch-formal-hardening-design.md](./task-dispatch-formal-hardening-design.md)（尤其是 §2.1 与 §3.2–§3.4）。
> **所属阶段**：阶段 D（跨边界 Model–Implementation Gap 审计与端到端混沌验收）
> **前置依赖**：分片 `254`（`TaskRegistryCluster` 乱序重放证明）、分片 `259`（`TaskWorker` 切流完成）、分片 `261`（`TaskWorkerCluster` 组合协议 TLC 证明）。
> **工作量预算**：`C=3, B=2, L=3 (nib/actor/task/domain/{control,terminal,bind,query}.go + nib/server/{dispatcher,handlers}.go + internal/actor/run/nib_task_bridge.go 精准微创加固 ≈3,300 LOC；run_actor.go 仅 2 行 case 路由), S=2, G=0 => SWU=10`（上限 `<=10`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  逐边对照阶段 A/B/C 形式化证明过的全部跨 Actor 协议不变量（`ProcessRegistry`、`TaskRegistryCluster`、`TaskWorker`、`TaskWorkerCluster`），封堵实盘审计在 `nib/actor/task/domain/`、`nib/server/` 与 `internal/actor/run/` 中发现的 **6 处真实跨边界围栏缺口**（零新增包依赖、零修改 `.tla` 契约、100% 保持 `hookspurity` 与全仓库既有测试兼容）：
  1. **`TaskActor` `Pause` 在 `PAUSING`/`PAUSED` 状态的 `ControlVersion` 围栏补齐与 `TaskCtrl` 同步收敛（`nib/actor/task/domain/control.go:185-225`）**：
     - 现状缺陷：当任务因 `WorkerDead`（`RequeueAfterRelease=true`）或 `WaitForHuman`（`WaitForHumanAfterRelease=true`）处于 `PAUSING` 时，旧版本/乱序 `PauseTaskReq`（`ControlVersion <= AppliedControlVersion`）直接跳过版本校验并静默覆写 `RequeueAfterRelease = false` / `WaitForHumanAfterRelease = false`，且合法高版本覆盖 `PAUSING`/`PAUSED` 时忘记更新 `rec.AppliedControlVersion = req.ControlVersion`；
     - 精准加固：提取 `pauseAlreadyPausingOrPaused` 辅助函数（保 `funlen <= 80` / `gocognit <= 30`）：
       - 仅当 `rec.ManualPaused && req.ControlVersion == rec.AppliedControlVersion` 时放行精确幂等重放，**并在重放分支内同样保留 `PAUSING && len(PendingReleases) == 0 -> PAUSED` 收敛**（与生成代码 `nib/actor/gen/task/task_actor.gen.go:960-963` 严格同构，杜绝 `TaskDomain`/`TaskCtrl` 状态漂移！）；
       - 其余一切情形严格要求 `req.ControlVersion > rec.AppliedControlVersion` 并写入 `rec.AppliedControlVersion = req.ControlVersion`（同时返回 `PausePaused` 兼容 `bind_test.go:90` `TestStaleWorkerDeadAndExplicitPauseWinOverRequeue`）。
  2. **`RunActor` 联动：`resumeOneNibTask` 优雅吸收已被更新 `Pause` 覆盖的 `CONTROL_VERSION_STALE`（`internal/actor/run/nib_task_bridge.go` & `run_actor.go:8292-8315`）**：
     - 现状缺陷：上述加固让高版本 `Pause(CV=3)` 命中已 `PAUSED(CV=1)` 任务时正确推进 `AppliedControlVersion = 3`；此时先前在途的 `Resume(CV=2)` 收到 nib 权威返回的 HTTP `409 CONTROL_VERSION_STALE`。但 `run_actor.go:8297-8306` 未识别 `CONTROL_VERSION_STALE` 属于已被覆盖的过期恢复，仍向上返回 `rErr`，导致 `TestRound2ResumeDeliveryAfterNewerPause`（`internal/actor/run/nib_task_bridge_real_nib_test.go:556-583`）在 `check-go-quality.go` 反向依赖闭包中失败；
     - 精准加固：在 `nib_task_bridge.go` 新增 `isNibControlVersionStale(err error) bool` 与 `(*RunActor).releaseSupersededNibResume(...)`（仅当 `cur.ManualPaused || rec.ControlVersion > req.ControlVersion` 时清理 `ResumeInFlight` 并返回 `nil`，非覆盖场景仍 fail-closed 返回 `rErr`；传输/502 丢回复错误仍走 `reconcileSupersededResumeAfterError` 并返回 `rErr`，完全保绿 `TestRound2ResumeLostReplyAfterNewerPause`），`run_actor.go:8299` 仅增 2 行 `case` 路由。
  3. **`Server` `handlePauseTask` 与 `isPauseReplay` 终态拦截及非手动暂停防误判（`nib/server/handlers.go:116-165, 223-231`）**：
     - 现状缺陷：`isPauseReplay` 未检查 `snap.ManualPaused`，导致 `WorkerDead`/`WaitForHuman` 触发的 `PAUSING` 被同版本旧 `Pause` 误判为重放而绕过 `409 CONTROL_VERSION_STALE`；`handlePauseTask` 也未在调用 `forwardWorkerPause` 前显式短路已终态快照；
     - 精准加固：`isPauseReplay` 增加 `if !snap.ManualPaused { return false }`；`handlePauseTask` 在 `snap != nil && snap.Status.IsTerminal()` 时于 worker RPC 前直接返回 `409 CONTROL_REJECTED`（`"terminal task cannot pause"`）；同步补齐 `nib/server/pause_rework_test.go:46-55` 的 `snapshotFromState` 加上 `ManualPaused: state.Task.ManualPaused`。
  4. **`TaskActor` `Complete` 非执行态显式纵深拒止与 `completeDuplicate` 严格 `(TaskID, Generation, Attempt)` 围栏（`nib/actor/task/domain/terminal.go:19-46`）**：
     - 现状缺陷：`Complete` 第 26 行未显式拒止 `WAITING_HUMAN`/`DECISION_ANSWERED`/`QUEUED`/`CLAIMING`；更危险的是 `completeDuplicate` 第 40 行未检查 `req.Attempt == 0 || rec.Attempt != req.Attempt` 及 `req.TaskID`——若 `QUEUED` 任务被 `Cancel`（`rec.Attempt == 0`, `Status == CANCELED`, `OutcomeDigest == ""`），一条 `CompleteTaskReq{Attempt: 0, Status: CANCELED, OutcomeDigest: ""}` 会命中 `CompleteDuplicate`，触发 `nib/actor/gen/task/task_actor.gen.go:658-669` 将 `TaskCtrl.Status` 与 `TaskCtrl.TerminalStatus` 从 `"CANCELED"` 静默破坏为 `"SUCCEEDED"`！
     - 精准加固：`Complete` 显式补齐 `isWaiting`/`QUEUED`/`CLAIMING` 拒止；`completeDuplicate` 严格要求 `req.Attempt != 0 && rec.Attempt == req.Attempt` 且 `req.TaskID == "" || rec.TaskID == req.TaskID`，其余一律返回 `CompleteStale`。
  5. **`TaskActor` `deadNoticeMatches` `ProcessID` 围栏（`nib/actor/task/domain/bind.go:93-104`）**：
     - 现状缺陷：`deadNoticeMatches` 仅核对 `LeaseID`/`LeaseKey` 未核对 `ProcessID`；
     - 精准加固：当 `req.ProcessID != "" && rec.ProcessID != "" && rec.ProcessID != req.ProcessID` 时返回 `false`（忽略），对空 `ProcessID` 历史测试保持 100% 兼容。
  6. **`TaskActor` `Project` 暴露世代不匹配 + `Dispatcher` 双向权威拒止旋转与过期世代自退订（`nib/actor/task/domain/query.go:13-15` & `nib/server/dispatcher.go:184-216, 313-384`）**：
     - 现状缺陷：
       1. `domain.Project`（`query.go:13-15`）在 `req.Generation != 0 && rec.Generation != req.Generation` 时返回 `Found: false, Generation: 0`，导致真实 `TaskActor` 升代至 `g6` 后，`Dispatcher` 的 `g3` 永远只看到 `Found: false` 而在 `d.tracked` 中永久空转；
       2. `handleClaim`（`313-317`）与 `dispatchGranted`（`379-384`）在 `ClearPendingClaim` 收到 `TaskActor` 权威拒止（`Accepted: false`，非传输错误）后均未旋转 `claimSeq`，导致已死/被 `ProcessRegistry` 标 `Superseded` 的旧键长期滞留；
     - 精准加固：`domain.Project` 保持 `Found: false`（不破坏 HTTP 404 语义）同时填充 `Generation: rec.Generation`；`Dispatcher.isDispatchable` 在 `!resp.Found` **之前**检查 `resp != nil && resp.Generation != 0 && generation != 0 && resp.Generation != generation` 立刻 `d.dropTask(taskID, generation)`，且 `stepTask` 在世代不匹配时短路跳过 `maybeRecoverStuckLaunch`；抽取 `finishPendingClaimClear` 辅助函数，在 `handleClaim` 与 `dispatchGranted` 两处统一区分传输错误（保留旧键 `deferTask`）与 `errPendingClaimRejected`（`rotateClaim` 切断旧死键重放）。
- **严禁触碰的禁区**：
  - **严禁**修改 `contracts/actors/*.go`、`nib/contracts/**` 或 `verification/tla/generated/*`（本片零形式化规格变更，既有锁账 0 漂移）；
  - **严禁**改动 `WaitHuman` 的既有直接转 `WAITING_HUMAN` 语义（保护 `wait_human_bind_test.go`）或 `Cancel` 在 `AppliedControlVersion == 0` 时接受 `ControlVersion == 0` 的向后兼容行为；
  - **严禁**让 `releaseSupersededNibResume` 吞掉传输/502 错误或未经确认覆盖的 `CONTROL_VERSION_STALE`（保护 `TestRound2ResumeLostReplyAfterNewerPause`）；
  - **严禁**在 `nib/actor/task/domain` 引入任何非纯依赖（严守 `hookspurity` `HP001`–`HP005`）或在 `nib/` 引入 `sofa/internal/...`（严守 `[NIB001]`/`[NIB002]`）；
  - **严禁**新增未使用的导出符号（严守 `deadcode` 零违规）或改变 `nib` 包级依赖图（`tests/arch` 快照 0 变更）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/actor/task/domain/control.go` | 提取 `pauseAlreadyPausingOrPaused`：在精确重放分支同步保留 `PAUSING && len(PendingReleases)==0 -> PAUSED` 收敛，并补齐非重放 `PAUSING`/`PAUSED` 的 `ControlVersion` 围栏与 `AppliedControlVersion` 更新 |
| Modify | `nib/actor/task/domain/terminal.go` | `Complete` 增加 `isWaiting`/`QUEUED`/`CLAIMING` 显式拒止；`completeDuplicate` 增加严格 `req.Attempt == 0 || rec.Attempt != req.Attempt` 与 `req.TaskID` 围栏 |
| Modify | `nib/actor/task/domain/bind.go` | `deadNoticeMatches` 增加双非空 `ProcessID` 围栏校验 |
| Modify | `nib/actor/task/domain/query.go` | `Project` 在世代不匹配时保留 `Found: false` 同时返回 `Generation: rec.Generation` |
| Modify | `nib/server/dispatcher.go` | 新增 `errPendingClaimRejected` 与 `finishPendingClaimClear`（在 `handleClaim` 与 `dispatchGranted` 两处复用）；`isDispatchable` 在 `!resp.Found` 之前检测世代不匹配并 `dropTask`，`stepTask` 世代不匹配时短路跳过 `maybeRecoverStuckLaunch` |
| Modify | `nib/server/handlers.go` | `isPauseReplay` 增加 `!snap.ManualPaused` 拒判；`handlePauseTask` 在 `snap != nil && snap.Status.IsTerminal()` 时于 worker RPC 前直接返回 `409 CONTROL_REJECTED` |
| Modify | `internal/actor/run/nib_task_bridge.go`、`internal/actor/run/run_actor.go` | `nib_task_bridge.go` 新增 `isNibControlVersionStale` 与 `(*RunActor).releaseSupersededNibResume`；`run_actor.go:8299` `resumeOneNibTask` 增加 2 行 `case` 路由 |
| Modify | `nib/server/pause_rework_test.go` | `snapshotFromState`（`46–55` 行）补齐 `ManualPaused: state.Task.ManualPaused` |
| Create | `nib/actor/task/domain/stage15_fencing_audit_test.go` | 8 条四维纯域单元测试（覆盖 `Pause` 版本围栏与重放收敛、`Complete` 状态/`Attempt==0`/`TaskID` 围栏、`WorkerDead` `ProcessID` 围栏与 `Project` 世代暴露） |
| Create | `nib/server/stage15_boundary_hardening_test.go` | 6 条四维边界加固测试（覆盖 `Dispatcher` `handleClaim`+`dispatchGranted` 权威 `ClearPendingClaim` 拒止旋转、真实 `Project` 与代理双路径世代自退订、`handlePauseTask` 终态短路与非手动 `PAUSING` 防绕过） |

> **范围增补记录（QC-003 / QC-004 已批准修复范围）**：为给 `Dispatcher` 提供权威的 owner 级“严格更新任务世代”信号（同世代 `attempt`/`claimSeq` 重试不得误退订），并修复“g6 租约已释放但 `ClaimIssuances` 世代围栏仍留存时，延迟到达的 g3 首次 `ClaimSlot` 仍可获租”的缺口，本片范围增补：
> - `nib/actor/registry/types.go`：`ClaimSlotResp` 新增可选 `Superseded bool`（`json:"superseded,omitempty"`）权威判定字段；
> - `nib/actor/registry/domain/{logic,scheduler}.go`：`ownerSuperseded` 仅按严格更高世代比较（活动租约、待处理队列、含已释放的 `ClaimIssuances` 围栏），`Claim` 在首次准入/授租前及回放路径写入 `Superseded`；`supersedePendingClaims` 的队列淘汰仍保留完整 `(generation, attempt, claimSeq)` 排序；
> - `nib/server/dispatcher.go`：`handleClaim` 在 `Superseded` 判定下先完成 durable `ClearPendingClaim` 再退订过期世代跟踪，传输错误保留原键重试；
> - 新增回归：`nib/actor/registry/domain/stage15_generation_supersession_test.go`、`nib/actor/gen/registry/stage15_registry_ctrl_test.go` 与 `nib/server/stage15_boundary_hardening_test.go` 覆盖真实生成 Registry Actor + Dispatcher 在 g6 获租并释放后拒绝 g3 首次准入并退订。
> - 不涉及任何形式化契约或 `*.gen.go` / TLA 生成物修改。
>
> **范围增补记录（QC-005 / QC-006 已批准修复范围）**：为补齐 owner 级超域隔离与取消-完成竞态防护，本片范围进一步增补：
> - `nib/actor/registry/types.go` 与 `nib/actor/registry/domain/{logic,scheduler}.go`：`SlotLease`、`ClaimSlotReq/Resp`、`PendingClaim`、`DrainReservation`、`ClaimIssuanceFence` 新增可选 `OwnerNamespace` / `OwnerKind`；owner scope 全量比较 `(Namespace, Kind, ID, SubID)`，保留空 namespace/kind 的旧 `OwnerScopeKey` 兼容格式；
> - `nib/actor/gen/registry/logic.go`：控制投影 `OwnerScopeKeyFor` / `OwnerGenerationSnapshotFor` 与 `locateReleaseOwner` 使用完整 owner scope；
> - `nib/server/dispatcher.go`：`buildClaimRequest` 透传 `spec.Owner.Namespace/Kind`，`handleClaim` 仅在响应完整 owner 身份与本任务 Claim 请求一致时执行 `Superseded` 退订；
> - `nib/actor/task/domain/{state,control,terminal}.go`：`TaskRecord` 新增可选持久化标记 `terminal_from_cancel`，`Cancel` 写入的终态收据不被迟到 worker 完成误判为 `CompleteDuplicate` 而重写 `TaskCtrl`；
> - 新增回归：`TestRegistryDomain_ReleasedFenceDoesNotSupersedeSiblingOwnerScope`、`TestRegistryCtrl_ReleasedFenceDoesNotSupersedeSiblingOwnerScope`、`TestClaimVerdictMatchesOwnerFullIdentity`、`TestStage15Server_DispatcherMismatchedSupersededVerdictDoesNotRetireTask`、`TestCanceledActiveAttemptLateCompletionDoesNotRewriteTaskControl`、`TestCompletedTaskDuplicateWorkerCompletionRemainsIdempotent` 与 `TestStage15Domain_StaleAttemptZeroAttemptAndWrongTaskIDCompleteNotDuplicate/canceled_active_attempt_late_completion_not_duplicate`。

---

## 3. 保姆级实施步骤与精确契约

### 步骤 3.1：`nib/actor/task/domain/control.go` 加固 `Pause`

将 `control.go:196-211` 抽取为 `pauseAlreadyPausingOrPaused`（保 `Pause` 函数 `< 35` 行、圈复杂度 `< 12`）：

```go
func pauseAlreadyPausingOrPaused(
	rec *TaskRecord,
	st *State,
	req *tasktypes.PauseTaskReq,
	now time.Time,
) (PauseVerdict, *tasktypes.PauseTaskResp) {
	if rec.ManualPaused && req.ControlVersion == rec.AppliedControlVersion {
		if rec.Status == model.TaskStatusPausing && len(st.PendingReleases) == 0 {
			rec.Status = model.TaskStatusPaused
			rec.UpdatedAt = now.UTC()
		}
		return PausePaused, &tasktypes.PauseTaskResp{Accepted: true, Status: rec.Status}
	}
	if req.ControlVersion <= rec.AppliedControlVersion {
		return PauseRejected, &tasktypes.PauseTaskResp{
			Status: rec.Status,
			Reason: "control_version must strictly increase",
		}
	}
	rec.AppliedControlVersion = req.ControlVersion
	rec.RequeueAfterRelease = false
	rec.WaitForHumanAfterRelease = false
	rec.ManualPaused = true
	rec.UpdatedAt = now.UTC()
	if rec.Status == model.TaskStatusPausing && len(st.PendingReleases) == 0 {
		rec.Status = model.TaskStatusPaused
	}
	return PausePaused, &tasktypes.PauseTaskResp{Accepted: true, Status: rec.Status}
}
```
在 `Pause` 中替换原 `PAUSING` 与 `PAUSED` 两段：
```go
	if rec.Status == model.TaskStatusPausing || rec.Status == model.TaskStatusPaused {
		return pauseAlreadyPausingOrPaused(rec, st, req, now)
	}
```

### 步骤 3.2：`nib/actor/task/domain/{terminal,bind,query}.go` 纵深围栏

1. `nib/actor/task/domain/terminal.go:26`：
   ```go
   if st.Task.Status.IsTerminal() || st.Task.Status == model.TaskStatusPausing ||
       st.Task.Status == model.TaskStatusPaused || isWaiting(st.Task.Status) ||
       st.Task.Status == model.TaskStatusQueued || st.Task.Status == model.TaskStatusClaiming {
       return CompleteRejected, &tasktypes.CompleteTaskResp{Reason: "task cannot settle from its current status"}, nil
   }
   ```
2. `nib/actor/task/domain/terminal.go:40`（彻底堵死 `Attempt == 0` 破坏 `TaskCtrl.TerminalStatus` 漏洞与跨 TaskID 误命中）：
   ```go
   if (req.TaskID != "" && rec.TaskID != req.TaskID) ||
       rec.Generation != req.Generation ||
       req.Attempt == 0 || rec.Attempt != req.Attempt ||
       receipt.Status != req.Status || receipt.OutcomeDigest != req.OutcomeDigest {
       return CompleteStale, &tasktypes.CompleteTaskResp{Reason: "terminal receipt belongs to a different settlement"}
   }
   ```
3. `nib/actor/task/domain/bind.go:93-104`（`deadNoticeMatches`）：
   ```go
   if req.ProcessID != "" && rec.ProcessID != "" && rec.ProcessID != req.ProcessID {
       return false
   }
   ```
4. `nib/actor/task/domain/query.go:13-15`（保留 `Found: false` 404 语义，同时向 `Dispatcher` 暴露真实 `Generation`）：
   ```go
   if req.Generation != 0 && rec.Generation != req.Generation {
       return &tasktypes.GetTaskResp{Found: false, Generation: rec.Generation, Reason: "NOT_FOUND"}
   }
   ```

### 步骤 3.3：`nib/server/{dispatcher,handlers}.go` 与 `internal/actor/run/{nib_task_bridge,run_actor}.go`

1. `nib/server/dispatcher.go`：
   - 定义 `errPendingClaimRejected = errors.New("nib server: dispatcher ClearPendingClaim rejected")`；
   - `clearPendingClaim`（`332–347` 行）：`resp == nil || !resp.Accepted` 时返回 `fmt.Errorf("%w: %s", errPendingClaimRejected, reason)`（传输错误不包裹 `errPendingClaimRejected`）；
   - 新增辅助函数 `finishPendingClaimClear(ctx context.Context, snap trackedTask, leaseKey string) error`，并在 `handleClaim`（`313–317`）与 `dispatchGranted`（`379–384`）两处复用：
     ```go
     func (d *Dispatcher) finishPendingClaimClear(ctx context.Context, snap trackedTask, leaseKey string) error {
         if err := d.clearPendingClaim(ctx, snap, leaseKey); err != nil {
             if errors.Is(err, errPendingClaimRejected) {
                 d.rotateClaim(snap.taskID, d.interval())
                 return err
             }
             d.deferTask(snap.taskID, d.interval())
             return err
         }
         d.rotateClaim(snap.taskID, d.interval())
         return nil
     }
     ```
     （`dispatchGranted` 中若 `finishPendingClaimClear` 返回 `clearErr != nil`，仍返回 `errors.Join(describeBindFailure(nil, bindResp), clearErr)`，零改动既有错误文本契约！）
   - `isDispatchable`（`203–216` 行）：把世代不匹配检查置于 `!resp.Found` **之前**：
     ```go
     if resp != nil && resp.Generation != 0 && generation != 0 && resp.Generation != generation {
         d.dropTask(taskID, generation)
         return false
     }
     if resp == nil || !resp.Found {
         d.deferTask(taskID, d.interval())
         return false
     }
     ```
   - `stepTask`（`184–186` 行）：在 `!d.isDispatchable(...)` 分支若 `taskResp != nil && taskResp.Generation != 0 && snap.generation != 0 && taskResp.Generation != snap.generation` 则直接 `return nil`，跳过 `maybeRecoverStuckLaunch`（杜绝并发 `TrackTask` 新世代竞态）。
2. `nib/server/handlers.go` & `pause_rework_test.go`：
   - `isPauseReplay`（`223–231` 行）：增加 `if !snap.ManualPaused { return false }`；
   - `handlePauseTask`（`128–138` 行）：在 `snap.Status == clientTaskStatusDecisionAnswered` 之后紧接增加：
     ```go
     if snap != nil && snap.Status.IsTerminal() {
         writeAPIError(w, http.StatusConflict, "CONTROL_REJECTED", "terminal task cannot pause")
         return
     }
     ```
   - `nib/server/pause_rework_test.go:46-55` `snapshotFromState` 补齐 `ManualPaused: state.Task.ManualPaused`。
3. `internal/actor/run/nib_task_bridge.go` & `internal/actor/run/run_actor.go`：
   - 在 `nib_task_bridge.go`（紧接 `isNibResumeNotResumable`）新增：
     ```go
     // isNibControlVersionStale reports nib's authoritative 409 rejection when a
     // newer control action (such as a manual pause) already advanced the task's
     // ControlVersion past an in-flight ResumeTask request.
     func isNibControlVersionStale(err error) bool {
         var apiErr *nibclient.APIError
         return errors.As(err, &apiErr) && apiErr.Code == "CONTROL_VERSION_STALE"
     }

     func (a *RunActor) releaseSupersededNibResume(ctx context.Context, canon string, req NibResumeRequest, rErr error) error {
         a.mu.Lock()
         defer a.mu.Unlock()
         cur, ok, lErr := a.loadStateLocked(ctx)
         if lErr != nil || !ok {
             return lErr
         }
         rec := cur.Nodes[canon]
         if rec == nil || rec.TaskID != req.TaskID || nibNodeGeneration(rec) != req.Generation {
             return nil
         }
         if !cur.ManualPaused && rec.ControlVersion <= req.ControlVersion {
             return rErr
         }
         if !rec.ResumeInFlight {
             return nil
         }
         rec.ResumeInFlight = false
         return a.saveStateLocked(ctx, cur)
     }
     ```
   - 在 `internal/actor/run/run_actor.go:8299`（`resumeOneNibTask` `switch` 中紧接 `case isNibTaskNotFound(rErr) || isNibResumeNotResumable(rErr):` 之后）新增 2 行：
     ```go
     case isNibControlVersionStale(rErr):
         return a.releaseSupersededNibResume(ctx, target.canon, target.req, rErr)
     ```

---

## 4. 绵密四维测试用例设计（全部 14 条必写：8 条域单测 + 6 条边界测试）

### Part I：`nib/actor/task/domain/stage15_fencing_audit_test.go`（8 条）

#### A. 主流程（Happy Path）
1. **`TestStage15Domain_PauseOverridesWorkerDeadPausingAndReplayConverges`**：`WorkerDead` 置 `PAUSING`（`RequeueAfterRelease=true`, `ManualPaused=false`, `AppliedControlVersion=1`），随后发 `Pause(ControlVersion=2)` -> 返回 `PausePaused`、`AppliedControlVersion == 2`、`RequeueAfterRelease == false`、`ManualPaused == true`；随后当 `PendingReleases` 清空后发同版本 `Pause(ControlVersion=2)` 幂等收敛至 `PAUSED`（验证与 `TaskCtrl` 同步！）。
2. **`TestStage15Domain_WorkerDeadMatchesExactProcessIDAndProjectReportsMismatchGen`**：`BindLease` 绑定 `ProcessID="proc-1"` 后，`WorkerDead(LeaseID, LeaseKey, ProcessID="proc-1")` 返回 `WorkerDeadRequeued`；同时验证 `Project(st, GetTaskReq{TaskID, Generation: 3})` 在 `rec.Generation == 6` 时返回 `Found: false, Generation: 6`。

#### B. 典型错误流程（Typical Error Flows）
3. **`TestStage15Domain_StalePauseRejectedDuringWorkerDeadAndWaitForHumanPausing`**：表驱动覆盖 `WorkerDead` 与 `WaitForHuman` 触发的 `PAUSING`（`AppliedControlVersion=3`, `ManualPaused=false`），发 `ControlVersion=2` 与 `3` 均返回 `PauseRejected`，且 `RequeueAfterRelease`/`WaitForHumanAfterRelease`/`AppliedControlVersion` 纹丝不动。
4. **`TestStage15Domain_StalePauseRejectedWhileAlreadyPaused`**：手动暂停（`ControlVersion=4`）至 `PAUSED` 后，`ControlVersion=3` 返回 `PauseRejected`；`ControlVersion=4` 返回 `PausePaused`（幂等）；`ControlVersion=5` 返回 `PausePaused` 且 `AppliedControlVersion` 推进到 `5`。
5. **`TestStage15Domain_CompleteRejectedFromWaitingOrQueuedStates`**：表驱动覆盖 `WAITING_HUMAN`、`DECISION_ANSWERED`、`QUEUED`、`CLAIMING` 状态，调用 `Complete` 全部被拒（`Accepted: false`），绝不写 `TerminalReceipt` 或 `PendingReleases`。

#### C. 对抗性边缘情况（Adversarial Edge Cases）
6. **`TestStage15Domain_StaleAttemptZeroAttemptAndWrongTaskIDCompleteNotDuplicate`**：覆盖 3 个子用例——(a) `Attempt=2` 完成后，旧 `Attempt=1` 携带相同 `Status`/`OutcomeDigest` 必返回 `CompleteStale`；(b) `QUEUED` 被 `Cancel`（`rec.Attempt=0, Status=CANCELED, OutcomeDigest=""`）后，`CompleteTaskReq{Attempt: 0, Status: CANCELED, OutcomeDigest: ""}` 必返回 `CompleteStale`（杜绝破坏 `TaskCtrl.TerminalStatus`！）；(c) 错误 `req.TaskID` 必返回 `CompleteStale`。
7. **`TestStage15Domain_StaleStartExecutionCheckpointWaitForHumanZeroSideEffects`**：任务推进至 `Attempt=2`（`RUNNING`）后，连发旧 `Attempt=1` 的 `StartExecution`、`Checkpoint`、`WaitForHuman`、`Complete`，断言全部被拒且零状态副作用。

#### D. 安全与隔离场景（Security & Isolation）
8. **`TestStage15Domain_ForgedProcessIDWorkerDeadIgnored`**：`BindLease` 绑定 `ProcessID="proc-real"` 后，伪造或陈旧 `WorkerDeadReq{LeaseID: active, LeaseKey: active, ProcessID: "proc-forged"}` 必须返回 `WorkerDeadIgnored`，`Status` 与 `PendingReleases` 零变更。

### Part II：`nib/server/stage15_boundary_hardening_test.go`（6 条）

#### A. 主流程（Happy Path）
9. **`TestStage15Server_GracefulPauseRejectsStaleVersionDuringNonManualPausing`**：`TaskActor` 处于 `WorkerDead` 触发的 `PAUSING`（`ManualPaused=false`, `ControlVersion=2`），HTTP `POST /api/v1/tasks/{id}/pause` 携带 `ControlVersion=2` -> 返回 `409 CONTROL_VERSION_STALE`，零 worker RPC 调用且不篡改 `RequeueAfterRelease`。

#### B. 典型错误流程（Typical Error Flows）
10. **`TestStage15Server_HandlePauseTaskShortCircuitsTerminalBeforeWorkerRPC`**：任务已处于 `SUCCEEDED`/`CANCELED` 终态，HTTP `POST /api/v1/tasks/{id}/pause` 立刻返回 `409 CONTROL_REJECTED`，`workers.pauses` 与 `tasks.pauses` 均为 `0`。
11. **`TestStage15Server_DispatcherRejectedClearRotatesKeyOnClaimAndBindPaths`**：包含 2 个子用例——(a) `handleClaim` 收到 `ClaimSlot` `Superseded` 权威拒止且 `ClearPendingClaim` 返回 `Accepted: false`；(b) `dispatchGranted` 收到 `BindLease` 拒止、成功 `ReleaseSlot` 后 `ClearPendingClaim` 返回 `Accepted: false`；均断言旋转本地 `claimSeq`，下一 tick 不再重放旧 `c1` 死键！

#### C. 对抗性边缘情况（Adversarial Edge Cases）
12. **`TestStage15Server_DispatcherDropsStaleGenerationOnBothRealProjectAndProxyResponses`**：覆盖 2 个子用例——(a) 真实 `domain.Project` 返回 `{Found: false, Generation: 6}`；(b) 代理返回 `{Found: true, Generation: 6}`；均断言 `Dispatcher`（跟踪 `g3`）立刻 `dropTask("t1", 3)` 且跳过 `maybeRecoverStuckLaunch`，后续 `Step` 零 `GetTask`/零 `ClaimSlot`。
13. **`TestStage15Server_DispatcherClearPendingClaimTransportErrorStillRetainsKey`**：对照回归——当 `ClearPendingClaim` 返回**网络传输错误**（而非 `Accepted: false`）时，下一 tick 仍保留原 `c1` 键直至确认清理成功。

#### D. 安全与隔离场景（Security & Isolation）
14. **`TestStage15Server_CrossGenerationAndStaleControlVersionCannotHijackActiveTask`**：并发下由错误 `Generation` 与旧 `ControlVersion` 发起 `POST /pause`、`/resume`、`/cancel`，断言全部被拒且合法高版本控制指令不受污染，`-race` 零告警。

---

## 5. 验收门禁清单（全部全绿方可提交本片）

1. `go test -race -count=1 ./nib/actor/task/... ./nib/actor/gen/task/... ./nib/server/... ./internal/actor/run/...` 全绿（含 14 条新测试以及 `TestRound2ResumeDeliveryAfterNewerPause`、`TestRound2ResumeLostReplyAfterNewerPause`、`pause_rework_test.go`、`issue137_*_test.go`、`bind_test.go`、`domain_test.go` 全量零回归！）；
2. `go run ./cmd/hookspurity ./internal/actor/... ./nib/...` 全绿（`nib/actor/task/domain` 零 `HP001`–`HP005` 违规）；
3. `go run ./cmd/nibboundary ./nib/...` 全绿；
4. `go test -count=1 ./tests/arch/...` 全绿（依赖快照零漂移）；
5. `./scripts/verify-tla.ps1`（默认 `--check-lock`，**不加 `-Force`**；锁账 0 漂移）全绿；
6. `go run ./scripts/check-go-quality.go` 全绿（`funlen <= 80`、`gocognit <= 30`、`deadcode` 零违规）。
