# 分片 127：里程碑 M1 —— `MergeActor` 规格建模、纯领域拆分与生产替换验证闭环

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [model-driven-actor-codegen-design.md](./model-driven-actor-codegen-design.md) §3、§4、§5。
> **前置依赖**：`122`（`hookspurity`）、`125`（Go 生成器）、`126`（TLA+ 生成器与容器化 TLC 执行器）。

---

## 1. 目标与严格兼容红线

本分片完成阶段九首个真实生产 Actor —— **`MergeActor`（`internal/actor/merge`）** 的端到端双端代码生成替换与 TLC 形式化验证：

1. **对外 API 与接线 100% 零破坏（NON-NEGOTIABLE）**：
   - `internal/cli/server_cmd.go`、`internal/actor/run/*`、`internal/worker/*` 与 `internal/server/handlers.go` **一行不许改**（注：`internal/server/server_integration_test.go` 第 1383 行仅在失败诊断日志中读取了旧键名 `"merge_actor_v1"`，可同步更新为 `actorrt.KeyActorEnvelope`）；
   - `package merge` 必须完整保留现有导出符号与签名：
     - 常量/函数：`ActorType = "MergeActor"`、`EffectiveTargetBranch`、`MergeActorID`、`ClassifyMergeAck`、`DefaultSlotRetryInterval`、`DefaultSlotRetryReminderName`、`DefaultAckRetryReminderName`、`DefaultClaimReleaseRetryReminderName`；
     - 构造与配置：`type Options struct`、`func NewMergeActor(opts Options) *MergeActor`；
     - Actor 公开方法：`Type()`、`SetStateManager(...)`、`EnqueueCandidate`、`ReportCandidateResult`、`CancelByRun`、`OnWorkerDead`、`TryDispatch`、`AckOutbox`、`GetState`、`ReminderCall`。
2. **一刀切切换至 `actorrt.PersistedEnvelope`**：
   - 删除原手工 `mergeStateKey = "merge_actor_v1"` 与手工 `loadStateLocked`/`saveStateLocked`，统一由生成的 `merge_actor.gen.go` 通过 `actorrt.KeyActorEnvelope`（`"sofa:actor:envelope"`）读写；
   - 同步更新 `internal/actor/merge/merge_test.go` 中直接读写旧键的测试辅助函数（原第 1518 行 `seedPersistedMergeState` / `loadPersistedMergeStateMap`）以匹配新的 `actorrt.PersistedEnvelope[MergeCtrl, domain.MergeDomain]` 结构，**不写旧格式兼容翻译代码**。

---

## 2. 精确文件清单

| 操作 | 相对路径 | 包名 | 职责说明 |
| :---: | :--- | :--- | :--- |
| Create | `contracts/actors/merge_spec.go` | `actors` | `MergeActor` 受限 Go 语法时序规格、三阶段 `TryDispatch`、安全与活性断言 |
| Create | `internal/actor/merge/domain/state.go` | `domain` | `MergeDomain` 领域状态结构体（含深拷贝 `Clone() MergeDomain` 方法） |
| Create | `internal/actor/merge/domain/logic.go` | `domain` | 剥离 Dapr/网络调用后的纯合并队列领域计算（必须 0 告警通过 `cmd/hookspurity`） |
| Generate | `internal/actor/merge/domain_iface.gen.go` | `merge` | 由 `cmd/sofa-spec-gen` 生成的控制态、枚举、`MergeDomainLogic` 与 `MergeEffects` 接口 |
| Generate | `internal/actor/merge/merge_actor.gen.go` | `merge` | 由 `cmd/sofa-spec-gen` 生成的生产 Actor 状态机与 `SingleFlight` 派发实现 |
| Create | `internal/actor/merge/effects.go` | `merge` | 薄适配器：将 `Options` 注入的 `ConfigResolver`、`SlotManager`、`BlobStore`、`WorkerDispatcher`、`RunNotifier` 桥接至 `MergeEffects` 与 `actorrt.FallbackHandler` |
| Modify | `internal/actor/merge/actor.go`、`types.go` | `merge` | 保留 `Options`、`NewMergeActor` 与对外类型别名包装，删除已被 `.gen.go` 与 `domain/` 替代的手写状态机代码 |
| Modify | `internal/actor/merge/merge_test.go` | `merge_test` | 更新第 1518 行附近直接构造旧存档键的测试辅助函数，并新增 `MemHarness` 钝化与契约防火墙单测 |
| Create | `internal/actor/merge/formal_tlc_test.go` | `merge_test` | `//go:build formal`：调用 `tlcrunner.RunTLC` 验证 `verification/tla/generated/Merge.tla` |
| Generate | `verification/tla/generated/Merge.tla`、`.cfg` | TLA+ | 由 `cmd/sofa-spec-gen` 生成的 `MergeActor` 形式化规约与检验配置 |

---

## 3. 保姆级 `Control` vs `Domain` vs `Effects` 切分蓝图

### 3.1 `MergeCtrl`（控制态 —— 进入 TLA+ 验证的并发骨架）

模型常量取 `Tickets = {t1, t2}`、`Leases = {l1, l2}`、`MaxQueue = 2`、`MaxEpoch = 2`：

```go
type MergeCtrl struct {
    Queue           []string `json:"queue" tla:"kind=seq,max_len=2,domain=Tickets,init=<<>>"`
    InFlight        string   `json:"in_flight" tla:"domain=Tickets \\cup {\"none\"},init=\"none\""`
    InFlightLease   string   `json:"in_flight_lease" tla:"domain=Leases \\cup {\"none\"},init=\"none\""`
    LatestEpoch     uint64   `json:"latest_epoch" tla:"domain=0..MaxEpoch,init=0"`
    PendingReleases []string `json:"pending_releases" tla:"kind=set,domain=Leases,init={}"`
}
```

### 3.2 `domain.MergeDomain`（领域态 —— 同框原子持久化，TLA+ 不展开细节）

```go
type MergeDomain struct {
    RepoURL                 string                            `json:"repo_url,omitempty"`
    TargetBranch            string                            `json:"target_branch,omitempty"`
    LatestTargetSHA         string                            `json:"latest_target_sha,omitempty"`
    Tickets                 map[string]CandidateTicket        `json:"tickets,omitempty"`
    History                 []CandidateTicket                 `json:"history,omitempty"`
    RegisteredMergeBranches map[string]bool                   `json:"registered_merge_branches,omitempty"`
}
```
> **强制要求**：为 `MergeDomain` 手写值接收者方法 `func (d MergeDomain) Clone() MergeDomain`（深拷贝 `Tickets`、`History`、`RegisteredMergeBranches` 及 `CandidateTicket` 内的切片/Map），使 `actorrt.CloneDomain` 走纳秒级内存拷贝而非 JSON 反射！

### 3.3 核心规格动作逐一拆解（`contracts/actors/merge_spec.go`）

1. **`OnEnqueueCandidate`**：
   - 调 `actorspec.Eval(biz.DecideEnqueue(ctrl, req))`：
     - `case EnqueueDeduplicated:` 控制态不变（幂等返回已有票据）；
     - `case EnqueueAccepted:` `s.BranchRequire(!actorspec.SeqHas(ctrl.Queue, req.TicketID) && ctrl.InFlight != req.TicketID && actorspec.SeqLen(ctrl.Queue) < MaxQueue)` → `ctrl.Queue = actorspec.SeqAppend(ctrl.Queue, req.TicketID)` → `s.ScheduleReminder("merge-slot-retry", ...)` + `s.WakeSelf("TryDispatch", "enqueue")`。
2. **`OnTryDispatch`（首行 `s.SingleFlight()`，含锁外 `Effects` 切点）**：
   - 先处理 `PendingReleases` 残留释放（若非空则锁外调 `ext.FlushPendingReleases()` 并在成功确认后从 `ctrl.PendingReleases` 移除）；
   - `s.Require(ctrl.InFlight == "none" && actorspec.SeqLen(ctrl.Queue) > 0)`；
   - 取队首 `ticketID := actorspec.PinID(actorspec.SeqHead(ctrl.Queue))`；
   - **切点 1**：调 `prepOut := ext.PrepareCandidate(ticketID)`（内部锁外完成 `ResolveForNode` 与旧模式 `RegisterManagedBranch`）：
     - 若返回 `PrepFailed`：若 `actorspec.SeqHead(ctrl.Queue) == ticketID && ctrl.InFlight == "none"`，弹出队首归入失败历史并通过 `s.Emit("MERGE_TO_RUN", "RunActor", ...)` 发失败通知，结束；
   - **切点 2**：调 `leaseID, claimOut := ext.ClaimSlot(ticketID)`：
     - `case ClaimSaturated:` 重载后检查 `if actorspec.SeqHas(ctrl.Queue, ticketID)` 则 `s.ScheduleReminder("merge-slot-retry", ...)`；否则（说明抢槽期间票据已被 `CancelByRun` 取消！）调 `relOut := ext.ReleaseClaim(leaseID)`，若释放失败则 `actorspec.SetAdd(&ctrl.PendingReleases, leaseID)` + `s.ScheduleReminder("merge-claim-release-retry", ...)`；返回。
     - `case ClaimGranted:` 重载后检查二次守卫 `if ctrl.InFlight != "none" || actorspec.SeqHead(ctrl.Queue) != ticketID` → 已被并发取消或队首变更，同样调 `ext.ReleaseClaim(leaseID)`（失败记入 `PendingReleases`）并返回！
   - 通过二次守卫后更新控制态：`ctrl.Queue = actorspec.SeqTail(ctrl.Queue)`、`ctrl.InFlight = ticketID`、`ctrl.InFlightLease = leaseID`、`s.CancelReminder("merge-slot-retry")`；
   - **切点 3（编译器在解锁前自动触发第 1 次 `SaveAtomic` 落盘 `IN_FLIGHT`！）**：调 `launchOut := ext.LaunchWorker(ticketID, leaseID)`：
     - `case LaunchAccepted:` 正常结束（零多余写盘）；
     - `case LaunchDispatcherUnavailable:` 调 `ext.ReleaseClaim(leaseID)`，若 `ctrl.InFlight == ticketID && ctrl.InFlightLease == leaseID`，清空 `InFlight` 并 `s.Emit` 失败通知；
     - `case LaunchRejected:` 调 `ext.ReleaseAndSuspect(leaseID)`，若 `ctrl.InFlight == ticketID && ctrl.InFlightLease == leaseID`，执行 **`ctrl.Queue = actorspec.SeqPrepend(ticketID, ctrl.Queue)`**（退回队首第 1 名！）、`ctrl.InFlight = "none"`、`ctrl.InFlightLease = "none"`、`s.ScheduleReminder("merge-slot-retry", ...)`（函数退出自动触发第 2 次 `SaveAtomic`！）。
3. **`OnReportCandidateResult`**：
   - 仅当 `ctrl.InFlight == req.TicketID` 时受理（否则返回 `IgnoredStale: true`）；
   - 根据 `Merged / Rework / Failed` 更新 `LatestEpoch`、清空 `ctrl.InFlight = "none"` 与 `ctrl.InFlightLease = "none"`，通过 `s.Emit("MERGE_TO_RUN", ...)` 追加结果回执；若 `SeqLen(ctrl.Queue) > 0` 则 `s.WakeSelf("TryDispatch", "after_result")`；尾调用释放租约 `ext.ReleaseClaim(leaseID)`。
4. **`OnCancelByRun`**：
   - 从 `ctrl.Queue` 移除匹配票据；若匹配 `ctrl.InFlight`，清空 `InFlight` 与 `InFlightLease` 并尾调用 `ext.AbortAndRelease(inFlightTicket, inFlightLease)`（若释放失败记入 `PendingReleases` 并挂 `merge-claim-release-retry` Reminder）。
5. **`OnWorkerDead`**：
   - 若 `ctrl.InFlight != "none" && ctrl.InFlightLease == req.LeaseID`，将 `ctrl.InFlight` `SeqPrepend` 退回 `ctrl.Queue` 队首，清空 `InFlight`/`InFlightLease`，并 `s.WakeSelf("TryDispatch", "worker_dead")`。

### 3.4 必检 TLA+ 安全不变量（写入 `merge_spec.go`）

1. `Inv_InFlightNeverInQueue`：`actorspec.Implies(ctrl.InFlight != "none", !actorspec.SeqHas(ctrl.Queue, ctrl.InFlight))`
2. `Inv_InFlightLeaseConsistent`：`(ctrl.InFlight == "none") == (ctrl.InFlightLease == "none")`
3. `Inv_EpochBounded`：`ctrl.LatestEpoch <= MaxEpoch`

---

## 4. 下游 Agent 防踩坑清单

1. **生成文件零手改门禁**：写完后必须重跑 `sofa-spec-gen` 并执行 `git diff --exit-code internal/actor/merge/ verification/tla/generated/`，确保生成产物无任何人工补丁！
2. **`domain/` 严禁导入 `time.Now` 或 `uuid.NewString`**：入队时间戳 `nowNano` 与预生成的 `RequestID` 必须在进入 `Domain` 之前由请求适配器层准备好作为纯数据字段传入，否则会被 `hookspurity` `HP002`/`HP004` 当场拦截！

---

## 5. 强制验收门禁命令

```powershell
# 1. 双端代码生成与无漂移检查
go run ./cmd/sofa-spec-gen --spec contracts/actors/merge_spec.go --go-out internal/actor/merge --tla-out verification/tla/generated/Merge
gofmt -w ./contracts/actors ./internal/actor/merge

# 2. 静态纯度门禁（必须 0 告警）
go run ./cmd/hookspurity ./internal/actor/merge/...

# 3. 全量单元与竞态测试 + TLA 轨迹构建测试
go vet ./...
go test -v -race ./internal/actor/merge/... -count=1
go test -v -tags with_tla ./internal/actor/merge/... -count=1
go test ./... -count=1

# 4. 容器化 TLC 形式化穷举验证（Safety 零违例、零死锁）
go test -v -tags formal ./internal/actor/merge/... -count=1
```
