# 分片 290a：`TaskStatusWaitingDeps`、`TaskSpec.DependsOn` 与 `TaskActor` 依赖门控转换及 TLA+ 证明

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§4.1–§4.2）与前置分片 [289a-task-actor-readiness-and-worker-loss-tla.md](./289a-task-actor-readiness-and-worker-loss-tla.md)。
> **所属阶段**：Stage 17 Track C（批量提交与依赖门控第 1 片：仅扩展 `nib/model` 与 `TaskActor` `WAITING_DEPS` 状态机及 TLA+ 证明，不引入 `DependencyGateActor` 或 HTTP 路由）
> **前置依赖**：`289a`。
> **工作量预算**：`C=2, B=2 (nib/model 依赖契约 + TaskActor 规约与双生成), L=3 (实测存量非测试代码: task.go(396) + types.go(467) + domain 5 文件(881) + task_spec.go(748) + gen/task/{logic,actor}.go(1,235) = 3,727 LOC), S=2 (零租约拒绝矩阵、E-Stop Pause 零污染与 DependencyFailed 幂等回放/Outbox 回滚), G=2 (sofa-spec-gen 双生成 + scripts/verify-tla.sh --update-lock 与负控测试) => SWU=11`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **在 `nib/model/task.go` 冻结 `WAITING_DEPS` 状态、依赖声明类型与强校验**：
     - 冻结状态集新增 1 个前置零租约非终态：**`TaskStatusWaitingDeps TaskStatus = "WAITING_DEPS"`**，并**同步将其纳入 `func (s TaskStatus) Valid() bool`（`task.go:380-388`）**（`IsTerminal() == false`）；
     - 新增常量 `TerminationReasonDependencyFailed = "DEPENDENCY_FAILED"` 及依赖类型：
       ```go
       type TaskDependencyCondition string
       const (
           DepOnSucceeded TaskDependencyCondition = "on_succeeded"
           DepOnReady     TaskDependencyCondition = "on_ready"
           DepOnCompleted TaskDependencyCondition = "on_completed"
       )

       type UpstreamFailurePolicy string
       const (
           UpstreamFailCancel UpstreamFailurePolicy = "cancel" // 空值默认
           UpstreamFailFail   UpstreamFailurePolicy = "fail"
       )

       type TaskDependency struct {
           TaskID         string                  `json:"task_id"`
           Condition      TaskDependencyCondition `json:"condition"`
           OnUpstreamFail UpstreamFailurePolicy   `json:"on_upstream_fail,omitempty"`
       }
       ```
     - `TaskSpec` 新增 `DependsOn []TaskDependency \`json:"depends_on,omitempty"\``；在 `TaskSpec.Validate()` 中校验：单任务 `len(DependsOn) <= 64`、每项 `TaskID` 非空且不含前后空白（`strings.TrimSpace(dep.TaskID) != dep.TaskID`）、不等于自身 `t.TaskID`、无重复 `TaskID`、`Condition ∈ {on_succeeded, on_ready, on_completed}`、`OnUpstreamFail ∈ {"", cancel, fail}`（空值由 `EffectiveOnUpstreamFail()` 归一为 `UpstreamFailCancel`）；
     - 在 `nib/actor/task/types.go` 新增 `DependenciesSatisfiedReq{TaskID string, Generation uint64, SatisfiedAt time.Time}` / `DependenciesSatisfiedResp{Accepted bool, AlreadyReleased bool, Status model.TaskStatus, Reason string}` 与 `DependencyFailedReq{TaskID string, Generation uint64, Policy model.UpstreamFailurePolicy, Reason string, FailedAt time.Time}` / `DependencyFailedResp{Accepted bool, Duplicate bool, Status model.TaskStatus, Reason string}`。
  2. **在 `nib/actor/task/domain/` 实现 `WAITING_DEPS` 完整状态迁移表、幂等回放与零污染拒绝矩阵**：
     - **`Submit`（`submit.go`、`state.go`）**：
       - `cloneSpec`（`state.go`）深拷贝 `DependsOn` 切片；`newRecord`（`submit.go`）写入 `Spec: cloneSpec(spec)` 杜绝外部切片别名，并在 `len(spec.DependsOn) > 0` 时将初始状态设为 **`model.TaskStatusWaitingDeps`**（零租约），否则仍为 `model.TaskStatusQueued`；
     - **新建 `nib/actor/task/domain/deps.go`（遵守 `hookspurity` `[HP001]`–`[HP005]`）**：
       - `DependenciesSatisfied(st *State, req *tasktypes.DependenciesSatisfiedReq, now time.Time) (DepsSatisfiedVerdict, *tasktypes.DependenciesSatisfiedResp)`：
         - 校验 `st.Task != nil && rec.TaskID == req.TaskID && rec.Generation == req.Generation`；
         - 若 `rec.Status == model.TaskStatusWaitingDeps` → 置 `rec.Status = model.TaskStatusQueued`、`rec.UpdatedAt = now.UTC()`，返回 `DepsSatisfiedReleased`（`{Accepted: true, Status: QUEUED}`）；
         - 若已非 `WAITING_DEPS`（如重复投递到达 `QUEUED`/`RUNNING`/终态）→ 幂等返回 `DepsSatisfiedAlreadyPast`（`{Accepted: true, AlreadyReleased: true, Status: rec.Status}`），绝不回退或覆写已有状态；
       - `DependencyFailed(st *State, req *tasktypes.DependencyFailedReq, now time.Time) (DepsFailedVerdict, *tasktypes.DependencyFailedResp, error)`：
         - 校验 `TaskID`/`Generation` 与 `Policy ∈ {"", cancel, fail}`（空值默认 `cancel`）；
         - **至少一次（at-least-once）回放幂等性**：若 `rec.Status.IsTerminal() && st.Terminal != nil && st.Terminal.TerminationReason == model.TerminationReasonDependencyFailed`，零变更幂等返回 `(DepsFailedDuplicate, {Accepted: true, Duplicate: true, Status: rec.Status}, nil)`（绝不再发第二条 Outbox 事件）；
         - 若为任意非 `WAITING_DEPS` 活跃态（`QUEUED`/`RUNNING`/`PAUSED`/`WAITING_HUMAN` 等）或非依赖终态（如经 `DepOnReady` 放行后已 `SUCCEEDED`）→ 严禁回退或取消，返回 `(DepsFailedRejected, {Accepted: false, Status: rec.Status}, nil)`；
         - 当 `rec.Status == model.TaskStatusWaitingDeps` 时：计算 `finishedAt := req.FailedAt`（零值回落 `now`）与 `errMsg := strings.TrimSpace(req.Reason)`（空时默认 `"upstream dependency failed"`），**将 `model.TerminationReasonDependencyFailed` 直接传入 `289a` 扩展后的 `finalizeTerminal` 签名（确保 `TerminalEvent` 序列化前即含 `termination_reason`！）**：
           - `Policy == UpstreamFailCancel`：`finalizeTerminal(..., model.TaskStatusCanceled, ..., model.TerminationReasonDependencyFailed, ...)` 并置 `rec.TerminalFromCancel = true`，返回 `DepsFailedCanceled`；
           - `Policy == UpstreamFailFail`：`finalizeTerminal(..., model.TaskStatusFailed, ..., model.TerminationReasonDependencyFailed, ...)`，返回 `DepsFailedFailed`；
           - 若 Outbox 满返 `ErrOutboxBackpressure` 原子回滚事务；
     - **零遗漏既有动作拒绝矩阵与 E-Stop 零污染（`control.go`、`checkpoint.go`）**：
       - **`Pause`（`control.go:190-200`）**：**必须将 `if rec.Status == model.TaskStatusWaitingDeps { return PauseRejected, ... }` 置于 `L195`（`rec.EstopGeneration = req.EstopGeneration`）之前！**否则 E-Stop `Pause` 会在返回 `PauseRejected` 前永久污染 `rec.EstopGeneration > 0`（导致后续放行后所有 `Checkpoint`/`Complete`/`ReportReadiness` 误判 `Stale`）；
       - **`Cancel`（`control.go`）**：允许 `WAITING_DEPS -> CANCELED`（零租约释放，调用 `finalizeTerminal` + `TerminalFromCancel = true`）；
       - **`isWaiting`（`checkpoint.go:65-67`）**：纳入 `model.TaskStatusWaitingDeps`，使 `Checkpoint`、`Complete`、`WaitForHuman` 均原生拒绝 `WAITING_DEPS`；同时 `Resume`/`WaitHuman`/`SubmitDecision`/`BindLease`/`RecordPendingClaim`/`StartExecution`/`ReportReadiness` 全部严格拒绝 `WAITING_DEPS`。
  3. **更新 `contracts/actors/task_spec.go`、`nib/actor/gen/task/` 与零状态增量 `DepsPending` TLA+ 证明及负控测试**：
     - `contracts/actors/task_spec.go`：
       - `TaskCtrl.Status` 枚举新增 `WAITING_DEPS`，并新增 **1-bit 见证位 `DepsPending bool`**（仅在 `SubmitAcceptedWaitingDeps`/`SubmitAcceptedWaitingDepsNoRequeue` 置 `true`；仅在 `OnDependenciesSatisfied`、`OnDependencyFailed`、`OnCancelTask`、`SubmitAccepted`、`SubmitAcceptedNoRequeue` 置 `false`；因合法态下恒满足 `DepsPending <=> Status == "WAITING_DEPS"`，**增加 0 个额外可达状态**，同时让每条负控违例 100% 可检）；
       - **`OnSubmitTask` 完整状态重置**：`SubmitAcceptedWaitingDeps` 与 `SubmitAcceptedWaitingDepsNoRequeue` 必须镜像 `SubmitAccepted` 重置 `TaskCtrl` 全量字段（`Attempt=0`、`LeaseHeld=false`、`ClaimPending=false`、`CheckpointSeq=0`、`ControlVersion=0`、`DecisionID="none"`、`DecisionPresent=false`、`DecisionAnswered=false`、`TerminalStatus="none"`、`TerminalAcked=false`、`ArtifactPinned=false`、`RequeueAfterRelease=false`、`WaitForHumanAfterRelease=false`、`Ready=false`、`AttemptStarted=false`、`SetDel(PendingReleases, "l1"/"l2")`），并置 `Status="WAITING_DEPS"`、`DepsPending=true`；
       - **补齐所有负向黑名单守卫（堵死 TLC 非法逃逸路径）**：在 `OnPauseTask`（`L492-511` `PauseAccepted`）、`OnWaitHuman`（`L459-479` `WaitHumanAccepted`）、`OnCompleteTask`（`L368-387` `CompleteAccepted` 加 `ctrl.Status != "WAITING_DEPS"`；`CompleteDuplicate` 加 `ctrl.TerminalStatus != "none"`）、`OnCheckpoint`（`L258`）与 `OnWaitForHuman`（`L440`）中全部显式加入 `ctrl.Status != "WAITING_DEPS"`；
       - 新增两个 `//sofa:rpc` 方法：`OnDependenciesSatisfied`（`method=DependenciesSatisfied`，仅 `ctrl.Status == "WAITING_DEPS" && ctrl.TerminalStatus == "none"` 转 `QUEUED` 并置 `ctrl.DepsPending = false`）与 `OnDependencyFailed`（`method=DependencyFailed`，支持 `DepsFailedCanceled`/`DepsFailedFailed`/`DepsFailedDuplicate`/`DepsFailedRejected`；仅 `WAITING_DEPS` 转终态并置 `ArtifactPinned = true`、`DepsPending = false`）；
       - **精确安全不变量（使用 `actorspec.SetLen`，严禁 `len()`）**：
         - 扩展 `Inv_WaitingZeroLease` 覆盖 `ctrl.Status == "WAITING_DEPS"`：`!ctrl.LeaseHeld && !ctrl.ClaimPending && actorspec.SetLen(ctrl.PendingReleases) == 0`；
         - 新增 `Inv_WaitingDepsClean(ctrl *TaskCtrl) bool`：`ctrl.DepsPending == (ctrl.Status == "WAITING_DEPS") && actorspec.Implies(ctrl.DepsPending, !ctrl.LeaseHeld && !ctrl.ClaimPending && !ctrl.Ready && !ctrl.AttemptStarted && ctrl.Attempt == 0 && ctrl.CheckpointSeq == 0 && ctrl.TerminalStatus == "none" && actorspec.SetLen(ctrl.PendingReleases) == 0)`；
     - 同步更新 `nib/actor/gen/task/{logic.go, actor.go}`：`SubmitTask` 映射 `SubmitAcceptedWaitingDeps*`、`DependenciesSatisfied`/`DependencyFailed` 委托、`normalizeTaskEnvelopeOnLoad` 与 `VerifyDomainParity` 同步校验 `ctrl.DepsPending == (rec.Status == model.TaskStatusWaitingDeps)`；运行 `sofa-spec-gen` 重新生成 `domain_iface.gen.go`/`task_actor.gen.go`；
     - 新增 `//go:build formal` 负控测试 `nib/specgen/task_waiting_deps_formal_test.go`（`TestFormalTaskWaitingDepsNegativeControls`：验证破坏 `OnBindLease`/`OnPauseTask` 守卫让 `WAITING_DEPS` 非法跳转会因 `DepsPending == true` 立刻触发 `Inv_WaitingDepsClean` 违例，以及 `OnDependencyFailed` 漏设 `ArtifactPinned` 触发 `Inv_PinnedUntilAck` 违例），运行 `SOFA_TLC_MAX_HEAP=1536m SOFA_TLC_WORKERS=2 GOMEMLIMIT=3GiB bash ./scripts/verify-tla.sh --update-lock` 刷新 `proofs.lock.json`（确认 `Task <= 50,000`）。
- **严禁触碰的禁区**：
  - 严禁在本片实现 `DependencyGateActor`（留待紧邻分片 `290b`）或 `POST /api/v1/tasks:batch` / `Dispatcher` 改动（留待 `290c`）；
  - 严禁在 `domain.Pause` 的 `WAITING_DEPS` 拒绝分支前修改 `EstopGeneration`，严禁向 `finalizeTerminal` 漏传 `TerminationReasonDependencyFailed`；
  - 严禁手改 `*.gen.go` 或在 `nib/actor/task/domain/` 引入违反 `hookspurity` 的代码。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/model/task.go` | 新增 `TaskStatusWaitingDeps`（含更新 `TaskStatus.Valid()`）、`TaskDependency*`/`UpstreamFailurePolicy`、`TerminationReasonDependencyFailed` 与 `DependsOn` 校验 |
| Modify | `nib/actor/task/types.go` | 新增 `DependenciesSatisfiedReq/Resp` 与 `DependencyFailedReq/Resp`（含 `Duplicate`） |
| Modify | `nib/actor/task/domain/verdicts.go` | 新增 `DepsSatisfiedVerdict` 与 `DepsFailedVerdict`（含 `DepsFailedDuplicate`） |
| Modify | `nib/actor/task/domain/state.go` | `cloneSpec` 深拷贝 `DependsOn` 切片 |
| Modify | `nib/actor/task/domain/submit.go` | `newRecord` 使用 `cloneSpec(spec)` 并在 `len(spec.DependsOn) > 0` 时置初始态 `TaskStatusWaitingDeps` |
| Create | `nib/actor/task/domain/deps.go` | 实现 `DependenciesSatisfied`（幂等放行）与 `DependencyFailed`（`DepsFailedDuplicate` 幂等回放、透传 `TerminationReason` 至 `finalizeTerminal`、离场后拒绝） |
| Modify | `nib/actor/task/domain/control.go` | `Pause` 在 `L195` 修改 `EstopGeneration` 前拒绝 `WAITING_DEPS`；支持 `Cancel` 从 `WAITING_DEPS -> CANCELED` |
| Modify | `nib/actor/task/domain/checkpoint.go` | `L65-67` `isWaiting` 纳入 `TaskStatusWaitingDeps`（覆盖 `Checkpoint`/`Complete`/`WaitForHuman` 纵深防御） |
| Create | `nib/actor/task/domain/deps_test.go` | 覆盖 `WAITING_DEPS` 全状态迁移表、全部拒绝动作、E-Stop `Pause` 零污染、`DependencyFailed` 幂等回放与 Outbox 回滚测试 |
| Modify | `contracts/actors/task_spec.go` | 新增 `WAITING_DEPS`、`DepsPending`、`SubmitAcceptedWaitingDeps*` 全重置、补齐黑名单守卫、`OnDependenciesSatisfied`/`OnDependencyFailed` 与 `Inv_WaitingDepsClean` |
| Modify | `nib/actor/gen/task/logic.go` | 对接 `SubmitAcceptedWaitingDeps*`、`DependenciesSatisfied`/`DependencyFailed` 与 `VerifyDomainParity`（含 `DepsPending`） |
| Modify | `nib/actor/gen/task/actor.go` | `normalizeTaskEnvelopeOnLoad` 同步 `ctrl.DepsPending` 与 `WAITING_DEPS` 零租约一致性 |
| Modify | `nib/actor/gen/task/domain_iface.gen.go` | 由 `sofa-spec-gen` 重新生成（严禁手改） |
| Modify | `nib/actor/gen/task/task_actor.gen.go` | 由 `sofa-spec-gen` 重新生成（严禁手改） |
| Modify | `nib/actor/gen/task/task_actor_test.go` | 新增 `WAITING_DEPS` 放行、失败终结（pin/outbox/`TerminationReason`）与 `Cancel` 集成单测 |
| Create | `nib/specgen/task_waiting_deps_formal_test.go` | `//go:build formal` `TestFormalTaskWaitingDepsNegativeControls` TLC 负控测试 |
| Modify | `verification/tla/generated/proofs.lock.json` | 由 `scripts/verify-tla.sh --update-lock` 同步刷新 `Task` 及关联集群证明锁 |

---

## 3. 实施要点与验收门禁

1. **零租约、零污染与 TLA+ 可证性铁律**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30` 且通过 `hookspurity`；`domain.Pause` 必须在 `EstopGeneration` 赋值前拒绝 `WAITING_DEPS`；`finalizeTerminal` 必须在构造 `TerminalEvent` 前写入 `TerminationReasonDependencyFailed`；`TaskCtrl.DepsPending` 与全量负向黑名单守卫必须完整就位以保证负控测试 100% 触发违例；`Task` TLC 状态数严格 `<= 50,000`。
2. **验收命令**：
   - `go test -race ./nib/model/... ./nib/actor/task/... ./nib/actor/gen/task/...`
   - `go run ./cmd/hookspurity ./nib/actor/task/domain/...`
   - `SOFA_TLC_MAX_HEAP=1536m SOFA_TLC_WORKERS=2 GOMEMLIMIT=3GiB bash ./scripts/verify-tla.sh --ci`
   - `go test -tags=formal -run TestFormalTaskWaitingDepsNegativeControls ./nib/specgen/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
