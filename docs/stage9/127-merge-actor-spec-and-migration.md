# 分片 127：里程碑 M1 —— `MergeActor` 规格建模、纯领域拆分与生产替换验证闭环

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [model-driven-actor-codegen-design.md](./model-driven-actor-codegen-design.md) §1.1、§3、§4、§5。
> **前置依赖**：`122`（`hookspurity`）、`125`（Go 生成器）、`126`（TLA+ 生成器与容器化 TLC 执行器）。

---

## 1. 目标与严格兼容红线

本分片完成阶段九首个真实生产 Actor —— **`MergeActor`（`internal/actor/merge`）** 的双端代码生成替换与 TLC 安全/活性验证：

1. **对外 API 与接线 100% 零破坏（NON-NEGOTIABLE）**：
   - `internal/cli/server_cmd.go`、`internal/actor/run/*`、`internal/worker/*` 与 `internal/server/handlers.go` **一行不许改**（仅 `internal/server/server_integration_test.go` 第 1383 行失败诊断日志键名可同步更新为 `actorrt.KeyActorEnvelope`）；
   - `package merge` 必须完整保留现有全部导出符号与指针签名：
     - 常量/函数：`ActorType = "MergeActor"`、`EffectiveTargetBranch`、`MergeActorID`、`ClassifyMergeAck`、`DefaultSlotRetryInterval`、`DefaultSlotRetryReminderName`、`DefaultAckRetryReminderName`、`DefaultClaimReleaseRetryReminderName`；
     - 构造与配置：`type Options struct`、`func NewMergeActor(opts Options) *MergeActor`；
     - Actor 公开方法（注意精确方法名与指针签名）：`Type()`、`SetStateManager(...)`、`EnqueueCandidate(ctx, *EnqueueCandidateReq) (*EnqueueCandidateResp, error)`、`ReportCandidateResult(ctx, *daemon.MergeOutcomeReport) (*ReportCandidateResultResp, error)`、`CancelByRun(ctx, *CancelByRunReq) (*CancelByRunResp, error)`、**`OnWorkerDead(ctx, *registry.WorkerDeadNotification) (*OnWorkerDeadResp, error)`**（通过 `//sofa:rpc method=OnWorkerDead` 精确保留 `"OnWorkerDead"` 名称！）、`TryDispatch(ctx, *TryDispatchReq) (*TryDispatchResp, error)`（重入合并恒返回 `&TryDispatchResp{Dispatched: true}, nil`）、`AckOutbox`、`GetState`、`ReminderCall`。
2. **零信任明文凭据不落盘红线**：
   - `TryDispatch` 在切点 1（`PrepareCandidate`）从 `ConfigActor` 解析出的明文 `resolvedEnv` 与 `secretKeys` **仅允许保存在 `TryDispatch` 单次栈帧局部变量（`EffectsSession`）中传给切点 3（`LaunchWorker`）**，严禁写入 `MergeDomain` 持久化落盘，也严禁缓存在 `MergeActor` 结构体字段中！
3. **对齐存量 Outbox 重试与同世代 `LatestTargetSHA` 刷新契约**：
   - 配置 `actorrt.Config{AckReminderName: DefaultAckRetryReminderName}`（即 `"merge-ack-retry"`）；
   - 配置 `TransformOutgoing` 钩子：在每次发出/重投队首 `MergeCandidateNotification` 时，当且仅当 `notice.MergeEpoch == ctrl.LatestEpoch && dom.LatestTargetSHA != ""` 且结果状态为成功时，将 `notice.Result.LatestTargetSHA` 刷为最新 `dom.LatestTargetSHA`（跨世代通知保持原 SHA 不变，严格通过 `merge_test.go:1971`！）。
4. **一刀切切换至 `actorrt.PersistedEnvelope`**：
   - 更新 `internal/actor/merge/merge_test.go` 第 1518 行附近的 `seedPersistedMergeState` / `loadPersistedMergeStateMap` 为新信封结构，不写旧键兼容代码。

---

## 2. 精确文件清单

| 操作 | 相对路径 | 包名 | 职责说明 |
| :---: | :--- | :--- | :--- |
| Create | `contracts/actors/merge_spec.go` | `actors` | `MergeActor` 时序规格（按 `ClaimKey` 追踪释放、全回退路径 `WakeSelf` 防饿死、Safety + Liveness） |
| Create | `internal/actor/merge/domain/state.go` | `domain` | `MergeDomain` 领域状态结构体（含深拷贝 `Clone() MergeDomain` 方法） |
| Create | `internal/actor/merge/domain/logic.go` | `domain` | 剥离 Dapr/网络调用后的纯合并队列领域计算（0 告警通过 `cmd/hookspurity`） |
| Generate | `internal/actor/merge/domain_iface.gen.go` | `merge` | 生成的控制态、枚举、`MergeDomainLogic` 与 `MergeEffects` 接口 |
| Generate | `internal/actor/merge/merge_actor.gen.go` | `merge` | 生成的生产 Actor 状态机与单栈帧 `SingleFlight` `TryDispatch` 实现 |
| Create | `internal/actor/merge/effects.go` | `merge` | 薄适配器：栈帧局部 `dispatchSession`（暂存明文 `resolvedEnv`）、`ClaimSlot`/`ReleaseSlot`/`ReportSuspect`/`WorkerDispatcher` 桥接、`TransformOutgoing` 与 `FallbackHandler` |
| Modify | `internal/actor/merge/actor.go`、`types.go` | `merge` | 保留 `Options`、`NewMergeActor` 与对外类型导出，移除手写状态机代码 |
| Modify | `internal/actor/merge/merge_test.go`、`internal/server/server_integration_test.go` | 测试 | 更新存档测试辅助函数与第 1383 行诊断日志键名，新增 `MemHarness` 钝化与防饿死单测 |
| Create | `internal/actor/merge/formal_tlc_test.go` | `merge_test` | `//go:build formal`：调用 `tlcrunner.RunTLC` 验证 `verification/tla/generated/Merge.tla` |
| Generate | `verification/tla/generated/Merge.tla`、`.cfg`、`proofs.lock.json` | TLA+ / JSON | 生成的 `MergeActor` 形式化规约、配置及首次入库提交的证明指纹账本 `proofs.lock.json` |

---

## 3. 保姆级 `Control` vs `Domain` vs `Effects` 切分蓝图

### 3.1 `MergeCtrl`（按确定性 `ClaimKey` 建模，解决排队饱和无 `LeaseID` 释放漏洞！）

> **[!IMPORTANT] 关键业务细节（FR-019）**：
> 当 `ClaimSlot` 返回 `Granted: false, Pending: true`（即 `ClaimSaturated`）时，此时**没有 `LeaseID`（为空字符串）**，调度中心仅凭确定性的 `LeaseKey`（即 `claimKey = merge/<actorID>/<requestID>/a<attempt>`）在 `PendingQueue` 和 `ActiveDrain` 中占坑！
> 因此 `MergeCtrl` 与释放接口**一律追踪确定性 `ClaimKey`**（在 `MergeDomain` 中同时保存已获批时的关联 `LeaseID`，锁外调 `ReleaseSlot` 时同时传入 `{LeaseID, LeaseKey: claimKey}`），确保无论是排队态取消还是在途态取消都能 100% 释放预留！

模型指令设为 `//tla:model_set Tickets = {t1, t2}`、`//tla:model_set Claims = {c1, c2}`、`//tla:bound MaxEpoch = 2`（注意 `MaxEpoch` **绝不**写入 Go 守卫！）：

```go
type MergeCtrl struct {
    Queue           []string `json:"queue" tla:"kind=seq,max_len=2,domain=Tickets,init=<<>>"`
    InFlight        string   `json:"in_flight" tla:"domain=Tickets \\cup {\"none\"},init=\"none\""`
    InFlightClaim   string   `json:"in_flight_claim" tla:"domain=Claims \\cup {\"none\"},init=\"none\""`
    LatestEpoch     uint64   `json:"latest_epoch" tla:"domain=0..MaxEpoch,init=0"`
    PendingReleases []string `json:"pending_releases" tla:"kind=set,domain=Claims,init={}"`
}
```

### 3.2 核心规格动作逐一拆解（`contracts/actors/merge_spec.go`）

1. **`OnEnqueueCandidate`**（`//sofa:rpc method=EnqueueCandidate req=*EnqueueCandidateReq resp=*EnqueueCandidateResp`）：
   - `case EnqueueDeduplicated:` 控制态不变；
   - `case EnqueueAccepted:` `s.BranchRequire(!actorspec.SeqHas(ctrl.Queue, outTicket) && ctrl.InFlight != outTicket)` → `ctrl.Queue = actorspec.SeqAppend(ctrl.Queue, outTicket)` → `s.ScheduleReminder("merge-slot-retry", ...)` + `s.WakeSelf("TryDispatch", "enqueue")`。
2. **`OnTryDispatch`**（`//sofa:rpc method=TryDispatch req=*TryDispatchReq resp=*TryDispatchResp coalesced_resp=coalescedTryDispatchResp`，首行 `s.SingleFlight()`）：
   - 先对 `PendingReleases` 执行锁外清理重试（成功释放的 `claimKey` 从 `ctrl.PendingReleases` 移除，若全部清空则 `s.CancelReminder("merge-claim-release-retry")`）；
   - `s.Require(ctrl.InFlight == "none" && actorspec.SeqLen(ctrl.Queue) > 0)`；
   - 钉住当前队首与本次尝试的确定性 `claimKey`：`ticketID := actorspec.PinID(actorspec.SeqHead(ctrl.Queue))`，`claimKey := actorspec.PinID(biz.NextClaimKey(ctrl, ticketID))`；
   - **切点 1**：`prepOut := ext.PrepareCandidate(ticketID)`（锁外完成 `ResolveForNode` 并将明文凭据存入栈帧 `session`，以及旧同步模式下 `RegisterManagedBranch`）：
     - `case PrepFailed:` 若 `ctrl.InFlight == "none" && actorspec.SeqHead(ctrl.Queue) == ticketID`，弹出 `ctrl.Queue = actorspec.SeqTail(ctrl.Queue)` 并 `s.Emit("MERGE_TO_RUN", ...)`；**关键防饿死：检查 `if actorspec.SeqLen(ctrl.Queue) > 0 { s.WakeSelf("TryDispatch", "after_prep_fail") }`**，返回！
   - **切点 2**：`claimOut := ext.ClaimSlot(ticketID, claimKey)`：
     - `case ClaimSaturated:` 重获 `a.turnMu` 后检查：
       - 若 `actorspec.SeqHas(ctrl.Queue, ticketID)`：若队首已变成别的票据（`actorspec.SeqHead(ctrl.Queue) != ticketID`）则调 `s.WakeSelf("TryDispatch", "head_changed")`，否则挂 `s.ScheduleReminder("merge-slot-retry", ...)`；返回。
       - 若 `!actorspec.SeqHas(ctrl.Queue, ticketID)`（**抢槽期间 `ticketID` 已被 `CancelByRun` 取消！**）：锁外调 `relOut := ext.ReleaseClaim(claimKey)`（按 `claimKey` 释放 `PendingQueue` 与排空锁！），若 `relOut == ReleaseFailed` 则 `actorspec.SetAdd(&ctrl.PendingReleases, claimKey)` + `s.ScheduleReminder("merge-claim-release-retry", ...)`；**关键防饿死：检查 `if actorspec.SeqLen(ctrl.Queue) > 0 { s.WakeSelf("TryDispatch", "cancelled_head_advance") }`**，返回！
     - `case ClaimGranted:` 重获 `a.turnMu` 后检查二次守卫 `if ctrl.InFlight != "none" || actorspec.SeqHead(ctrl.Queue) != ticketID`：
       - 调 `relOut := ext.ReleaseClaim(claimKey)`（失败记入 `PendingReleases` + 挂重试闹钟）；
       - **关键防饿死：若 `ctrl.InFlight == "none" && actorspec.SeqLen(ctrl.Queue) > 0` 调用 `s.WakeSelf("TryDispatch", "stale_claim_advance")`**，返回！
   - 二次守卫通过：`ctrl.Queue = actorspec.SeqTail(ctrl.Queue)`、`ctrl.InFlight = ticketID`、`ctrl.InFlightClaim = claimKey`、`s.CancelReminder("merge-slot-retry")`；
   - **切点 3（释放 `a.turnMu` 前编译器自动执行第 1 次 `SaveAtomic` 落盘 `IN_FLIGHT`！）**：`launchOut := ext.LaunchWorker(ticketID, claimKey)`：
     - `case LaunchAccepted:` 正常返回（零多余写盘）；
     - `case LaunchDispatcherUnavailable:` 调 `ext.ReleaseClaim(claimKey)`（失败记入 `PendingReleases`），若 `ctrl.InFlight == ticketID && ctrl.InFlightClaim == claimKey` 则清空 `InFlight`/`InFlightClaim`、`s.Emit` 失败通知，**若 `SeqLen(ctrl.Queue) > 0` 则 `s.WakeSelf("TryDispatch", "after_disp_err")`**；
     - `case LaunchRejected:` 分别调 `ext.ReleaseClaim(claimKey)` 与 `ext.ReportSuspect(claimKey)`，若 `ctrl.InFlight == ticketID && ctrl.InFlightClaim == claimKey` 则 **`ctrl.Queue = actorspec.SeqPrepend(ticketID, ctrl.Queue)`**（退回队首！）、清空 `InFlight`/`InFlightClaim`、挂 `s.ScheduleReminder("merge-slot-retry", ...)`。
3. **`OnReportCandidateResult`**：
   - 当 `ctrl.InFlight == reqTicketID` 时，更新 `LatestEpoch`（成功时单调推进或对齐 `MergeEpoch`，无模型上限检查！），记下 `oldClaim := ctrl.InFlightClaim`，清空 `InFlight = "none"` / `InFlightClaim = "none"`，`s.Emit("MERGE_TO_RUN", ...)`；若 `SeqLen(ctrl.Queue) > 0` 则 `s.WakeSelf("TryDispatch", "after_result")`；尾调用释放 `oldClaim`（失败记入 `PendingReleases`）。
4. **`OnCancelByRun`**（使用分片 `124` 放行的单层有界 `for _, tid := range ctrl.Queue`！）：
   - 遍历 `ctrl.Queue`：对命中取消过滤条件的排队票据，执行 `ctrl.Queue = actorspec.SeqRemove(ctrl.Queue, tid)` 并将其上一次尝试的 `claimKey` 加入待释放集合 `ctrl.PendingReleases`；
   - 若 `ctrl.InFlight != "none"` 且命中取消条件：将 `ctrl.InFlightClaim` 加入 `ctrl.PendingReleases`，清空 `ctrl.InFlight = "none"` / `ctrl.InFlightClaim = "none"`，若剩余 `SeqLen(ctrl.Queue) > 0` 则 `s.WakeSelf("TryDispatch", "cancel_in_flight")`；
   - 落盘后尾调用尝试立即冲刷释放（或唤醒清理闹钟 `"merge-claim-release-retry"`）并向在途 Worker 发送 `AbortMergeCandidate`。
5. **`OnWorkerDead`**（`//sofa:rpc method=OnWorkerDead req=*registry.WorkerDeadNotification resp=*OnWorkerDeadResp`）：
   - 若 `ctrl.InFlight != "none" && ctrl.InFlightClaim == matchedClaim`：将 `ctrl.InFlight` `SeqPrepend` 退回 `ctrl.Queue` 队首，清空 `InFlight`/`InFlightClaim`，调 `s.WakeSelf("TryDispatch", "worker_dead")`。

### 3.3 必检安全与活性断言

1. `Inv_InFlightNeverInQueue`：`actorspec.Implies(ctrl.InFlight != "none", !actorspec.SeqHas(ctrl.Queue, ctrl.InFlight))`
2. `Inv_InFlightClaimConsistent`：`(ctrl.InFlight == "none") == (ctrl.InFlightClaim == "none")`
3. **`Live_QueuedTicketEventuallyDispatched`（Liveness，配 `WF_vars`）**：只要队列非空（`SeqLen(ctrl.Queue) > 0`）且槽位最终可用，排队票据最终必然进入 `InFlight` 或被取消完成（直接验证无 `P0-2` 饥饿死锁！）。

---

## 4. 强制验收门禁命令

```powershell
# 1. 双端代码生成与无手改漂移检查
go run ./cmd/sofa-spec-gen --spec contracts/actors/merge_spec.go --go-out internal/actor/merge --tla-out verification/tla/generated/Merge
gofmt -w ./contracts/actors ./internal/actor/merge
git diff --exit-code internal/actor/merge/domain_iface.gen.go internal/actor/merge/merge_actor.gen.go verification/tla/generated/

# 2. 静态纯度门禁（0 告警）
go run ./cmd/hookspurity ./internal/actor/merge/...

# 3. 单元、竞态与 TLA 轨迹测试（含 merge_test.go 全量存量回归）
go vet ./...
go test -v -race ./internal/actor/merge/... -count=1
go test -v -tags with_tla ./internal/actor/merge/... -count=1
go test ./... -count=1

# 4. 容器化智能增量 TLC 检验并写入入库指纹账本（proofs.lock.json 必须随本切片一并 git add 提交！）
go run ./cmd/sofa-spec-gen --verify --update-lock
go run ./cmd/sofa-spec-gen --verify --check-lock
go test -v -tags formal ./internal/actor/merge/... -count=1
```
