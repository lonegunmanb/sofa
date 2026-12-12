# Stage 13 设计真源：`NodeActor` 核心协议形式化建模与双生成架构

> **定位**：本文是 Stage 13（切片 `193`–`199`）的唯一架构真源。所有分片蓝图必须严格遵守本文冻结的控制态投影、动作切点、不变式、活性属性与新老包并存边界。

---

## 1. 现状诊断：为什么 `NodeActor` 是下一个最高 ROI 建模对象

对当前 `main` 分支（`cc8a2b8`）下 [internal/actor/node/actor.go](file:///d:/project/sofa/internal/actor/node/actor.go)（6,063 行）的逐行审计发现：

1. **四方并发信号交汇，手写锁/解锁区间存在隐蔽竞态**：
   - 上游控制面（`RunActor`）：`StartOrResume`、`PauseNode(Force=false|true)`、`AdvanceForRework`、`ResetForRerun`、`SeedReusedNode`
   - 集群调度面（`ProcessRegistryActor`）：`OnWorkerDead`、`TryDispatch` 槽位排队唤醒
   - 执行面（Worker Daemon）：`ReportNodeOutcome`（`SUCCEEDED`/`PAUSED`/`WAITING_HUMAN`/`FALLBACK_TRIGGERED`/`FAILED`/`Aborted`）
   - 人机交互面：`SubmitDecision`、`RaiseTrapDecision`、`EnqueueInterjection`
2. **现网手写代码已确认存在 9 处 `ReleaseSlot` 吞错导致的永久槽位泄漏隐患**（与 Stage 9 `129c` 在老 `MergeActor` 中根治的 6 处漏洞同源）：

| 编号 | 老代码位置（`internal/actor/node/actor.go`） | 触发路径 | 缺陷根因 |
| :---: | :--- | :--- | :--- |
| **L1** | `L3287` | `dispatchCurrentEpoch` 抢槽成功后重载状态失败 | `_, _ = slotMgr.ReleaseSlot(...)` 吞掉错误，未入 `PendingReleaseKeys` |
| **L2** | `L3296` | `dispatchCurrentEpoch` 抢槽期间收到 `PausePending`，落盘 `PAUSED` 失败 | 同上，瞬态网络失败即泄漏槽位 |
| **L3305** | `L3305` | `dispatchCurrentEpoch` 抢槽期间收到 `PausePending`，落盘 `PAUSED` 成功 | 同上，直接释放失败后无补偿重试 |
| **L4** | `L3316` | `dispatchCurrentEpoch` 抢槽期间 Epoch 过期 / `ManualPaused` / 已终态 | 同上 |
| **L5** | `L3338` | `dispatchCurrentEpoch` 落盘 `RUNNING` + Lease 失败 | 同上 |
| **L6** | `L3344` | `dispatchCurrentEpoch` `workerDispatcher == nil` | 同上 |
| **L7** | `L3357` | `dispatchCurrentEpoch` `StartNode` 拒绝或 RPC 超时 | 同上 |
| **L8** | `L1542` | `ReportNodeOutcome` 收到 `req.Aborted == true` | 同上 |
| **L9** | `L1563` | `ReportNodeOutcome` 收到 `runner.StatusPaused` 但节点已非 `RUNNING` | 同上 |

3. **与 `MergeActor`（`129c`）高度同构**：
   - `NodeActor` 的派发过程本质上是 `ClaimSlot` → `StartNode` → `ReleaseSlot` 三阶段，天然契合 `sofa-spec-gen` 现有的**“三个顶层单切点 `SingleFlight` 动作 + `kind=Set` `PendingReleases` 补偿集合 + `actorrt` 单键 `PersistedEnvelope` 原子持久化 + `NODE_TO_RUN` FIFO Outbox”**模式。

---

## 2. 双层分离原则：哪些进 TLA+，哪些留在外层透传

为避免 6,063 行全量塞进 TLA+ 引发状态空间爆炸，严格划分两层边界：

### 2.1 进入 TLA+ 与 `sofa-spec-gen` 的核心协议层（14 个动作 + 自动生成 `AckOutbox`）
覆盖所有会改变 **`Status`、`DispatchPhase`、`CurrentEpoch`、`ActiveClaim`、`ManualPaused`、`PausePending`、`PendingReleases`、`Outbox`** 的操作：
- **3 个顶层单切点 `SingleFlight` 动作**：
  1. `OnTryDispatch`（唯一切点：`eff.ClaimSlot(claimKey)` — 外层适配器内部串联 `ConfigResolver.ResolveForNode` + `SlotManager.ClaimSlot`）
  2. `OnLaunchClaimed`（唯一切点：`eff.LaunchWorker(claimKey)` — 外层适配器内部从瞬态表取明文凭据并调用 `WorkerDispatcher.StartNode`，失败时顺带 best-effort `ReportSuspect` / `AbortNode`）
  3. `OnSweepReleases`（唯一切点：`eff.ReleaseClaim(claimKey)` — 逐个排空 `ctrl.PendingReleases`）
- **10 个零切点快速状态机动作**（`< 5ms` 持锁落盘 + 出锁后外层 best-effort 尾钩子）：
  4. `OnStartOrResume`
  5. `OnWorkerDead`
  6. `OnPauseNode`（覆盖 `Force=true` 立即暂停与 `Force=false` 协作暂停 `PausePending`）
  7. `OnReportOutcome`（覆盖 `SUCCEEDED`/`PAUSED`/`WAITING_HUMAN`/`FALLBACK_TRIGGERED`/`FAILED`/`ABORTED` 及 stale 围栏）
  8. `OnAdvanceForRework`
  9. `OnResetForRerun`
  10. `OnSeedReused`
  11. `OnRaiseTrapDecision`
  12. `OnSubmitDecision`（覆盖 `approve_e2` 快速成功、人工唤醒 `QUEUED_SLOT` 与 `ManualPaused` 保持暂停）
  13. `OnEnqueueInterjection`（覆盖智能唤醒 `WAITING_HUMAN`/`FAILED` → `QUEUED_SLOT` 与普通追加不改态）
- **1 个只读查询**：
  14. `Query_GetNodeCtrl`（供 `GetState` 投影使用）
- **自动生成**：`AckOutbox`（消费 `NODE_TO_RUN` 边界 `Outbox`）与 `DispatchReminder`。

### 2.2 留在外层 `internal/actor/gen/node/aux_rpc.go` 的非协议辅助 RPC（17 个方法）
以下方法**绝不修改** `Status`、`DispatchPhase`、`CurrentEpoch`、`ActiveClaim`、`ManualPaused`、`PausePending`、`PendingReleases`，仅在 `a.turnMu` 保护下通过 `a.loadEnvelope`/`a.saveEnvelope` 读写 `NodeDomain` 并执行 `req.Epoch == ctrl.CurrentEpoch` 围栏检查：
- 对话板与插话读取：`PostBoardMessage`、`ListConversation`、`BootstrapSessionContext`、`DrainInterjections`、`HasPendingInterjections`
- 检查点与迁移基线：`BeginCheckpoint`、`AppendFinalSHA`、`CompleteCheckpoint`、`ListCheckpoints`、`BindMigrationStart`、`GetMigrationStart`
- 账本、后置步骤与零凭据 Blob：`SaveQCLedgerSnapshot`、`LoadQCLedgerSnapshot`、`RecordAfterSteps`、`MintScopedBlobURL`
- 托管分支注册：`RegisterWorkBranch`、`RegisterCheckpointBranch`（异步模式下追加 `TargetMethod = "RegisterManagedBranch"` 的 `OutboxEnvelope` 到同一 `NODE_TO_RUN` Outbox，同步模式下直调 `runNotifier.RegisterManagedBranch`）

> **为什么这样划分是安全的？**
> 因为这 17 个辅助 RPC 在 `NodeCtrl` 投影上是严格的 **Stuttering Step（哑步，控制态完全不变）**，在 TLA+ 时序逻辑（`[Next]_vars`）中天然等价于无操作，不影响任何 Safety 不变式或 Liveness 证明。

---

## 3. 冻结的 `NodeCtrl` 有限控制态投影（控制 TLC 状态空间在 `~10^5` 级）

```go
//sofa:actor name=Node type=NodeActor package=node domain_type=NodeDomain constructor=manual
//tla:model_set Claims = {c1, c2}
//tla:model_set Runs   = {r1}
//tla:bound MaxOutbox  = 2
//tla:bound MaxEpoch   = 2
//tla:bound MaxFaults  = 1

type NodeCtrl struct {
	RunID           string   `tla:"kind=Scalar, values={none,r1}, desc=Owning run id" json:"run_id,omitempty"`
	Status          string   `tla:"kind=Scalar, values={PENDING,QUEUED_SLOT,RUNNING,WAITING_HUMAN,ARMED,SUCCEEDED,FALLBACK_TRIGGERED,FAILED,PAUSED}, desc=Externally visible node lifecycle status" json:"status,omitempty"`
	DispatchPhase   string   `tla:"kind=Scalar, values={IDLE,CLAIMED,RUNNING}, desc=Two-stage single-cut dispatch phase" json:"dispatch_phase,omitempty"`
	CurrentEpoch    uint64   `tla:"kind=Scalar, desc=Monotonic execution epoch fence" json:"current_epoch,omitempty"`
	ActiveClaim     string   `tla:"kind=Scalar, values={none,c1,c2}, desc=Claim key currently leased in CLAIMED or RUNNING phase" json:"active_claim,omitempty"`
	NextClaim       string   `tla:"kind=Scalar, values={c1,c2}, desc=Deterministic claim key for the next dispatch attempt" json:"next_claim,omitempty"`
	ManualPaused    bool     `tla:"kind=Scalar, desc=True when operator explicitly paused the node" json:"manual_paused,omitempty"`
	PausePending    bool     `tla:"kind=Scalar, desc=True when cooperative pause is awaiting RUNNING worker hand-in" json:"pause_pending,omitempty"`
	HasPendingCard  bool     `tla:"kind=Scalar, desc=True when an unanswered DecisionCard is open" json:"has_pending_card,omitempty"`
	HasDispatch     bool     `tla:"kind=Scalar, desc=True once DispatchSpec has been persisted" json:"has_dispatch,omitempty"`
	PendingReleases []string `tla:"kind=Set, elem=Claims, desc=Claims awaiting compensated ReleaseSlot" json:"pending_releases,omitempty"`
}
```

### 状态空间剪枝关键设计（防 TLC 爆炸）
1. **为何 `Claims = {c1, c2}`、`MaxEpoch = 2`、`MaxOutbox = 2`、`MaxFaults = 1`？**
   - 2 个 claim key 足以覆盖“老租约未释放 + 新 Epoch 申请新租约”的全部交错场景；
   - `NextClaim` 由生产适配器映射为真实 `fmt.Sprintf("%s/%s/e%d", runID, nodeAddr, epoch)`（或带上重试序号避免复用），在 TLA+ 中仅在 `{c1, c2}` 间确定性切换。
2. **为何 `PausePending` 与 `ManualPaused` 必须显式建模为两个 `bool`？**
   - Stage 10 Track B（`160`–`167`）核心不变量要求：协作暂停下达给 `RUNNING` 节点时，必须保持 `Status == "RUNNING"`、`ManualPaused == false`、`PausePending == true`（否则 worker 无法在收尾前调用 checkpoint/blob RPC），直到 worker 上报 `PAUSED`、或 `OnWorkerDead`、或 `PauseNode(Force=true)` 才结算为 `Status == "PAUSED"`、`ManualPaused == true`、`PausePending == false`！

---

## 4. 冻结的 Safety 不变式（6 条）与 Liveness 属性（2 条）

### Safety 不变式（单 Actor 模型 `Node.tla`）
1. **`Inv_DispatchPhaseLeaseConsistency`**：
   - 当 `DispatchPhase == "IDLE"` 时，`ActiveClaim == "none"`；
   - 当 `DispatchPhase == "CLAIMED"` 或 `DispatchPhase == "RUNNING"` 时，`ActiveClaim != "none"`。
2. **`Inv_StatusDispatchPhaseAlignment`**：
   - 当 `DispatchPhase == "RUNNING"` 时，`Status == "RUNNING"`；
   - 当 `DispatchPhase == "CLAIMED"` 时，`Status == "QUEUED_SLOT"`；
   - 当 `Status` 处于终态（`SUCCEEDED`/`FALLBACK_TRIGGERED`/`FAILED`）或 `PAUSED`/`PENDING`/`WAITING_HUMAN`/`ARMED` 时，`DispatchPhase == "IDLE"` 且 `ActiveClaim == "none"`。
3. **`Inv_PausePendingOnlyWhenActive`**：
   - `PausePending == true` 仅允许出现在 `Status == "RUNNING"` 或 `DispatchPhase == "CLAIMED"`（且此时 `ManualPaused == false`）。
   - 任何终态或 `PAUSED` 态绝不允许残留 `PausePending == true`。
4. **`Inv_ActiveClaimDisjointFromPendingReleases`**：
   - 若 `ActiveClaim != "none"`，则 `!SetHas(PendingReleases, ActiveClaim)`（同一张活跃租约绝不能同时处于“持有中”和“待回收”两个集合）。
5. **`Inv_EpochMonotonicPositive`**：
   - `CurrentEpoch >= 1` 且永不回退。
6. **`Inv_TerminalHasNoActiveClaim`**：
   - 任何终态（`SUCCEEDED`/`FALLBACK_TRIGGERED`/`FAILED`）均满足 `ActiveClaim == "none"` 且 `!PausePending`。

### Liveness 属性（单 Actor 模型 `Node.tla`）
1. **`Live_PendingReleasesDrain`**：
   - `SetLen(ctrl.PendingReleases) > 0 ~> SetLen(ctrl.PendingReleases) == 0`（在公平调度与有界瞬态故障下，所有待补偿释放的租约必将排空，证明 9 处泄漏彻底根治）。
2. **`Live_ClaimedProgresses`**：
   - `ctrl.DispatchPhase == "CLAIMED" ~> ctrl.DispatchPhase != "CLAIMED"`（节点绝不会永久卡死在阶段 1 和阶段 2 之间的 `"CLAIMED"` 中间态）。

### 跨 Actor 组合不变式与活性（集群模型 `NodeRegistryCluster.tla`）
1. **`ClusterInv_NodeActiveClaimConsistent`**：
   - 若 `node.ActiveClaim != "none"`，则在 `ProcessRegistryActor` 中 `reg.ClaimHeld[node.ActiveClaim] || SetHas(node.PendingReleases, node.ActiveClaim)` 必为真。
2. **`ClusterLive_NoLeakedNodeClaimWhenIdle`**：
   - 当环境静默（`env.Quiet`）且 `node.DispatchPhase == "IDLE"` 且 `node.Status != "QUEUED_SLOT"` 且通信队列为空时，最终 `AllClaimsReleased(reg.ClaimWorker)` 必成立。

---

## 5. 外层 Dapr 适配层与 `hookspurity` 合规架构

严格复用 `internal/actor/gen/merge` 已验证的四件套模式：
1. **`internal/actor/gen/node/domain`（纯函数包）**：只放 `NodeDomain`（含 `Clone() NodeDomain`）与纯函数，`0` 个 `sync`/`time`/`net`/`os` 导入，接受外层传入的 `now time.Time` 与 `newID string` 等纯值参数。
2. **`internal/actor/gen/node/effects.go`（外层副作用与瞬态交接表）**：
   - `nodeStaging`（带 `sync.Mutex`）存放锁外产出的非持久化瞬态数据：
     - `stagedCreds`：`resolvedEnv` + `secretKeys`（`ClaimSlot` 阶段解析，`LaunchWorker` 阶段 `LoadAndDelete`；崩溃重启缓存丢失时自动重调 `ConfigResolver.ResolveForNode`）；
     - `stagedClaim`：`*registry.ClaimSlotResp`（`ClaimSlot` 成功后交接给 `CommitClaimed` 写入 `NodeDomain`）；
     - `stagedWidget`：预卸载到 `BlobStore` 的 `DecisionWidget` 引用；
     - `stagedPostHooks`：锁内状态落盘后需 best-effort 执行的 `AbortNode` / `PauseNode` daemon RPC 参数（严格出锁后执行，绝不阻塞 `a.turnMu`）。
   - `TransformOutgoing`：根据 `env.TargetMethod`（`"OnNodeEvent"` vs `"RegisterManagedBranch"`）从 `dom` 取出对应待发载荷序列化进 `env.Payload`。
   - `Fallback.DeliverOutbox`：无 `RelayPublisher` 时按 `env.TargetMethod` 同步直调 `runNotifier.NotifyNodeEvent` 或 `runNotifier.RegisterManagedBranch`，保证同步单测与无 Relay 集成测试 100% 行为等价。
3. **`internal/actor/gen/node/actor.go`（核心外观与 Dapr 生命周期）**：
   - `SetStateManager`：有 `ClientProvider` 时绑定 `daprhost.NewActorStateManager(a.Type(), a.ID(), c)`；
   - `ReminderCall`：分流 `DefaultEventAckReminderName`（`flushOutbox`）、`DefaultClaimReleaseRetryReminderName`（`SweepReleases` + 空集合自动注销）与 `node-slot-retry`（依次 `DispatchReminder` 与自愈 `LaunchClaimed`）。
4. **`internal/actor/gen/node/aux_rpc.go`（17 个非协议辅助 RPC）**：
   - 统一获取 `a.turnMu`，调用 `a.loadEnvelope(ctx)`，执行 `epoch` 围栏与 `domain` 纯函数，若有变更则 `a.saveEnvelope(...)`，完全不修改 `ctrl` 的租约/生命周期字段。
