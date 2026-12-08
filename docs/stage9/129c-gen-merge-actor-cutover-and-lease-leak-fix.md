# 分片 129c：Track A 线上收敛（一）—— `MergeActor` 移除 `compose_only`、生成 `internal/actor/gen/merge` 并全链路硬接线接管生产

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md)、[model-driven-actor-codegen-design.md](./model-driven-actor-codegen-design.md) 与 [129b-specgen-effects-eval-set-peek-and-domain-resp.md](./129b-specgen-effects-eval-set-peek-and-domain-resp.md)。
> **前置依赖**：`129b`（编译器与 `actorrt` 8 项完备性扩充）。

---

## 1. 渐进式双轨迁移原则与核心目标

为在零震荡的前提下消除 `MergeActor` “TLA+ 模型（`//sofa:compose_only`）与 2,104 行线上手写代码两张皮”的架构断层，并彻底根治线上手写代码在派发回滚路径中 **6 处直接吞掉 `ReleaseSlot` 错误且漏写入 `PendingReleaseKeys` 的永久槽位泄漏隐患**，本分片遵循经拍板冻结的**“新老包物理并存 + 共享协议 DTO + 控制面与跨包集成测试硬接线切换”**策略：

1. **老包 `internal/actor/merge` 原封不动保留（NON-NEGOTIABLE）**：
   - **严禁删除或破坏** `internal/actor/merge` 现有源码与老包自身单测！`internal/actor/merge/types.go` 定义的全部公开常量、辅助函数与请求/响应 DTO（`ActorType = "MergeActor"`、`EffectiveTargetBranch`、`MergeActorID`、`ClassifyMergeAck`、`EnqueueCandidateReq`/`Resp`、`CancelByRunReq`/`Resp`、`TryDispatchReq`/`Resp`、`OnWorkerDeadResp`、`GetMergeStateReq`/`Resp`、`MergeCandidateNotification` 等）继续作为全仓共享的协议类型锚点，外部消费方 **0 行协议类型改动**。
2. **新建模型驱动生产包 `internal/actor/gen/merge`（`package merge`）**：
   - 重写 `contracts/actors/merge_spec.go`，**彻底移除 `//sofa:compose_only`**，同时严格保持 `MergeEffects` 上 `ClaimSlot`、`ReleaseClaim`、`ReportSuspect` 三个跨 Actor 算子名与 `contracts/actors/merge_registry_compose.go`（及 `internal/specgen/compose.go:88` 硬校验）100% 兼容，由 `sofa-spec-gen` 编译输出：
     - 线上生产状态机：`internal/actor/gen/merge/{domain_iface.gen.go, merge_actor.gen.go}`（`Type()` 返回 `"MergeActor"`，内置生成 `AckOutbox` 与 `DispatchReminder`，底层使用 `actorrt.KeyActorEnvelope = "sofa:actor:envelope"` 单键原子持久化，不写 `"merge_queue_v1"` 旧键转换代码）；
     - 100% 纯函数领域核心：`internal/actor/gen/merge/domain`（零 `sync` 导入、零接收者可变字段，`0` 告警通过 `cmd/hookspurity`）；
     - 单体形式化模型 `verification/tla/generated/Merge.{tla,cfg}` 与跨组件联合模型 `MergeRegistryCluster.{tla,cfg}`（同步更新 `proofs.lock.json`）。
3. **控制面与跨包集成测试工厂全量硬接线切换（不漏任何跨包宿主）**：
   - 必须将以下 **全部 3 处跨包宿主** 中的 `MergeActor` 工厂统一硬接线切换至 `genmerge.NewMergeActor(genmerge.Options{...})`：
     1. `internal/cli/server_cmd.go`（`registerControlPlaneActors` 第 `938` 行）；
     2. `internal/server/server_integration_test.go`（第 `352`、`1154` 行）；
     3. **`internal/actor/run/run_integration_test.go`（第 `412`、`1011` 行）**——确保后续分片 `146` 在 `run` 包跑流式合并污点集成测试时直接命中新 `gen/merge`！
   - 老包自身的测试（`internal/actor/merge/merge_test.go`、`merge_integration_test.go`）保留测老包不动。

---

## 2. 顶层单切点状态机与 `hookspurity` 合规架构设计

### 2.1 `MergeCtrl` 控制态投影（含 `TicketClaims` 确定性映射与 `kind=Set`）

保留 `Queue`、`InFlight`、`InFlightClaim`、`PendingReleases` 字段名与 `merge_registry_compose.go`（`ClusterInv_InFlightClaimConsistent`、`ClusterLive_NoLeakedClaimWhenIdle`）无缝衔接；新增 **`TicketClaims`** 维护每张在队票据当前 attempt 对应的确定性 `claimKey`（使 Spec 无需在切点前调 `Domain` 取字符串即可直接通过 `MapGet` 钉住 `claimKey`），并将派发拆分为 `DispatchPhase`（`IDLE` → `CLAIMED` → `RUNNING`）：

```go
//sofa:actor name=Merge type=MergeActor package=merge domain_type=MergeDomain constructor=manual
//tla:model_set Workers = {w1}
//tla:model_set Tickets = {t1, t2}
//tla:model_set Claims  = {c1, c2}
//tla:bound MaxQueue  = 2
//tla:bound MaxEpoch  = 2
//tla:bound MaxOutbox = 2
//tla:bound MaxFaults = 2

type MergeCtrl struct {
	Queue           []string          `tla:"kind=Seq, elem=Tickets, desc=Pending FIFO dispatch queue" json:"queue,omitempty"`
	TicketClaims    map[string]string `tla:"kind=Map, elem=Tickets, values={none,c1,c2}, desc=Next deterministic claim key per queued ticket" json:"ticket_claims,omitempty"`
	DispatchPhase   string            `tla:"kind=Scalar, values={IDLE,CLAIMED,RUNNING}, desc=Two-stage single-cut dispatch phase" json:"dispatch_phase,omitempty"`
	InFlight        string            `tla:"kind=Scalar, values={none,t1,t2}, desc=Ticket currently claimed or running" json:"in_flight,omitempty"`
	InFlightClaim   string            `tla:"kind=Scalar, values={none,c1,c2}, desc=Deterministic claim key leased by InFlight" json:"in_flight_claim,omitempty"`
	LatestEpoch     uint64            `tla:"kind=Scalar, desc=Monotonic target merge epoch" json:"latest_epoch,omitempty"`
	PendingReleases []string          `tla:"kind=Set, elem=Claims, desc=Claims awaiting compensated ReleaseSlot" json:"pending_releases,omitempty"`
}
```

### 2.2 三个顶层单切点 `SingleFlight` 动作（100% 契合 `Stage0 -> Resume` TLA+ 提取器）

为避免在单个动作的 `if/else` 嵌套分支内塞入多个切点导致 TLA+ 程序计数器复杂化，将后台编排拆为 **3 个顶层各仅含 1 个切点的 `SingleFlight` 动作**（借助分片 `129b` 已打通的跨方法 `WakeSelf` 异步总线 + 无总线同步回环双模机制，同步单测与线上异步 `RelayBus` 行为 100% 一致）：

1. **`OnTryDispatch`**（`//sofa:rpc method=TryDispatch req=*mergetypes.TryDispatchReq resp=*mergetypes.TryDispatchResp coalesced_resp=coalescedTryDispatchResp reminder=merge-slot-retry`，首行 `s.SingleFlight()`）：
   - 顶层前置条件（严禁在 `s.Require` 前写任何 `if` 语句以免违反 `[SPEC002]` 或被 `gen_tla.go:isCutStage` 截断；进程崩溃在 `"CLAIMED"` 态的自愈唤醒统一由外层 `ReminderCall` 顺带调用 `a.LaunchClaimed(ctx, nil)` 完成）：
     `s.Require(ctrl.DispatchPhase == "IDLE" && ctrl.InFlight == "none" && actorspec.SeqLen(ctrl.Queue) > 0)`；
   - 顶层双 `PinID`（由 `129b` 多 `PinID` 槽位支持）：
     ```go
     ticketID := actorspec.PinID(actorspec.SeqHead(ctrl.Queue))
     claimKey := actorspec.PinID(actorspec.MapGet(ctrl.TicketClaims, ticketID))
     ```
   - **唯一顶层切点**：`outcome := actorspec.Eval[ClaimOutcome](eff.ClaimSlot(claimKey))`（适配器在锁外读取票据快照，依次完成 ① `ConfigActor.ResolveForNode` 将明文 `resolvedEnv`/`secretKeys` 存入外层 `*mergeEffects` 内存瞬态表；② 同步模式下幂等 `RegisterManagedBranch`；③ `SlotManager.ClaimSlot` 并将获批 `*ClaimSlotResp` 或准备阶段失败 `errMsg` 写入外层瞬态交接表）：
     - `case ClaimPrepFailed`：若 `ctrl.DispatchPhase == "IDLE" && actorspec.SeqHead(ctrl.Queue) == ticketID`，调 `dom.CommitPrepFailed` 将票据记入 `FAILED` 历史与 `Domain.PendingNotices`，弹出 `ctrl.Queue = actorspec.SeqTail(ctrl.Queue)`、`actorspec.MapSet(&ctrl.TicketClaims, ticketID, "none")`，`s.Emit("MERGE_TO_RUN", "RunActor", runID, "OnMergeCandidateFinished", ticketID)`；若剩余 `SeqLen(ctrl.Queue) > 0` 则 `s.WakeSelf("TryDispatch", "after_prep_fail")`；
     - `case ClaimSaturated`：若 `actorspec.SeqHas(ctrl.Queue, ticketID)`，队首未变则 `s.ScheduleReminder("merge-slot-retry", ...)`，队首已变则 `s.WakeSelf("TryDispatch", "head_changed")`；**若锁外抢槽期间票据已被并发 `CancelByRun` 移除（`!actorspec.SeqHas(ctrl.Queue, ticketID)`）**，强制 `actorspec.SetAdd(&ctrl.PendingReleases, claimKey)` + `s.ScheduleReminder("merge-claim-release-retry", ...)` + `s.WakeSelf("SweepReleases", "cancelled_pending_claim")`（若队列仍有其他票据同时 `WakeSelf("TryDispatch", ...)`）；
     - `case ClaimGranted`：
       - 若重获锁后 `ctrl.DispatchPhase == "IDLE" && ctrl.InFlight == "none" && actorspec.SeqHead(ctrl.Queue) == ticketID`：调 `dom.CommitClaimed` 将获批租约详情（`LeaseID`, `WorkerProcessID`, `WorkerAppID`, `AllocatedDevices`, `Attempt`）写入持久化 `MergeDomain`，更新 `ctrl.Queue = actorspec.SeqTail(ctrl.Queue)`、`ctrl.DispatchPhase = "CLAIMED"`、`ctrl.InFlight = ticketID`、`ctrl.InFlightClaim = claimKey`、`s.CancelReminder("merge-slot-retry")`，调用 **`s.WakeSelf("LaunchClaimed", "claimed")`** 进入阶段 2！
       - **否则（抢槽期间票据已被取消或队首已变）**：**强制执行 `actorspec.SetAdd(&ctrl.PendingReleases, claimKey)`** + `s.ScheduleReminder("merge-claim-release-retry", ...)` + `s.WakeSelf("SweepReleases", "stale_granted_claim")`（**彻底根除手写版第 1113/1119/1124/1143 行吞错漏释放 Bug**！），若仍 `IDLE` 且队列非空则 `s.WakeSelf("TryDispatch", "stale_claim_advance")`。

2. **`OnLaunchClaimed`**（`//sofa:rpc method=LaunchClaimed req=*LaunchClaimedReq resp=*LaunchClaimedResp coalesced_resp=coalescedLaunchClaimedResp`，首行 `s.SingleFlight()`）：
   - 顶层前置条件：`s.Require(ctrl.DispatchPhase == "CLAIMED" && ctrl.InFlight != "none" && ctrl.InFlightClaim != "none")`；
   - 顶层双 `PinID`：`ticketID := actorspec.PinID(ctrl.InFlight)`，`claimKey := actorspec.PinID(ctrl.InFlightClaim)`；
   - **唯一顶层切点**：`outcome := actorspec.Eval[LaunchOutcome](eff.LaunchWorker(ticketID, claimKey))`（适配器从内存瞬态表 `LoadAndDelete` 明文凭据——若进程刚崩溃重启内存无缓存则自动重调一次 `ConfigActor.ResolveForNode`——再调 `WorkerDispatcher.RunMergeCandidate`；若被拒绝则在锁外顺带调用 `eff.ReportSuspect`）：
     - `case LaunchAccepted`：若 `ctrl.DispatchPhase == "CLAIMED" && ctrl.InFlight == ticketID && ctrl.InFlightClaim == claimKey`，落盘 `ctrl.DispatchPhase = "RUNNING"`；
     - `case LaunchRejected`：**`s.BranchRequire` 强制执行 `actorspec.SetAdd(&ctrl.PendingReleases, claimKey)`**（**彻底根除手写版第 1191 行吞错漏释放 Bug**！）；若当前仍为该 `InFlight`，调 `dom.RequeueAfterLaunchReject` 递增下一次 `nextClaimKey` 并退回队首：`actorspec.MapSet(&ctrl.TicketClaims, ticketID, nextClaimKey)`、`ctrl.Queue = actorspec.SeqPrepend(ticketID, ctrl.Queue)`、`ctrl.DispatchPhase = "IDLE"`、`ctrl.InFlight = "none"`、`ctrl.InFlightClaim = "none"`，挂 `"merge-slot-retry"` 与 `"merge-claim-release-retry"` 并 `s.WakeSelf("SweepReleases", "launch_rejected")`；
     - `case LaunchDispatcherUnavailable`：**同样强制 `actorspec.SetAdd(&ctrl.PendingReleases, claimKey)`**（**根除手写版第 1149 行漏释放 Bug**！），调 `dom.FailDispatcherUnavailable` 记录失败通知并 `s.Emit("MERGE_TO_RUN", ..., ticketID)`，复位 `DispatchPhase = "IDLE"` / `InFlight = "none"` / `InFlightClaim = "none"`，唤醒 `SweepReleases`（及队列非空时 `WakeSelf("TryDispatch", ...)`）。

3. **`OnSweepReleases`**（`//sofa:rpc method=SweepReleases req=*SweepReleasesReq resp=*SweepReleasesResp coalesced_resp=coalescedSweepReleasesResp reminder=merge-claim-release-retry`，首行 `s.SingleFlight()`）：
   - 顶层前置条件：`s.Require(actorspec.SetLen(ctrl.PendingReleases) > 0)`；
   - 顶层 `PinID` + `SetPeek`：`claimKey := actorspec.PinID(actorspec.SetPeek(ctrl.PendingReleases))`；
   - **唯一顶层切点**：`relOut := actorspec.Eval[ReleaseOutcome](eff.ReleaseClaim(claimKey))`：
     - `case ReleaseFreed, ReleaseAlreadyEmpty`：`actorspec.SetDel(&ctrl.PendingReleases, claimKey)`；若 `actorspec.SetLen(ctrl.PendingReleases) > 0` 则 **`s.WakeSelf("SweepReleases", "drain_next")`** 继续冲刷下一项，否则 `s.CancelReminder("merge-claim-release-retry")`；
     - `case ReleaseReservation`（含瞬态网络失败）：保留在 `ctrl.PendingReleases` 中并挂 `"merge-claim-release-retry"`，由 TLC 静态证明 `Live_PendingReleasesDrain`！

4. **其余零切点快速 RPC 动作（输入参数校验错误一律在 `DomainLogic` 中返回具体 `error`，绝不塞入 `s.Require` 掩盖错误文案）**：
   - `OnEnqueueCandidate`（校验非空字段、规范化分支名、幂等去重或计算初始 `claimKey` 写入 `ctrl.TicketClaims` 并 `SeqAppend` 入队，返回 `DomainResp[*mergetypes.EnqueueCandidateResp]()`）；
   - `OnReportCandidateResult`（命中 `ctrl.InFlight` 时将 `ctrl.InFlightClaim` `SetAdd` 进 `PendingReleases`、复位 `IDLE`/`"none"`、单调推进 `LatestEpoch`、`s.Emit` 结果通知并唤醒 `SweepReleases` + `TryDispatch`，返回 `DomainResp[*mergetypes.ReportCandidateResultResp]()`）；
   - `OnCancelByRun`（单层有界遍历移除命中票据并将其已尝试过的 `claimKey` 并入 `PendingReleases`；命中 `InFlight` 时同样并入 `PendingReleases` 并复位 `IDLE`/`"none"`，尾钩子最佳努力发 `AbortMergeCandidate` 并唤醒 `SweepReleases` + `TryDispatch`；若取消后队列已空且 `IDLE` 则取消 `"merge-slot-retry"`）；
   - `OnWorkerDead`（保持精确方法名 `OnWorkerDead`，命中 `ctrl.InFlightClaim` 时并入 `PendingReleases`、推进下一次 `claimKey` 更新 `TicketClaims`、将 `InFlight` `SeqPrepend` 退回队首、复位 `IDLE`/`"none"` 并唤醒 `TryDispatch` + `SweepReleases`）；
   - `Query_GetState`（允许 `req == nil`，只读构造 `*mergetypes.GetMergeStateResp`）。

### 2.3 严守 `hookspurity`（`HP001`–`HP005`）的外层瞬态桥接模式与 Dapr 适配层必备方法

- **`domain` 包 100% 纯净（严禁在 `internal/actor/gen/merge/domain` 放 `sync.Map` 或可变接收者字段）**：
  - `hookspurity` 规则 `HP001` 禁止 `domain` 导入 `sync`，`HP005` 禁止领域服务结构体持有任何 `map`/指针/函数字段！
  - 因此 `internal/actor/gen/merge/domain` 只暴露纯数据结构 `MergeDomain`（含 `Clone() MergeDomain`）与纯无状态计算函数；锁外 `Effects` 产出的瞬态数据（明文 `resolvedEnv`、获批 `*registry.ClaimSlotResp`、预检 `errMsg`）保存在外层包 `internal/actor/gen/merge/effects.go`（`package merge`，不受 `hookspurity` 限制）的并发安全瞬态表中，由同属外层包的薄适配器 `mergeLogicAdapter`（实现 `MergeDomainLogic`）在 `a.turnMu` 锁内取出并作为纯值参数传给 `domain` 纯函数落入 `nextDom`！
- **外层 `internal/actor/gen/merge/actor.go` 必须显式补齐的 4 项 Dapr 运行时桥接细节**：
  1. `SetStateManager(sm actor.StateManagerContext)`：当 `opts.ClientProvider != nil` 且 `c := opts.ClientProvider(); c != nil` 时，绑定 `daprhost.NewActorStateManager(a.Type(), a.ID(), c)`（保障 `sofa server --dev` 正常落盘，单测未传 `ClientProvider` 时走直接注入的 `sm`）；
  2. `ReminderCall(reminderName string, raw []byte, dueTime string, period string)`：当 `reminderName == DefaultAckRetryReminderName` 时调用 `a.flushOutbox(ctx, a.GetStateManager())`；当 `reminderName == DefaultClaimReleaseRetryReminderName` 且 `PendingReleases` 已空时注销该定时器；当 `reminderName == DefaultSlotRetryReminderName`（或自定义槽位重试定时器名）时，依次调用 `a.DispatchReminder(ctx, reminderName, raw)` 与 `_, _ = a.LaunchClaimed(ctx, nil)`（非 `"CLAIMED"` 态下首行 `s.Require` 微秒级无副作用早退，崩溃重启停在 `"CLAIMED"` 态则立即恢复阶段 2 派发！）；其余情况调用 `a.DispatchReminder(ctx, reminderName, raw)`；
  3. `TransformOutgoing` 配置钩子：按 `env.CorrelationID` 从 `dom.PendingNotices` 取出 `MergeCandidateNotification`，当 `notice.MergeEpoch == ctrl.LatestEpoch && dom.LatestTargetSHA != ""` 且合并成功时动态刷新 `LatestTargetSHA` 后序列化进 `env.Payload`（严格对齐存量同世代 SHA 刷新语义）；
  4. **无 `RelayPublisher` 时的 `Fallback.DeliverOutbox` 直调回退**：当 `opts.RelayPublisher == nil`（包括仅注入 `RunNotifier` 的单元测试，以及仅注入 `ClientProvider` 而未配 `RelayPublisher` 的 `run_integration_test.go` 等跨包 Dapr 集成测试）时，将基于 `runNotifier.OnMergeCandidateFinished`（由 `ClientProvider` 合成或测试注入）的同步投递适配器挂入 `actorrt.Config.Fallback.DeliverOutbox`（配合 `129b` 中 `Fallback.DeliverOutbox` 优先于 `HasDaprClient` 的分支顺序），确保无 `RelayBus` 时合并结果通知同样 100% 投递结算！

---

## 3. 精确文件清单

| 操作 | 相对路径 | 职责说明 |
| :---: | :--- | :--- |
| Modify | `contracts/actors/merge_spec.go` | 移除 `//sofa:compose_only`，实现 `OnTryDispatch` / `OnLaunchClaimed` / `OnSweepReleases` 单切点规格（保留 `MergeEffects.{ClaimSlot,ReleaseClaim,ReportSuspect}` 锚点） |
| Create | `internal/actor/gen/merge/domain/state.go`、`logic.go` | 纯领域状态（含 `Clone()`）与纯状态转移函数（`0` 告警通过 `cmd/hookspurity`） |
| Generate | `internal/actor/gen/merge/domain_iface.gen.go`、`merge_actor.gen.go` | `sofa-spec-gen` 生成的领域/副作用接口、`MergeActor` 状态机、`AckOutbox` 与 `DispatchReminder` |
| Create | `internal/actor/gen/merge/effects.go`、`actor.go` | 外层瞬态交接表 + `mergeLogicAdapter`、`SetStateManager`、`ReminderCall`、`TransformOutgoing` 及 `NewMergeActor(Options)` |
| Create | `internal/actor/gen/merge/merge_test.go`、`merge_integration_test.go`、`formal_tlc_test.go` | 全量存量回归测试 + **多实例延迟 `SetID` 测试** + **Outbox 连续消费无 ID 碰撞测试** + **6 处回滚路径 `ReleaseSlot` 瞬态失败不丢租约专项单测** + `formal` TLC 测试 |
| Modify | `internal/cli/server_cmd.go`<br/>`internal/server/server_integration_test.go`<br/>`internal/actor/run/run_integration_test.go` | 全量跨包宿主将 `MergeActor` 工厂硬接线切至 `internal/actor/gen/merge`（老 `internal/actor/merge` 源码与测试原样保留不动） |
| Generate | `verification/tla/generated/Merge.{tla,cfg}`、`MergeRegistryCluster.{tla,cfg}`、`proofs.lock.json` | 单体 `Merge.tla` 与联合 `MergeRegistryCluster.tla` 双模型形式化产物及指纹账本更新 |

---

## 4. 强制验收门禁命令

```powershell
# 1. 生成 Go + 单体/联合 TLA+ 并校验零手改漂移
go run ./cmd/sofa-spec-gen --spec contracts/actors/merge_spec.go --go-out internal/actor/gen/merge
./scripts/verify-tla.ps1 -UpdateLock
gofmt -w ./contracts/actors ./internal/actor/gen/merge ./internal/cli ./internal/server ./internal/actor/run
./scripts/verify-tla.ps1

# 2. 领域纯度静态门禁（0 告警）
go run ./cmd/hookspurity ./internal/actor/gen/merge/...

# 3. 新老包单测 + 全仓跨包集成测试（含 run_integration_test 与 server_integration_test）
go vet ./...
go test -v -race ./internal/actor/gen/merge/... ./internal/actor/merge/... -count=1
go test -v -tags with_tla ./internal/actor/gen/merge/... -count=1
go test -v ./internal/actor/run/... ./internal/server/... -count=1
go test ./... -count=1
```
