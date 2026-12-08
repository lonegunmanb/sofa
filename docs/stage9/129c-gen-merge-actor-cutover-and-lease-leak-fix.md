# 分片 129c：Track A 线上收敛（一）—— `MergeActor` 移除 `compose_only`、生成 `internal/actor/gen/merge` 并硬接线接管生产

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md)、[model-driven-actor-codegen-design.md](./model-driven-actor-codegen-design.md) 与 [129b-specgen-effects-eval-set-peek-and-domain-resp.md](./129b-specgen-effects-eval-set-peek-and-domain-resp.md)。
> **前置依赖**：`129b`（编译器 5 项完备性扩充）。

---

## 1. 渐进式双轨迁移原则与核心目标

为在零震荡的前提下消除 `MergeActor` “TLA+ 模型（`//sofa:compose_only`）与 2,104 行线上手写代码两张皮”的架构断层，并彻底根治线上手写代码在派发回滚路径中 **6 处直接吞掉 `ReleaseSlot` 错误且漏写入 `PendingReleaseKeys` 的永久槽位泄漏隐患**，本分片遵循经用户拍板冻结的**“新老包物理并存 + 共享协议 DTO + 控制面硬接线切换”**策略：

1. **老包 `internal/actor/merge` 原封不动保留（NON-NEGOTIABLE）**：
   - **严禁删除或破坏** `internal/actor/merge` 现有源码与单测！`internal/actor/merge/types.go` 定义的全部公开常量、辅助函数与请求/响应 DTO（`ActorType = "MergeActor"`、`EffectiveTargetBranch`、`MergeActorID`、`ClassifyMergeAck`、`EnqueueCandidateReq`/`Resp`、`CancelByRunReq`/`Resp`、`TryDispatchReq`/`Resp`、`OnWorkerDeadResp`、`GetMergeStateReq`/`Resp`、`MergeCandidateNotification` 等）继续作为全仓各模块（`run`、`worker`、`server`）共享的协议类型锚点，保证外部调用方 **0 行 import 改动**。
2. **新建模型驱动生产包 `internal/actor/gen/merge`（`package merge`）**：
   - 重写 `contracts/actors/merge_spec.go`，**彻底移除 `//sofa:compose_only`**，由 `sofa-spec-gen` 同时编译输出：
     - 线上生产状态机：`internal/actor/gen/merge/{domain_iface.gen.go, merge_actor.gen.go}`（`Type()` 同样返回 `"MergeActor"`，底层使用 `actorrt.KeyActorEnvelope = "sofa:actor:envelope"` 单键原子持久化，不写 `"merge_queue_v1"` 旧键转换代码）；
     - 纯领域核心：`internal/actor/gen/merge/domain`（`0` 告警通过 `cmd/hookspurity`）；
     - 单体形式化模型：`verification/tla/generated/Merge.{tla,cfg}`；
     - 跨组件组合模型：`verification/tla/generated/MergeRegistryCluster.{tla,cfg}`（保持 `contracts/actors/merge_registry_compose.go` 3 条同步 RPC 边 + `REGISTRY_TO_OWNER` `OnWorkerDead` 消费边及两条跨组件定理 100% 验证通过，更新 `proofs.lock.json`）。
3. **控制面工厂硬接线一键切换（不做运行时动态路由开关）**：
   - 在 `internal/cli/server_cmd.go` 的 `registerControlPlaneActors`（以及 `internal/server/server_integration_test.go` 的集成测试工厂）中，将 `MergeActor` 的注册工厂**直接硬接线切换至 `genmerge.NewMergeActor(genmerge.Options{...})`**；
   - 未迁移的老 Actor（`RunActor`、`OperatorActor`、`NodeActor`、`ConfigActor`、`MCPEventJournalActor` 以及尚未在本分片切换的老 `ProcessRegistryActor`）保持原样不动，通过 Dapr Actor RPC 与标准 `protocol.OutboxEnvelope` / `RelayBus` 与新 `gen/merge` 无缝协同（Dapr 状态存储按 Actor 实例天然隔离，新信封键 `"sofa:actor:envelope"` 仅由 `gen/merge` 自身读写，绝不干扰老 Actor 状态键）。

---

## 2. 两阶段单切点状态机设计（`contracts/actors/merge_spec.go`）

### 2.1 `MergeCtrl` 控制态投影（兼容 `MergeRegistryCluster` 且使用 `kind=Set`）

保留 `Queue`、`InFlight`、`InFlightClaim`、`PendingReleases` 四个核心字段名与 `merge_registry_compose.go` 无缝衔接，将 `PendingReleases` 升级为 `kind=Set`，并显式引入 `DispatchPhase` 将原 300 行多切点循环拆解为**每回合最多 1 个外部 `Effects` 切点**：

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
	Queue           []string `tla:"kind=Seq, elem=Tickets, desc=Pending FIFO dispatch queue" json:"queue,omitempty"`
	DispatchPhase   string   `tla:"kind=Scalar, values={IDLE,CLAIMED,RUNNING}, desc=Two-phase single-cut dispatch state" json:"dispatch_phase,omitempty"`
	InFlight        string   `tla:"kind=Scalar, values={none,t1,t2}, desc=Ticket currently claimed or running" json:"in_flight,omitempty"`
	InFlightClaim   string   `tla:"kind=Scalar, values={none,c1,c2}, desc=Deterministic claim key leased by InFlight" json:"in_flight_claim,omitempty"`
	LatestEpoch     uint64   `tla:"kind=Scalar, desc=Monotonic target merge epoch" json:"latest_epoch,omitempty"`
	PendingReleases []string `tla:"kind=Set, elem=Claims, desc=Claims awaiting compensated ReleaseSlot" json:"pending_releases,omitempty"`
}
```

> **[!IMPORTANT] 为什么采用单 `TryDispatch` + `DispatchPhase`（而非跨方法 `WakeSelf("OnStepLaunch")`）**：
> 1. `gen_go.go` 的 `SingleFlight` 已在同一调用栈帧内生成 `for { ... runTryDispatchOnce ... }` 循环，`s.WakeSelf("TryDispatch", ...)` 同时置位 `a.sfWake_TryDispatch = true` 与 `publishWake`，无论线上异步 `RelayBus` 模式还是无 `RelayPublisher` 的内存同步单测，下一轮循环都会立即在同一栈帧进入 `CLAIMED` 阶段！
> 2. **明文凭据零落盘**：阶段 1（`IDLE`）在锁外从 `ConfigActor` 解出的明文 `resolvedEnv` / `secretKeys` 仅暂存在与当前单次 `TryDispatch` 调用绑定的内存瞬态上下文（绝不写入 `MergeDomain` 落盘），阶段 2（`CLAIMED`）在同一栈帧直接消费并立即擦除；若进程恰好在 `CLAIMED` 落盘后断电重启，重启后 Reminder 触发 `TryDispatch` 进入 `CLAIMED` 分支时，`LaunchWorker` 适配器发现内存无缓存凭据会自动重调一次 `ConfigActor.ResolveForNode` 补齐凭据再派发（若失败则安全走 `LaunchFatal` / `LaunchRejected` 将 `InFlightClaim` 记入 `PendingReleases`），兼顾零落盘安全与崩溃自愈！
> 3. **与 `ClusterInv_InFlightClaimConsistent` 100% 兼容**：阶段 1 抢槽获批落盘 `DispatchPhase = "CLAIMED"` 时同步写入 `InFlight = head` 与 `InFlightClaim = claim`（此时注册表 `ClaimHeld[claim] == true`），不变量全程恒成立。

### 2.2 原子规格动作清单（每个动作至多 1 个 `Effects` 切点）

1. **`OnEnqueueCandidate`**（`//sofa:rpc method=EnqueueCandidate req=*mergetypes.EnqueueCandidateReq resp=*mergetypes.EnqueueCandidateResp`）：
   - 纯 `Domain` 计算（幂等去重或新票据入队），无 `Effects` 切点；
   - `EnqueueAccepted` 分支校验 `s.BranchRequire(!actorspec.SeqHas(ctrl.Queue, reqID) && ctrl.InFlight != reqID)`，追加 `ctrl.Queue`；若 `ctrl.DispatchPhase == "IDLE"` 则挂 `"merge-slot-retry"` 并 `s.WakeSelf("TryDispatch", "enqueue")`；通过 `return actorspec.DomainResp[*mergetypes.EnqueueCandidateResp]()` 返回完整 `CandidateTicket` DTO。
2. **`OnTryDispatch`**（`//sofa:rpc method=TryDispatch req=*mergetypes.TryDispatchReq resp=*mergetypes.TryDispatchResp coalesced_resp=coalescedTryDispatchResp reminder=merge-slot-retry`，首行 `s.SingleFlight()`）：
   - **分支 A（`ctrl.DispatchPhase == "IDLE"` 且 `SeqLen(ctrl.Queue) > 0`）**：
     - 钉住队首 `ticketID := actorspec.PinID(actorspec.SeqHead(ctrl.Queue))` 与确定性租约键（由 `Domain` 预推进/计算的 `claimKey`）；
     - **唯一切点**：`outcome := actorspec.Eval[ClaimStepOutcome](eff.ClaimSlot(ticketID, claimKey))`（适配器在锁外依次聚合：① `ResolveForNode` 读配置密钥入栈帧瞬态表；② 同步模式下幂等 `RegisterManagedBranch`；③ `SlotManager.ClaimSlot`）：
       - `case ClaimStepPrepFailed`：若 `ctrl.DispatchPhase == "IDLE" && SeqHead(ctrl.Queue) == ticketID`，弹出队首、在 `Domain` 记录 `FAILED` 历史与待发通知并 `s.Emit("MERGE_TO_RUN", ...)`；若剩余队列非空则 `s.WakeSelf("TryDispatch", "after_prep_fail")`；
       - `case ClaimStepSaturated`：若票据仍在队列中，队首未变则挂 `"merge-slot-retry"`，队首已变则 `s.WakeSelf("TryDispatch", "head_changed")`；**若锁外等待期间该票据已被 `CancelByRun` 从队列移除**，强制 `actorspec.SetAdd(&ctrl.PendingReleases, claimKey)`（清理注册表 `PendingQueue`/`ActiveDrain` 占坑！）+ 挂 `"merge-claim-release-retry"` + `s.WakeSelf("SweepReleases", "cancelled_pending_claim")`（若队列仍有其他票据同时 `WakeSelf("TryDispatch", ...)`）；
       - `case ClaimStepGranted`：
         - 若重获锁后 `ctrl.DispatchPhase == "IDLE" && ctrl.InFlight == "none" && SeqHead(ctrl.Queue) == ticketID`：弹出队首，原子落盘 `ctrl.DispatchPhase = "CLAIMED"`、`ctrl.InFlight = ticketID`、`ctrl.InFlightClaim = claimKey`，取消 `"merge-slot-retry"`，调用 **`s.WakeSelf("TryDispatch", "claimed_launch")`** 进入下一轮启动阶段！
         - **否则（锁外抢槽期间票据被并发取消或状态已变）**：`s.BranchRequire` 保护下**强制执行 `actorspec.SetAdd(&ctrl.PendingReleases, claimKey)`** + 挂 `"merge-claim-release-retry"` + `s.WakeSelf("SweepReleases", "stale_granted_claim")`（**从根源上消灭手写版第 1113/1119/1124/1143 行吞错漏记账 Bug**！），若仍 `IDLE` 且队列非空则继续 `s.WakeSelf("TryDispatch", "stale_claim_advance")`。
   - **分支 B（`ctrl.DispatchPhase == "CLAIMED"`）**：
     - 钉住 `ticketID := actorspec.PinID(ctrl.InFlight)`、`claimKey := actorspec.PinID(ctrl.InFlightClaim)`；
     - **唯一切点**：`launchOut := actorspec.Eval[LaunchOutcome](eff.LaunchWorker(ticketID, claimKey))`：
       - `case LaunchAccepted`：若 `ctrl.DispatchPhase == "CLAIMED" && ctrl.InFlight == ticketID && ctrl.InFlightClaim == claimKey`，落盘 `ctrl.DispatchPhase = "RUNNING"`；
       - `case LaunchRejected`（Worker 拒绝或 RPC 断连，适配器锁外顺带异步/最佳努力触发 `ReportSuspect`）：**`s.BranchRequire` 强制将 `claimKey` 并入 `actorspec.SetAdd(&ctrl.PendingReleases, claimKey)`**（**彻底消灭手写版第 1191 行吞错漏释放 Bug**！），若当前仍持有该 `InFlight` 则将 `ticketID` `SeqPrepend` 退回队首，复位 `DispatchPhase = "IDLE"`、`InFlight = "none"`、`InFlightClaim = "none"`，挂 `"merge-slot-retry"` 与 `"merge-claim-release-retry"` 并 `s.WakeSelf("SweepReleases", "launch_rejected")`；
       - `case LaunchDispatcherUnavailable`：**同样强制 `actorspec.SetAdd(&ctrl.PendingReleases, claimKey)`**（**消灭手写版第 1149 行漏记账 Bug**！），票据标 `FAILED` 并 `s.Emit("MERGE_TO_RUN", ...)`，复位 `IDLE`/`"none"`，若队列非空则 `s.WakeSelf("TryDispatch", "after_disp_err")`。
   - **分支 C（队列已空且 `ctrl.DispatchPhase == "IDLE"`）**：`s.CancelReminder("merge-slot-retry")`。
3. **`OnSweepReleases`**（`//sofa:rpc method=SweepReleases req=*SweepReleasesReq resp=*SweepReleasesResp reminder=merge-claim-release-retry`，首行 `s.SingleFlight()`）：
   - 当 `actorspec.SetLen(ctrl.PendingReleases) == 0` 时：`s.CancelReminder("merge-claim-release-retry")` 并返回；
   - 当 `actorspec.SetLen(ctrl.PendingReleases) > 0` 时：
     - `claimKey := actorspec.PinID(actorspec.SetPeek(ctrl.PendingReleases))`；
     - **唯一切点**：`relOut := actorspec.Eval[ReleaseOutcome](eff.ReleaseClaim(claimKey))`：
       - `case ReleaseFreed, ReleaseAlreadyEmpty`：`actorspec.SetDel(&ctrl.PendingReleases, claimKey)`；若 `actorspec.SetLen(ctrl.PendingReleases) > 0` 则 **`s.WakeSelf("SweepReleases", "drain_next")`** 继续排空下一项，否则 `s.CancelReminder("merge-claim-release-retry")`；
       - `case ReleaseReservation`（或瞬态失败 `ReleaseFailed`）：保留在 `ctrl.PendingReleases` 中并确保挂起 `"merge-claim-release-retry"`，由 TLC 穷举证明 `Live_PendingReleasesDrain`！
4. **`OnReportCandidateResult`**（`//sofa:rpc method=ReportCandidateResult req=*daemon.MergeOutcomeReport resp=*mergetypes.ReportCandidateResultResp`）：
   - 纯 `Domain` 跃迁（零 `Effects` 切点，`<5ms` 快速落盘）：当命中 `ctrl.InFlight` 时，将 `ctrl.InFlightClaim` 记入 `actorspec.SetAdd(&ctrl.PendingReleases, ctrl.InFlightClaim)`，复位 `DispatchPhase = "IDLE"`、`InFlight = "none"`、`InFlightClaim = "none"`，推进 `LatestEpoch`，`s.Emit("MERGE_TO_RUN", ...)`，触发 `s.WakeSelf("SweepReleases", "result_release")`（及队列非空时 `s.WakeSelf("TryDispatch", "after_result")`），通过 `actorspec.DomainResp` 返回含 `LatestTargetSHA` 的完整 `*ReportCandidateResultResp`。
5. **`OnCancelByRun`**（`//sofa:rpc method=CancelByRun req=*mergetypes.CancelByRunReq resp=*mergetypes.CancelByRunResp`）：
   - 使用单层有界遍历移除命中票据并将其已尝试过的 `claimKey` 并入 `ctrl.PendingReleases`；若命中 `ctrl.InFlight` 则同样将 `ctrl.InFlightClaim` 并入 `ctrl.PendingReleases`、复位 `IDLE`/`"none"`（在途 Worker 中止通知在锁外尾钩子最佳努力发出），唤醒 `SweepReleases`（及队列非空时唤醒 `TryDispatch`），返回完整 `*CancelByRunResp`。
6. **`OnWorkerDead`**（`//sofa:rpc method=OnWorkerDead req=*registry.WorkerDeadNotification resp=*mergetypes.OnWorkerDeadResp`）：
   - 命中 `ctrl.InFlightClaim` 时将 `ctrl.InFlightClaim` 记入 `ctrl.PendingReleases`（幂等兜底），把 `ctrl.InFlight` `SeqPrepend` 退回队首，复位 `DispatchPhase = "IDLE"`、`InFlight = "none"`、`InFlightClaim = "none"`，`s.WakeSelf("TryDispatch", "worker_dead")` + `s.WakeSelf("SweepReleases", "worker_dead")`，返回 `*OnWorkerDeadResp`。
7. **`Query_GetState`**（`//sofa:rpc method=GetState req=*mergetypes.GetMergeStateReq resp=*mergetypes.GetMergeStateResp`）：只读投影查询。

---

## 3. 精确文件清单

| 操作 | 相对路径 | 职责说明 |
| :---: | :--- | :--- |
| Modify | `contracts/actors/merge_spec.go` | 移除 `//sofa:compose_only`，实现两阶段单切点 `MergeActor` 完整生产+形式化规格 |
| Modify | `contracts/actors/merge_registry_compose.go`（仅当签名需对齐时微调） | 保持 M2b 跨组件接线、`ClusterInv_InFlightClaimConsistent` 与 `ClusterLive_NoLeakedClaimWhenIdle` 100% 编译与 TLC 通过 |
| Create | `internal/actor/gen/merge/domain/state.go`、`logic.go` | 纯合并队列领域状态（含 `Clone()`）与纯业务转移计算（`0` 告警通过 `cmd/hookspurity`） |
| Generate | `internal/actor/gen/merge/domain_iface.gen.go`、`merge_actor.gen.go` | `sofa-spec-gen` 生成的领域/副作用接口、`MergeActor` 状态机与 `DispatchReminder` |
| Create | `internal/actor/gen/merge/effects.go`、`actor.go` | 薄 Effects 适配器（栈帧瞬态明文凭据表、`ClaimSlot`/`ReleaseSlot`/`ReportSuspect`/`RunMergeCandidate`、`TransformOutgoing` 同世代 `LatestTargetSHA` 刷新、`ReminderCall` -> `DispatchReminder` + `FlushHeadOutbox`）及 `NewMergeActor(Options)` |
| Create | `internal/actor/gen/merge/merge_test.go`、`formal_tlc_test.go` | 完整迁移并增强存量 `merge_test.go` 全量回归用例 + **专门针对 6 处回滚路径 `ReleaseSlot` 瞬态失败不丢租约的回归单测** + `MemHarness` / `formal` TLC 测试 |
| Modify | `internal/cli/server_cmd.go`、`internal/server/server_integration_test.go` | 硬接线将 `MergeActor` 工厂切至 `internal/actor/gen/merge`（老 `internal/actor/merge` 源码原样保留不动！） |
| Generate | `verification/tla/generated/Merge.{tla,cfg}`、`MergeRegistryCluster.{tla,cfg}`、`proofs.lock.json` | 单体 `Merge.tla` 与联合 `MergeRegistryCluster.tla` 双模型形式化产物及指纹账本更新 |

---

## 4. 强制验收门禁命令

```powershell
# 1. 生成 Go + 单体/联合 TLA+ 并校验零手改漂移
go run ./cmd/sofa-spec-gen --spec contracts/actors/merge_spec.go --go-out internal/actor/gen/merge
./scripts/verify-tla.ps1 -UpdateLock
gofmt -w ./contracts/actors ./internal/actor/gen/merge ./internal/cli ./internal/server
./scripts/verify-tla.ps1

# 2. 领域纯度静态门禁（0 告警）
go run ./cmd/hookspurity ./internal/actor/gen/merge/...

# 3. 新老包独立单测 + 新 gen/merge 与老 RunActor/NodeActor/Registry 全链路协同集成测试
go vet ./...
go test -v -race ./internal/actor/gen/merge/... ./internal/actor/merge/... -count=1
go test -v -tags with_tla ./internal/actor/gen/merge/... -count=1
go test -v ./internal/server/... -count=1
go test ./... -count=1
```
