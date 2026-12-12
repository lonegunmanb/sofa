# 分片 193：`contracts/actors/node_spec.go` 核心协议规范与单体 TLC 形式化验证闭环

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [node-actor-formal-verification-design.md](./node-actor-formal-verification-design.md)。
> **参考样例**：直接对照现网已通过 TLC 的 [contracts/actors/merge_spec.go](file:///d:/project/sofa/contracts/actors/merge_spec.go) 编写，**不要自创语法**。
> **前置依赖**：无（Stage 13 起始切片）。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 新建 `contracts/actors/node_spec.go`，完整定义 `NodeCtrl`、枚举裁决类型、`NodeDomain` 接口、`NodeEffects` 接口、3 个顶层单切点 `SingleFlight` 动作、10 个零切点核心状态机动作、1 个只读查询 `Query_GetNodeCtrl`、6 条 Safety 不变式与 2 条 Liveness 属性；
  2. 运行 `sofa-spec-gen` 仅输出 TLA+ 产物 `verification/tla/generated/Node.{tla,cfg}` 并刷新 `verification/tla/generated/proofs.lock.json`（**本分片暂不生成 `internal/actor/gen/node/*.go`**，保持与 `194`/`195` 解耦）；
  3. 在 `internal/specgen/formal_node_test.go`（`//go:build formal`）中新增 1 个正控 TLC 测试与 1 个负控 TLC 测试（故意删除 `OnLaunchClaimed` 拒绝分支中的 `SetAdd(&ctrl.PendingReleases, claimKey)`，断言 TLC 捕获反例）；
  4. 确认单体 TLC 穷举通过且不同状态数可控（`< 500,000`）。
- **严禁触碰的禁区**：
  - **严禁修改** `internal/actor/node/**`、`internal/actor/gen/**`、`internal/specgen/*.go`（非新测试文件）与任何生产业务代码；
  - **严禁手改** `verification/tla/generated/Node.{tla,cfg}` 或 `proofs.lock.json`（必须由 `sofa-spec-gen` 自动写入）；
  - **严禁**在 `node_spec.go` 中引入 `internal/actor/node` 等大结构体 DTO（所有请求/响应类型均在 `node_spec.go` 内定义为扁平 TLA 友好小结构体，避免 `specgen` 报错）。

---

## 2. 保姆级实现规格（逐项对照，零猜测）

### 2.1 文件头指令与 `NodeCtrl`（逐字照抄）

```go
package actors

import (
	"time"

	"github.com/lonegunmanb/sofa/internal/actorspec"
)

//sofa:actor name=Node type=NodeActor package=node domain_type=NodeDomain constructor=manual
//tla:model_set Claims = {c1, c2}
//tla:model_set Runs   = {r1}
//tla:bound MaxOutbox  = 2
//tla:bound MaxEpoch   = 2
//tla:bound MaxFaults  = 1
```

> **新手避坑提醒**：
> - `Claims` 必须只放 2 个元素 `{c1, c2}`，`Runs` 只放 `{r1}`，`MaxEpoch = 2`、`MaxOutbox = 2`、`MaxFaults = 1`。增大任何一个常量都会导致 TLC 状态空间呈指数级膨胀！
> - `NodeCtrl` 字段严格按照 [node-actor-formal-verification-design.md](./node-actor-formal-verification-design.md) 第 3 节定义，不要增加额外 `map` 或无界字符串字段。

### 2.2 必须声明的全部全覆盖枚举类型（`switch` 必须列出每一个 `case`，禁止 `default:`）

1. `NodeClaimOutcome`：`NodeClaimGranted` / `NodeClaimSaturated` / `NodeClaimPrepFault`
2. `NodeLaunchOutcome`：`NodeLaunchAccepted` / `NodeLaunchRejected` / `NodeLaunchUnknownRPC` / `NodeLaunchNoDispatcher`
3. `NodeReleaseOutcome`：`NodeReleaseFreed` / `NodeReleaseEmpty` / `NodeReleaseRetained`
4. `NodeStartOutcome`：`NodeStartQueued` / `NodeStartAlreadyRunning` / `NodeStartBumpAndQueue`
5. `NodePauseOutcome`：`NodePauseForceActive` / `NodePauseForceIdle` / `NodePauseCoopRunning` / `NodePauseCoopQueued` / `NodePauseMarkOnly`
6. `NodeReportOutcome`：`NodeReportStale` / `NodeReportAborted` / `NodeReportSucceeded` / `NodeReportPaused` / `NodeReportWaitingHuman` / `NodeReportFallback` / `NodeReportFailed` / `NodeReportIgnoredPaused`
7. `NodeWorkerDeadOutcome`：`NodeWorkerDeadIgnored` / `NodeWorkerDeadPauseSettled` / `NodeWorkerDeadRequeued`
8. `NodeReworkOutcome`：`NodeReworkNoop` / `NodeReworkAdvanced`
9. `NodeRerunOutcome`：`NodeRerunReset`
10. `NodeSeedOutcome`：`NodeSeedApplied` / `NodeSeedIgnored`
11. `NodeDecisionRaiseOutcome`：`NodeDecisionRaised` / `NodeDecisionRaiseIgnored`
12. `NodeDecisionSubmitOutcome`：`NodeDecisionSubmitFastApprove` / `NodeDecisionSubmitWake` / `NodeDecisionSubmitStayPaused` / `NodeDecisionSubmitIgnored`
13. `NodeInterjectionOutcome`：`NodeInterjectionRecorded` / `NodeInterjectionWake`

### 2.3 `NodeEffects` 接口（保留 `ClaimSlot`、`ReleaseClaim`、`ReportSuspect` 精确方法名，供分片 `198` 集群组合锚定）

```go
type NodeEffects interface {
	actorspec.Effects
	ClaimSlot(claimKey string) (NodeClaimOutcome, error)
	ReleaseClaim(claimKey string) (NodeReleaseOutcome, error)
	ReportSuspect(claimKey string) (SuspectOutcome, error)
	LaunchWorker(claimKey string) (NodeLaunchOutcome, error)
}
```

### 2.4 三个顶层单切点 `SingleFlight` 动作（严格遵守 `[SPEC001]`–`[SPEC007]`）

> **⚠️ 弱模型最容易踩的 4 个编译器报错（写完立刻对照自查）**：
> 1. `s.SingleFlight()` 必须是函数第 1 行，`s.Require(...)` 必须紧跟在 `s.SingleFlight()` 之后、所有 `if` 之前；
> 2. 严禁在 `s.Require(...)` 中引用 `MaxEpoch`/`MaxOutbox` 等 `//tla:bound` 常量（触发 `[SPEC006]`）；
> 3. 每个 `SingleFlight` 函数只能有 **1 次** `actorspec.Eval[...](eff.X(...))`，且在 `Eval` 之前必须用 `claimKey := actorspec.PinID(...)` 钉住用到的控制态字段；
> 4. `switch` 必须覆盖对应枚举的**全部常量**，且**严禁写 `default:` 分支**。

1. **`OnTryDispatch`**（`//sofa:rpc method=TryDispatch req=TryDispatchRequest resp=*TryDispatchAck coalesced_resp=coalescedTryDispatchResp retry_reminder=node-slot-retry`）：
   - `s.SingleFlight()`
   - `s.Require(ctrl.DispatchPhase == "IDLE" && ctrl.Status == "QUEUED_SLOT" && !ctrl.ManualPaused && !ctrl.PausePending && ctrl.HasDispatch && ctrl.ActiveClaim == "none")`
   - `claimKey := actorspec.PinID(ctrl.NextClaim)`
   - `outcome := actorspec.Eval[NodeClaimOutcome](eff.ClaimSlot(claimKey))`
   - 分支：
     - `case NodeClaimPrepFault`：若 `ctrl.DispatchPhase == "IDLE" && ctrl.Status == "QUEUED_SLOT" && !ctrl.ManualPaused && !ctrl.PausePending`，调 `dom.CommitPrepFault(claimKey)`，置 `ctrl.Status = "FAILED"`，`s.CancelReminder("node-slot-retry")`，`s.Emit("NODE_TO_RUN", "RunActor", ctrl.RunID, "OnNodeEvent", claimKey)`。
     - `case NodeClaimSaturated`：
       - 若 `ctrl.Status == "QUEUED_SLOT" && !ctrl.ManualPaused && !ctrl.PausePending`：`s.ScheduleReminder("node-slot-retry", time.Minute)`；
       - 否则（抢槽在途期间节点已被暂停/取消/重做）：若 `ctrl.PausePending && ctrl.Status == "QUEUED_SLOT"` 则结算为 `ctrl.Status = "PAUSED"`、`ctrl.ManualPaused = true`、`ctrl.PausePending = false`、`s.Emit("NODE_TO_RUN", ...)`；**强制 `actorspec.SetAdd(&ctrl.PendingReleases, claimKey)`** + `s.ScheduleReminder("node-claim-release-retry", time.Minute)` + `s.WakeSelf("SweepReleases", "cancelled_pending_claim")`。
     - `case NodeClaimGranted`：
       - 若 `ctrl.DispatchPhase == "IDLE" && ctrl.Status == "QUEUED_SLOT" && !ctrl.ManualPaused && !ctrl.PausePending && ctrl.ActiveClaim == "none"`：调 `dom.CommitClaimed(claimKey)`，置 `ctrl.DispatchPhase = "CLAIMED"`、`ctrl.ActiveClaim = claimKey`、`s.CancelReminder("node-slot-retry")`、`s.WakeSelf("LaunchClaimed", "claimed")`；
       - **否则（并发 `PausePending` / `ManualPaused` / Epoch 变 / 终态）**：若 `ctrl.PausePending && ctrl.Status == "QUEUED_SLOT"` 则结算为 `ctrl.Status = "PAUSED"`、`ctrl.ManualPaused = true`、`ctrl.PausePending = false`、`s.Emit("NODE_TO_RUN", ...)`；**强制 `actorspec.SetAdd(&ctrl.PendingReleases, claimKey)`** + `s.ScheduleReminder("node-claim-release-retry", time.Minute)` + `s.WakeSelf("SweepReleases", "stale_granted_claim")`（**根治 L1–L5**）。

2. **`OnLaunchClaimed`**（`//sofa:rpc method=LaunchClaimed req=LaunchClaimedRequest resp=*LaunchClaimedAck coalesced_resp=coalescedLaunchClaimedResp`）：
   - `s.SingleFlight()`
   - `s.Require(ctrl.DispatchPhase == "CLAIMED" && ctrl.ActiveClaim != "none")`
   - `claimKey := actorspec.PinID(ctrl.ActiveClaim)`
   - `outcome := actorspec.Eval[NodeLaunchOutcome](eff.LaunchWorker(claimKey))`
   - 分支：
     - `case NodeLaunchAccepted`：若 `ctrl.DispatchPhase == "CLAIMED" && ctrl.ActiveClaim == claimKey`：调 `dom.CommitRunning(claimKey)`，置 `ctrl.DispatchPhase = "RUNNING"`、`ctrl.Status = "RUNNING"`，`s.Emit("NODE_TO_RUN", "RunActor", ctrl.RunID, "OnNodeEvent", claimKey)`。
     - `case NodeLaunchRejected`：
       - **强制 `actorspec.SetAdd(&ctrl.PendingReleases, claimKey)`** + `s.ScheduleReminder("node-claim-release-retry", time.Minute)` + `s.WakeSelf("SweepReleases", "launch_rejected")`（**根治 L7**）；
       - 若 `ctrl.DispatchPhase == "CLAIMED" && ctrl.ActiveClaim == claimKey`：
         - 若 `ctrl.PausePending`：调 `dom.SettlePauseFromPending(claimKey)`，置 `ctrl.DispatchPhase = "IDLE"`、`ctrl.ActiveClaim = "none"`、`ctrl.Status = "PAUSED"`、`ctrl.ManualPaused = true`、`ctrl.PausePending = false`、`s.Emit("NODE_TO_RUN", ...)`；
         - 否则：调 `dom.FallbackToQueued(claimKey)`，置 `ctrl.DispatchPhase = "IDLE"`、`ctrl.ActiveClaim = "none"`、`ctrl.Status = "QUEUED_SLOT"`、切换 `ctrl.NextClaim`（交替 `c1`/`c2` 避免碰撞 `PendingReleases`）、`s.ScheduleReminder("node-slot-retry", time.Minute)`。
     - `case NodeLaunchUnknownRPC`：同 `NodeLaunchRejected`，但在非 `PausePending` 回退路径中**额外推进 `ctrl.CurrentEpoch++`**（围栏可能已启动的失联 Worker Daemon）并切换 `ctrl.NextClaim`。
     - `case NodeLaunchNoDispatcher`：
       - **强制 `actorspec.SetAdd(&ctrl.PendingReleases, claimKey)`** + `s.ScheduleReminder("node-claim-release-retry", time.Minute)` + `s.WakeSelf("SweepReleases", "no_dispatcher")`（**根治 L6**）；
       - 若 `ctrl.DispatchPhase == "CLAIMED" && ctrl.ActiveClaim == claimKey`：调 `dom.CommitPrepFault(claimKey)`，置 `ctrl.DispatchPhase = "IDLE"`、`ctrl.ActiveClaim = "none"`、`ctrl.Status = "FAILED"`、`ctrl.PausePending = false`、`s.Emit("NODE_TO_RUN", ...)`。

3. **`OnSweepReleases`**（`//sofa:rpc method=SweepReleases req=SweepReleasesRequest resp=*SweepReleasesAck coalesced_resp=coalescedSweepReleasesResp retry_reminder=node-claim-release-retry`）：
   - 完全复用 `merge_spec.go` 的 `OnSweepReleases` 模式：
     - `s.SingleFlight()`
     - `s.Require(actorspec.SetLen(ctrl.PendingReleases) > 0)`
     - `claimKey := actorspec.PinID(actorspec.SetPeek(ctrl.PendingReleases))`
     - `relOut := actorspec.Eval[NodeReleaseOutcome](eff.ReleaseClaim(claimKey))`
     - `case NodeReleaseFreed, NodeReleaseEmpty`：`actorspec.SetDel(&ctrl.PendingReleases, claimKey)`；非空则 `s.WakeSelf("SweepReleases", "drain_next")`，空则 `s.CancelReminder("node-claim-release-retry")`；
     - `case NodeReleaseRetained`：`s.ScheduleReminder("node-claim-release-retry", time.Minute)`。

### 2.5 十个零切点核心状态机动作要点
- 每个动作在需要释放活跃租约时（`ctrl.ActiveClaim != "none"`），一律执行：
  ```go
  actorspec.SetAdd(&ctrl.PendingReleases, ctrl.ActiveClaim)
  ctrl.ActiveClaim = "none"
  ctrl.DispatchPhase = "IDLE"
  s.ScheduleReminder("node-claim-release-retry", time.Minute)
  s.WakeSelf("SweepReleases", "<reason>")
  ```
- 每当推进 `ctrl.CurrentEpoch++` 时，同步将 `ctrl.NextClaim` 切换为不等于旧 `ActiveClaim` 的下一个标识（确保 `Inv_ActiveClaimDisjointFromPendingReleases` 永不被违背）。
- `OnPauseNode` 协作暂停（`NodePauseCoopRunning`）：保持 `ctrl.Status == "RUNNING"`、`ctrl.ManualPaused = false`、`ctrl.PausePending = true`，**绝不清除 `ctrl.ActiveClaim`**。
- `OnReportOutcome` 的 `NodeReportAborted` 与 `NodeReportIgnoredPaused` 分支：若 `ctrl.ActiveClaim != "none"`，必须移入 `ctrl.PendingReleases` 并唤醒 `SweepReleases`（**根治 L8、L9**）。

### 2.6 六条 Safety 不变式与两条 Liveness 属性
严格按 [node-actor-formal-verification-design.md](./node-actor-formal-verification-design.md) 第 4 节编写：
- `Inv_DispatchPhaseLeaseConsistency`
- `Inv_StatusDispatchPhaseAlignment`
- `Inv_PausePendingOnlyWhenActive`
- `Inv_ActiveClaimDisjointFromPendingReleases`
- `Inv_EpochMonotonicPositive`
- `Inv_TerminalHasNoActiveClaim`
- `Live_PendingReleasesDrain`
- `Live_ClaimedProgresses`

---

## 3. 精确修改文件清单

| 操作 | 相对路径 | 职责说明 |
| :---: | :--- | :--- |
| Create | `contracts/actors/node_spec.go` | `NodeActor` 单一真源核心协议规范（控制态、动作、不变式、活性） |
| Generate | `verification/tla/generated/Node.tla`<br/>`verification/tla/generated/Node.cfg`<br/>`verification/tla/generated/proofs.lock.json` | 由 `sofa-spec-gen` 生成的单体 TLA+ 模型与刷新后的指纹账本 |
| Create | `internal/specgen/formal_node_test.go` | `//go:build formal` 单体 TLC 正控 + 泄漏负控测试 |

---

## 4. 逐条验收命令（全部绿灯方可提交）

```powershell
# 1. 编译检查 contracts/actors 包
go test ./contracts/actors/...

# 2. 生成 Node.{tla,cfg} 并执行 TLC 验证与账本刷新
go run ./cmd/sofa-spec-gen --spec contracts/actors/node_spec.go --tla-out verification/tla/generated --verify --update-lock

# 3. 校验全部模型账本无漂移
go run ./cmd/sofa-spec-gen --spec contracts/actors/merge_spec.go --spec contracts/actors/registry_spec.go --spec contracts/actors/node_spec.go --compose contracts/actors/merge_registry_compose.go --tla-out verification/tla/generated --check-lock

# 4. 运行 Node 单体正控与负控 formal 测试
go test -tags formal ./internal/specgen/... -run TestFormalNode -count=1 -v

# 5. 全仓静态质量检查
go run scripts/check-go-quality.go
```
