# 分片 128：里程碑 M2a —— `ProcessRegistryActor` 多机规格建模、`wontonsched` 纯度封装与替换闭环

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [model-driven-actor-codegen-design.md](./model-driven-actor-codegen-design.md) §3、§4、§5。
> **前置依赖**：`122`（`hookspurity`）、`125`（Go 生成器）、`126`（TLA+ 生成器与容器化 TLC 执行器）。

---

## 1. 目标与严格保护红线

本分片完成阶段九第二个复杂生产试点 —— **`ProcessRegistryActor`（`internal/actor/registry`）** 的双端代码生成迁移与安全/活性（Safety + Liveness）形式化验证：

1. **`wontonsched` 源码零改动红线（NON-NEGOTIABLE）**：
   - `internal/third_party/wontonsched/` 下任何源码与测试 **一行不许改**；
   - `internal/actor/registry/domain` 直接 `import "github.com/lonegunmanb/sofa/internal/third_party/wontonsched"` 复用全部多维打分、设备账本与亲和约束算法。
2. **对外接口与存量回归行为 100% 兼容**：
   - 保留 `ActorType = "ProcessRegistryActor"`、`GlobalActorID = "global"`、`Options`、`NewProcessRegistryActor`、`RegisterProcess`、`Heartbeat`、`ReportSuspect`、`ClaimSlot`、`ReleaseSlot`、`ListProcesses`、`ReportProbeResults`、`AckOutbox`、`ReminderCall`、`PendingDeadMessageID`。
   - **严格保留 `DEAD` 进程禁原地复活红线**（对齐原 `registry/actor.go:231-235`）：未超过 `24h` `DeadRecordRetention` 清理期的 `DEAD` 进程调用 `RegisterProcess` 必须拒绝并返回包含 `"is DEAD and cannot be re-registered; rotate process_id"` 的错误！
   - **严格保留旧同步 `Prober` 与周期 Reminder 重投兼容**（对齐 `registry_test.go:1745` 与原 `actor.go:782-849`）：
     1. 配置 `actorrt.Config{AckReminderName: ""}`，并在 `ReminderCall(DefaultReminderName, ...)`（即 `"process-liveness-probe"`）触发时顺带调用 `rt.FlushHeadOutbox(...)` 重投未确认死亡通知；
     2. 当 `Options.ProbeDispatcher == nil && Options.Prober != nil`（存量单测同步探测模式）时，`effects.go` 的 `DispatchProbes` 在释放 `a.turnMu` 后同步执行 `Prober.Ping`，**并立即携带快照中的 `ProbeNonce` 与 `SnapshotHeartbeated` 同步调用 `a.ReportProbeResults(ctx, ...)` 完成状态闭环**！
3. **一刀切切换至 `actorrt.PersistedEnvelope`**：
   - 更新 `internal/actor/registry/registry_test.go` 原第 809、959、1633 行直接读写 `"process_registry_v1"` 的测试辅助逻辑为新信封格式。

---

## 2. 精确文件清单

| 操作 | 相对路径 | 包名 | 职责说明 |
| :---: | :--- | :--- | :--- |
| Create | `contracts/actors/registry_spec.go` | `actors` | 多机动态 `WorkerMaxSlots` 控制态、`DEAD` 禁复活、`OnReportSuspect`、防饿死排空锁与安全/活性断言 |
| Create | `internal/actor/registry/domain/state.go` | `domain` | `RegistryDomain` 状态定义（进程表、租约详情、GPU/MIG 拓扑、`PendingQueue`、`Clone()`） |
| Create | `internal/actor/registry/domain/scheduler.go` | `domain` | 剥离 Dapr 后的 `wontonsched` 放置调度、心跳/探测转移与排空预留纯计算（0 告警通过 `hookspurity`） |
| Generate | `internal/actor/registry/domain_iface.gen.go` | `registry` | 生成的 `RegistryCtrl`、结果枚举、`RegistryDomainLogic` 与 `RegistryEffects` 接口 |
| Generate | `internal/actor/registry/registry_actor.gen.go` | `registry` | 生成的 `ProcessRegistryActor` 生产状态机代码 |
| Create | `internal/actor/registry/effects.go` | `registry` | 薄外部适配器：`ProbeDispatcher` 异步派发、`Prober` 同步 Ping 后回调 `ReportProbeResults`、旧 `DeadNotifier` 测试回环 |
| Modify | `internal/actor/registry/actor.go`、`scheduler.go`、`types.go` | `registry` | 保留对外 `Options`、`NewProcessRegistryActor` 与类型导出，移除手写状态机代码 |
| Modify | `internal/actor/registry/registry_test.go` | `registry_test` | 更新 3 处存档夹具，新增 `BranchRequire` 超卖防火墙与 `MemHarness` 钝化测试 |
| Create | `internal/actor/registry/formal_tlc_test.go` | `registry_test` | `//go:build formal`：运行容器化 TLC 验证 `ProcessRegistry.tla`（Safety + `Live_DrainEventuallyClears`） |
| Generate | `verification/tla/generated/ProcessRegistry.tla`、`.cfg`、`proofs.lock.json` | TLA+ / JSON | 生成的多机器池形式化模型、配置，以及追加 `ProcessRegistry` 指纹并入库提交的 `proofs.lock.json` |

---

## 3. 保姆级多机器池控制态与规格设计（`contracts/actors/registry_spec.go`）

### 3.1 模型规模与 TLA+ 专用上界指令（严禁将模型小常数写入 Go 守卫！）

```go
//sofa:actor name=ProcessRegistryActor type="ProcessRegistryActor" package=registry domain_type=RegistryDomain
//tla:model_set Workers = {w1, w2}
//tla:model_set Claims  = {c1, c2}
//tla:bound MaxSlots          = 2
//tla:bound MaxInFlightProbes = 1
//tla:bound MaxNonce          = 3
//tla:bound MaxDrainEpoch     = 2
```
- **彻底解决生产动态并发度问题**：在 `RegistryCtrl` 中显式维护每台机器的容量上限 `WorkerMaxSlots map[string]int`！生产环境 `RegisterProcess` 将真实的 `req.MaxConcurrency`（如 `10`）写入 `ctrl.WorkerMaxSlots[w]`；TLA+ 模型中 `WorkerMaxSlots` 取值域为 `[Workers -> 0..MaxSlots]`（`MaxSlots = 2`），守卫统一写 `MapGet(ctrl.WorkerSlots, w) < MapGet(ctrl.WorkerMaxSlots, w)`——**双端 100% 同构，绝不把生产并发度锁死成固定常数**！
- **零 ABA 世代归约**：`ProbeNonce` 与 `DrainEpoch` 在生产 Go 中为无上限单调递增 `uint64`（守卫中**绝不出现** `< MaxNonce` 或 `< MaxDrainEpoch`！）；在 `ProcessRegistry.tla` 中由分片 `126` 的 `CanonicalizeState` 在 `probes`/`reminders` 无在途报文时自动归零。

### 3.2 `RegistryCtrl` 控制态字段定义

```go
type RegistryCtrl struct {
    WorkerStatus   map[string]string `json:"worker_status" tla:"domain=[Workers -> {\"NONE\", \"HEALTHY\", \"SUSPECT\", \"DEAD\"}],init=[w \\in Workers |-> \"NONE\"]"`
    WorkerMaxSlots map[string]int    `json:"worker_max_slots" tla:"domain=[Workers -> 0..MaxSlots],init=[w \\in Workers |-> 0]"`
    WorkerSlots    map[string]int    `json:"worker_slots" tla:"domain=[Workers -> 0..MaxSlots],init=[w \\in Workers |-> 0]"`
    ProbeNonce     map[string]uint64 `json:"probe_nonce" tla:"domain=[Workers -> 0..MaxNonce],init=[w \\in Workers |-> 0]"`
    ClaimWorker    map[string]string `json:"claim_worker" tla:"domain=[Claims -> Workers \\cup {\"none\"}],init=[c \\in Claims |-> \"none\"]"`
    DrainPhase     string            `json:"drain_phase" tla:"domain={\"IDLE\", \"RESERVED\"},init=\"IDLE\""`
    DrainHolder    string            `json:"drain_holder" tla:"domain=Claims \\cup {\"none\"},init=\"none\""`
    DrainWorker    string            `json:"drain_worker" tla:"domain=Workers \\cup {\"none\"},init=\"none\""`
    DrainEpoch     uint64            `json:"drain_epoch" tla:"domain=0..MaxDrainEpoch,init=0"`
}
```

### 3.3 全部 7 个规格动作精确拆解

1. **`OnRegisterProcess`**：
   - 先由 `biz.DecideRegister` 执行 `24h` 过期 `DEAD` 记录淘汰判断并返回枚举：
     - **`case RegisterRejectedDead:`** `s.BranchRequire(actorspec.MapGet(ctrl.WorkerStatus, req.WorkerID) == "DEAD")` —— **控制态保持零修改，`biz` 返回 `"is DEAD and cannot be re-registered; rotate process_id"` 错误**！
     - **`case RegisterAccepted:`**（新注册、活跃更新、或超过 `24h` 保留期淘汰后重注册）：更新 `MapSet(&ctrl.WorkerStatus, w, "HEALTHY")`、`MapSet(&ctrl.WorkerMaxSlots, w, outMaxSlots)`，并递增 `ProbeNonce[w]` 使任何旧探测失效。
2. **`OnHeartbeat`**：
   - `case HeartbeatFenceDead:` 当 `WorkerStatus[w] == "DEAD"`（或未注册），控制态不变，返回 `FenceRequired: true`；
   - `case HeartbeatAccepted:` 置 `WorkerStatus[w] = "HEALTHY"`，递增 `ProbeNonce[w]`。
3. **`OnReportSuspect`**（显式建模，供 `MergeActor` / `NodeActor` 在派发失败时调用！）：
   - `case SuspectIgnored:` 当 `WorkerStatus[w]` 为 `"NONE"` 或 `"DEAD"`（或已是 `"SUSPECT"`），控制态不变；
   - `case SuspectMarked:` `s.BranchRequire(actorspec.MapGet(ctrl.WorkerStatus, req.WorkerID) == "HEALTHY")` → 置 `MapSet(&ctrl.WorkerStatus, req.WorkerID, "SUSPECT")`。
4. **`OnClaimSlot`（核心调度入口，配 `BranchRequire` 防超卖防火墙）**：
   - `case ClaimIdempotentExisting:` `s.BranchRequire(actorspec.MapGet(ctrl.ClaimWorker, req.ClaimKey) != "none")` → 幂等返回；
   - `case ClaimGranted:`
     ```go
     s.BranchRequire(
         actorspec.MapGet(ctrl.ClaimWorker, req.ClaimKey) == "none" &&
         actorspec.MapGet(ctrl.WorkerStatus, outWorker) == "HEALTHY" &&
         actorspec.MapGet(ctrl.WorkerSlots, outWorker) < actorspec.MapGet(ctrl.WorkerMaxSlots, outWorker),
     )
     ```
     更新 `MapSet(&ctrl.ClaimWorker, req.ClaimKey, outWorker)`、`MapSet(&ctrl.WorkerSlots, outWorker, slots + 1)`；若 `ctrl.DrainHolder == req.ClaimKey` 则同步复位 `ctrl.DrainPhase = "IDLE"`、`ctrl.DrainHolder = "none"`、`ctrl.DrainWorker = "none"`、`s.CancelReminder("drain-ttl")`。
   - `case ClaimDrainReserved:`
     - `s.BranchRequire(ctrl.DrainPhase == "IDLE" && actorspec.MapGet(ctrl.WorkerStatus, outWorker) == "HEALTHY")`（注意：**绝不写 `< MaxDrainEpoch`**！）
     - 置 `ctrl.DrainPhase = "RESERVED"`、`ctrl.DrainHolder = req.ClaimKey`、`ctrl.DrainWorker = outWorker`、`ctrl.DrainEpoch = ctrl.DrainEpoch + 1`，注册 `s.ScheduleReminder("drain-ttl", DefaultPendingClaimTTL, ctrl.DrainEpoch)`。
   - `case ClaimQueuedOrRejected:` 控制态不变（在 `Domain` 中记录/刷新 `PendingQueue` 排队项）。
5. **`OnReleaseSlot`**：
   - 若 `w := MapGet(ctrl.ClaimWorker, req.ClaimKey); w != "none"`：要求 `MapGet(ctrl.WorkerSlots, w) > 0`，置 `ClaimWorker[c] = "none"`、`WorkerSlots[w] = slots - 1`；
   - 若 `ctrl.DrainHolder == req.ClaimKey`（排队中的预留持有者主动取消释放！）：同步复位 `ctrl.DrainPhase = "IDLE"`、`ctrl.DrainHolder = "none"`、`ctrl.DrainWorker = "none"` 并 `s.CancelReminder("drain-ttl")`！
6. **`OnReminder_LivenessSweep`**：
   - 将超时静默的 `"HEALTHY"` 机器置为 `"SUSPECT"`，对需发起探测的 `"SUSPECT"` 机器递增 `ProbeNonce[w]` 并在锁外尾调用 `ext.DispatchProbes(...)`；若排空预留已过期，同步复位 `DrainPhase = "IDLE"` / `DrainHolder = "none"` / `DrainWorker = "none"`。
7. **`OnReportProbeResults`（使用有界 `for c, ownerW := range ctrl.ClaimWorker` 确定性驱逐！）**：
   - 严格校验 `item.ProbeNonce == MapGet(ctrl.ProbeNonce, w)`（不匹配直接忽略过期探测！）；
   - 若探测成功且当前非 `"DEAD"`：恢复 `"HEALTHY"`；
   - 若连续失败达阈值转 `"DEAD"`：
     - 置 `MapSet(&ctrl.WorkerStatus, w, "DEAD")`、`MapSet(&ctrl.WorkerSlots, w, 0)`；
     - 若 `ctrl.DrainWorker == w`：同步复位 `DrainPhase = "IDLE"` / `DrainHolder = "none"` / `DrainWorker = "none"`；
     - 执行单层有界遍历（Go 生成 `actorrt.SortedKeys` 顺序，TLA+ 生成函数推导）：
       ```go
       for c, ownerW := range ctrl.ClaimWorker {
           if ownerW == w {
               actorspec.MapSet(&ctrl.ClaimWorker, c, "none")
               s.Emit("REGISTRY_TO_OWNER", "OwnerActor", c, "OnWorkerDead", "claim_key", c, "worker_id", w)
           }
       }
       ```
       （在生产 `Domain` 载荷中使用 `PendingDeadMessageID` 生成与存量 `registry_test.go:1734,1762` 完全一致的 `"dead|<OwnerType>|<OwnerID>|<ProcessID>|<LeaseID>"` `MessageID`！）。

### 3.4 必检安全与活性断言

1. `Inv_NoOversubscription`：所有机器 `WorkerSlots[w] <= WorkerMaxSlots[w]` 且等于当前指向 `w` 的 `ClaimWorker` 计数。
2. `Inv_DeadWorkerZeroLoad`：凡 `WorkerStatus[w] == "DEAD"`，必有 `WorkerSlots[w] == 0`、无任何 `ClaimWorker[c] == w`、且 `DrainWorker != w`。
3. `Inv_ConsistentDrainState`：`(ctrl.DrainPhase == "RESERVED") == (ctrl.DrainWorker != "none" && ctrl.DrainHolder != "none")`。
4. **`Live_DrainEventuallyClears`（Liveness，配 `WF_vars`）**：`ctrl.DrainPhase == "RESERVED"` 最终必然回到 `"IDLE"`。

---

## 4. 强制验收门禁命令

```powershell
# 1. 双端代码生成与无手改漂移检查
go run ./cmd/sofa-spec-gen --spec contracts/actors/registry_spec.go --go-out internal/actor/registry --tla-out verification/tla/generated/ProcessRegistry
gofmt -w ./contracts/actors ./internal/actor/registry
git diff --exit-code internal/actor/registry/domain_iface.gen.go internal/actor/registry/registry_actor.gen.go verification/tla/generated/

# 2. wontonsched 零改动红线 + 领域包纯度检查
git diff --exit-code internal/third_party/wontonsched/
go run ./cmd/hookspurity ./internal/actor/...

# 3. 全仓单元与竞态回归测试（含同步 Prober 与周期 Reminder 重投回归）
go vet ./...
go test -v -race ./internal/actor/registry/... -count=1
go test -v -tags with_tla ./internal/actor/registry/... -count=1
go test ./... -count=1

# 4. 容器化智能增量 TLC 检验（此时 Merge 指纹命中缓存自动 0s 跳过，仅跑 ProcessRegistry 并更新入库 proofs.lock.json！）
go run ./cmd/sofa-spec-gen --verify --update-lock
go run ./cmd/sofa-spec-gen --verify --check-lock
go test -v -tags formal ./internal/actor/registry/... -count=1
```
