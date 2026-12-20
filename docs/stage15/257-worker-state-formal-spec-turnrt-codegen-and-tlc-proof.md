# 分片 257：`WorkerState` 形式化规格（`runtime=memory`）、`turnrt` 代码生成与 TLC 证明

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [task-dispatch-formal-hardening-design.md](./task-dispatch-formal-hardening-design.md)（尤其是 §2.1 与 §3.3）。
> **所属阶段**：阶段 B（工具链小步扩展 & `TaskWorker` 接单/Fencing/去重纯状态机）
> **前置依赖**：`256`。
> **工作量预算**：`C=3, B=2, L=0 (全新规格与生成包 + gen_tla.go 1 行 MapDelete range 支持), S=3, G=2 => SWU=10`（上限 `<=10`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  以 `nib/contracts/workerstate/worker_state_spec.go` 为唯一真源（`runtime=memory`），调用 `cmd/sofa-spec-gen` 双端生成纯内存并发状态机 `nib/worker/gen/workerstate/{domain_iface.gen.go, task_worker_machine.gen.go}` 与 `verification/tla/generated/TaskWorker.{tla,cfg}`，编写薄适配层 `service.go` 绑定分片 `256` 的纯域包，经容器化 TLC 穷举证明 6 条核心安全不变量并锁入 `proofs.lock.json`：
  1. **`gen_tla.go` 1 行补齐循环内 `OpMapDelete` 支持**：将 `nib/specgen/gen_tla.go:1839` 放宽为同时允许 `OpMapSet` 与 `OpMapDelete`（两者同为 2 参 `(key, val/absent)`，Go 端 `gen_go.go:3050,3156` 与循环外 `gen_tla.go:1673` 已全部支持），使 `OnSelfFenceRotate` 可在有界 `for k := range ctrl.<Map>` 中调用 `actorspec.MapDelete` 保证生产 Go 零残留键；
  2. **零值一致、无爆炸的有限抽象规格（实算可达约 115 个 distinct states，远低于 `100,000` 红线，TLC `< 2s`）**：
     - 头部声明 `//sofa:actor name=TaskWorker type=TaskWorkerActor package=workerstate domain_type=WorkerStateDomain runtime=memory`；
     - **`SlotPhase` 使用 `map[string]int`（`0=EMPTY, 1=RESERVING, 2=RUNNING`）** 替代 `map[string]string`，使 Go 缺省零值 `0` 与 TLA+ 初值/`MapDelete(..., 0)` 100% 严格一致（彻底避免 `MapGet` 对缺省键返回 `""` 与 `"EMPTY"` 撕裂！）；
     - 统一 `Completed` 与 `CompletedOwner` 为 `map[string]bool` / `map[string]string`（`values={none,p1,p2}`）；`MaxActiveCount = 2`（避免超卖变异 F5 被静默 clamp 回 `1`）；
     - 全部 11 个 RPC 动作（8 个带 `actorspec.Eval` + 3 个纯透传）均返回 `actorspec.DomainResp[*domtypes.XResp]()`（所有 `*Resp` DTO 均已携带 `Outcome` 枚举）；
  3. **TLC 全量穷举证明 6 条核心安全不变量**：
     - `Inv_StaleProcessNeverAdmitted`（非初始化或错误 `process_id` 永不可占据槽位）；
     - `Inv_AtMostOncePerProcessAttempt`（同一进程世代内每个 attempt 执行次数 `ExecCount[k] <= 1`）；
     - `Inv_CapacityNeverExceeded`（`ActiveCount <= MaxConcurrency` 且与活跃槽位精确计数一致）；
     - `Inv_FencedOrRolledBackNeverCompletes`（未初始化态零活跃/零执行/零完成，且 `RESERVING` 槽位绝不同时位于 `Completed`）；
     - `Inv_ActiveDisjointFromCompleted`（同一键绝不同时处于活跃槽位与当前进程 `Completed` 账本）；
     - `Inv_RotatedProcessIsolated`（`EMPTY` 槽位必清空 `SlotOwner`/`SlotAborted`/`SlotPaused`，且 `Completed` 条目必归属当前 `CurrentProcess`，轮转后绝不残留旧进程完成记录）；
  4. **精确可达的 4 条负向变异反例 + 14 条并发状态机测试**：
     - 在 `nib/specgen/formal_worker_state_test.go` 编写 `//go:build formal` 产物一致性 + 正向预算 + 4 条必触反例的负向变异测试；
     - 在 `nib/worker/gen/workerstate/machine_test.go` 编写 14 条覆盖四维场景的并发 `-race` 状态机测试；
     - 同步更新 `tests/arch/testdata/nib_dependency_snapshot.json`。
- **严禁触碰的禁区**：
  - 严禁在 `worker_state_spec.go` 中硬编码 `< 1` 容量常量（必须始终比较 `< ctrl.MaxConcurrency`，铁律 #5）；
  - 严禁在 `switch outcome` 分支内部调用 `s.Require(...)`（会触发 `[SPEC002]`，一律使用 `if (...) { ... }` 总投影，参照 `contracts/actors/registry_spec.go`！）；
  - 严禁在 `service.go` 中把 `type WorkerStateDomain = domain.State` 的 `=` 写成普通类型定义（否则 `actorrt.CloneDomain` 无法命中 `domain.State.Clone()` 而退化为丢失非导出索引 map 的 JSON 往返！）；
  - 严禁手改 `domain_iface.gen.go`、`task_worker_machine.gen.go` 或 `verification/tla/generated/TaskWorker.{tla,cfg}`（铁律 #4）；
  - 严禁在 `worker_state_spec.go` 中使用 `++`/`--` 或在 `s.Require` 中引用 `//tla:bound` 常量（铁律 #5）；
  - 严禁让 `nib/contracts/workerstate` 或 `nib/worker/gen/workerstate` 导入任何 `sofa/internal/...`（铁律 #2）；
  - 严禁在此片修改 `nib/worker/worker.go`、`handlers.go`、`execute.go`（留给分片 `258`–`259`）；
  - 严禁在日常验证中加 `--force` / `SOFA_TLA_FORCE=1`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/specgen/gen_tla.go` | 第 1839 行 `collectMapSet` 放行 `OpMapDelete`（与 `OpMapSet` 同为 2 参），使有界 `for k := range ctrl.<Map>` 支持 `actorspec.MapDelete` |
| Modify | `nib/specgen/gen_memory_machine_test.go` | 新增 1 条单测验证 `for k := range ctrl.<Map>` 内调用 `actorspec.MapDelete` 在 Go 与 TLA+ 两端均正确生成 |
| Create | `nib/contracts/workerstate/worker_state_spec.go` | `TaskWorkerActor`（`runtime=memory`）有限控制投影 `WorkerStateCtrl`、11 个 `//sofa:rpc` 动作与 6 条 `Inv_*` 安全不变量 |
| Generate | `nib/worker/gen/workerstate/domain_iface.gen.go`、`task_worker_machine.gen.go` | 由 `cmd/sofa-spec-gen --spec nib/contracts/workerstate/worker_state_spec.go --go-out nib/worker/gen/workerstate` 自动生成 |
| Create | `nib/worker/gen/workerstate/service.go` | `type WorkerStateDomain = domain.State`、`WorkerStateLogic`（实现 8 个 4 返回值 + 3 个 3 返回值方法）与薄构造器 `NewMachine` |
| Create | `nib/worker/gen/workerstate/machine_test.go` | 14 条覆盖主流程、错误流程、对抗边缘（`-race` 并发交错）与安全隔离的内存状态机测试 |
| Regenerate | `verification/tla/generated/TaskWorker.tla`、`TaskWorker.cfg`、`proofs.lock.json` | 由 `./scripts/verify-tla.ps1 -UpdateLock` 自动生成并通过 TLC 证明锁入账本 |
| Create | `nib/specgen/formal_worker_state_test.go` | `//go:build formal` 产物一致性 + 正向预算 + 4 条必达负向变异反例测试 |
| Update | `tests/arch/testdata/nib_dependency_snapshot.json` | 纳入 `nib/contracts/workerstate` 与 `nib/worker/gen/workerstate` 依赖快照 |

---

## 3. 保姆级实施步骤与精确契约

### 步骤 3.1：`nib/specgen/gen_tla.go:1839` 放行循环内 `OpMapDelete`

在 `nib/specgen/gen_tla.go:1838-1841` 将：
```go
if st.ContainerOp != OpMapSet {
    return fmt.Errorf("map range body may only call actorspec.MapSet (found %q)", st.ContainerOp)
}
```
改为：
```go
if st.ContainerOp != OpMapSet && st.ContainerOp != OpMapDelete {
    return fmt.Errorf("map range body may only call actorspec.MapSet or actorspec.MapDelete (found %q)", st.ContainerOp)
}
```
*(参数 `st.Args[0]` 为 key、`st.Args[1]` 为 absent 默认值，与 `OpMapSet` 完全同构；TLA+ 函数推导将其设为 `absent` 值，Go 端 `gen_go.go:3050,3156` 自动生成 `actorrt.MapDelete`，彻底实现“TLA+ 逻辑归零 + Go 稀疏删键零泄漏”！)*

### 步骤 3.2：`nib/contracts/workerstate/worker_state_spec.go` 精确规格

1. **头部指令与上界声明**（精确匹配字段名，注意 `MaxActiveCount = 2` 防 F5 截断、`MaxSlotPhase = 2` 对应 `0..2`）：
   ```go
   package workerstate

   import (
       "github.com/lonegunmanb/sofa/nib/actorspec"
       domtypes "github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domain"
   )

   //sofa:actor name=TaskWorker type=TaskWorkerActor package=workerstate domain_type=WorkerStateDomain runtime=memory
   //tla:model_set ProcessIDs = {p1, p2}
   //tla:model_set NewProcessIDs = {p2}
   //tla:model_set Keys = {a1, a2}
   //tla:bound MaxMaxConcurrency = 1
   //tla:bound MaxActiveCount = 2
   //tla:bound MaxSlotPhase = 2
   //tla:bound MaxExecCount = 2
   ```
2. **`WorkerStateCtrl` 有限控制投影**（`SlotPhase` 为 `int` 杜绝 Go 零值 `""` vs `"EMPTY"` 撕裂；`Completed` 为 `map[string]bool` + `CompletedOwner` 锁定轮转隔离；无死字段 `StaleAdmitted`）：
   ```go
   type WorkerStateCtrl struct {
       Initialized    bool              `tla:"kind=Scalar, desc=Whether worker identity and capacity are initialized" json:"initialized"`
       CurrentProcess string            `tla:"kind=Scalar, values={none,p1,p2}, desc=Active process fencing identity" json:"current_process"`
       MaxConcurrency int               `tla:"kind=Scalar, desc=Configured concurrency slot ceiling" json:"max_concurrency"`
       ActiveCount    int               `tla:"kind=Scalar, desc=Current RESERVING plus RUNNING slot count" json:"active_count"`
       SlotPhase      map[string]int    `tla:"kind=Map, elem=Keys, desc=Per-key active slot phase 0 EMPTY 1 RESERVING 2 RUNNING" json:"slot_phase"`
       SlotOwner      map[string]string `tla:"kind=Map, elem=Keys, values={none,p1,p2}, desc=Owning process of active slot" json:"slot_owner"`
       SlotAborted    map[string]bool   `tla:"kind=Map, elem=Keys, desc=Whether active slot was aborted" json:"slot_aborted"`
       SlotPaused     map[string]bool   `tla:"kind=Map, elem=Keys, desc=Whether active slot has pause requested" json:"slot_paused"`
       Completed      map[string]bool   `tla:"kind=Map, elem=Keys, desc=Current process completed dedup ledger" json:"completed"`
       CompletedOwner map[string]string `tla:"kind=Map, elem=Keys, values={none,p1,p2}, desc=Owning process of completed ledger entry" json:"completed_owner"`
       ExecCount      map[string]int    `tla:"kind=Map, elem=Keys, desc=Execution count per key in current process epoch" json:"exec_count"`
   }
   ```
   > **注（与 `dom.Completed` 有界 4096 环形账本的关系）**：`ctrl.Completed`/`CompletedOwner`/`ExecCount` 是单进程生命周期内的稀疏投影，由 `OnSelfFenceRotate` 整体清零；生产侧长期运行的 4096 环形淘汰仍由 `dom.Completed` 权威管理，并在 `OnSelfFenceRotate` 同步重置。
3. **Spec-local Outcome 枚举与 `WorkerStateDomain` 接口**（接口不声明 `Clone()`，与 `registry_spec.go`/`task_spec.go` 一致）：
   - 声明 7 个 spec-local Outcome 枚举（1:1 映射 `domain` 的 `InitOutcome`、`ReserveOutcome`、`CommitOutcome`、`RollbackOutcome`、`ControlOutcome`、`SettleOutcome`、`RotateOutcome`；3 个透传动作无需 `Eval`）；
   - `WorkerStateDomain` 嵌入 `actorspec.Domain`，声明 11 个方法签名：
     - 8 个返回 Outcome：`Init(*domtypes.InitReq) InitOutcome`、`BeginReserve(*domtypes.BeginReserveReq) ReserveOutcome`、`CommitLaunch(*domtypes.CommitLaunchReq) CommitOutcome`、`RollbackReserve(*domtypes.RollbackReserveReq) RollbackOutcome`、`RequestAbort(*domtypes.ControlReq) ControlOutcome`、`RequestPause(*domtypes.ControlReq) ControlOutcome`、`SettleActive(*domtypes.SettleActiveReq) SettleOutcome`、`SelfFenceRotate(*domtypes.SelfFenceRotateReq) RotateOutcome`；
     - 3 个透传返回响应：`CheckPing(*domtypes.CheckPingReq) *domtypes.CheckPingResp`、`RecordPauseCheckpoint(*domtypes.RecordPauseCheckpointReq) *domtypes.RecordPauseCheckpointResp`、`CheckDecisionTarget(*domtypes.DecisionTargetReq) *domtypes.DecisionTargetResp`。
4. **11 个 `//sofa:rpc` 动作精确签名与转移规则**（**全部在 `switch outcome` 内用 `if (...) { ... }` 总投影，绝不在 `switch` 内写 `s.Require`，全部加减写 `x = x + 1` / `x = x - 1`！**）：
   - `//sofa:rpc method=OnInit req=*domtypes.InitReq resp=*domtypes.InitResp`
     - `case InitApplied`: `if !ctrl.Initialized && req.ProcessID != "" && req.MaxConcurrency > 0` -> `ctrl.Initialized = true; ctrl.CurrentProcess = req.ProcessID; ctrl.MaxConcurrency = req.MaxConcurrency; ctrl.ActiveCount = 0`。
     - `case InitRejected`: 空操作。
   - `//sofa:rpc method=OnBeginReserve req=*domtypes.BeginReserveReq resp=*domtypes.BeginReserveResp`
     - `case ReserveAccepted`: `if ctrl.Initialized && req.ProcessID == ctrl.CurrentProcess && req.Key != "" && actorspec.MapGet(ctrl.SlotPhase, req.Key) == 0 && !actorspec.MapGet(ctrl.Completed, req.Key) && ctrl.ActiveCount < ctrl.MaxConcurrency` -> `MapSet(&ctrl.SlotPhase, req.Key, 1)`、`MapSet(&ctrl.SlotOwner, req.Key, req.ProcessID)`、`MapSet(&ctrl.SlotAborted, req.Key, false)`、`MapSet(&ctrl.SlotPaused, req.Key, false)`、`ctrl.ActiveCount = ctrl.ActiveCount + 1`。
     - `case ReserveDuplicate, ReserveStaleProcess, ReserveCapacityFull, ReserveUnsupportedExecutor, ReserveInvalidInput`: 零写入。
   - `//sofa:rpc method=OnCommitLaunch req=*domtypes.CommitLaunchReq resp=*domtypes.CommitLaunchResp`
     - `case CommitAccepted`: `if ctrl.Initialized && req.ProcessID == ctrl.CurrentProcess && actorspec.MapGet(ctrl.SlotPhase, req.Key) == 1 && actorspec.MapGet(ctrl.SlotOwner, req.Key) == req.ProcessID && !actorspec.MapGet(ctrl.SlotAborted, req.Key) && !actorspec.MapGet(ctrl.Completed, req.Key)` -> `MapSet(&ctrl.SlotPhase, req.Key, 2)`、`MapSet(&ctrl.ExecCount, req.Key, actorspec.MapGet(ctrl.ExecCount, req.Key)+1)`。
     - `case CommitAborted`: `if ctrl.Initialized && req.ProcessID == ctrl.CurrentProcess && actorspec.MapGet(ctrl.SlotPhase, req.Key) == 1 && actorspec.MapGet(ctrl.SlotOwner, req.Key) == req.ProcessID && actorspec.MapGet(ctrl.SlotAborted, req.Key) && ctrl.ActiveCount > 0` -> 4 个 `MapDelete`（`SlotPhase->0`, `SlotOwner->"none"`, `SlotAborted->false`, `SlotPaused->false`）+ `ctrl.ActiveCount = ctrl.ActiveCount - 1` + `MapSet(&ctrl.Completed, req.Key, true)` + `MapSet(&ctrl.CompletedOwner, req.Key, req.ProcessID)`（**不递增 `ExecCount`**）。
     - `case CommitFenced, CommitMissing`: 零写入。
   - `//sofa:rpc method=OnRollbackReserve req=*domtypes.RollbackReserveReq resp=*domtypes.RollbackReserveResp`
     - `case RollbackReleased`: `if ctrl.Initialized && req.ProcessID == ctrl.CurrentProcess && actorspec.MapGet(ctrl.SlotPhase, req.Key) == 1 && actorspec.MapGet(ctrl.SlotOwner, req.Key) == req.ProcessID && ctrl.ActiveCount > 0` -> 4 个 `MapDelete` + `ctrl.ActiveCount = ctrl.ActiveCount - 1`（**绝不写 `Completed`**）。
     - `case RollbackIgnored`: 零写入。
   - `//sofa:rpc method=OnRequestAbort req=*domtypes.ControlReq resp=*domtypes.ControlResp`
     - `case ControlMatched`: `if ctrl.Initialized && (req.ProcessID == "" || req.ProcessID == ctrl.CurrentProcess) && req.Key != "" && actorspec.MapGet(ctrl.SlotPhase, req.Key) != 0 && actorspec.MapGet(ctrl.SlotOwner, req.Key) == ctrl.CurrentProcess` -> `MapSet(&ctrl.SlotAborted, req.Key, true)`。
     - 其余枚举值（`ControlNotFound, ControlStaleProcess, ControlRetained, ControlAmbiguous`）：零写入。
   - `//sofa:rpc method=OnRequestPause req=*domtypes.ControlReq resp=*domtypes.ControlResp`
     - `case ControlMatched`: 守卫同 `OnRequestAbort` -> `MapSet(&ctrl.SlotPaused, req.Key, true)`。
     - 其余枚举值：零写入。
   - `//sofa:rpc method=OnSettleActive req=*domtypes.SettleActiveReq resp=*domtypes.SettleActiveResp`
     - `case SettleCompleted`: `if ctrl.Initialized && req.ProcessID == ctrl.CurrentProcess && actorspec.MapGet(ctrl.SlotPhase, req.Key) == 2 && actorspec.MapGet(ctrl.SlotOwner, req.Key) == req.ProcessID && ctrl.ActiveCount > 0` -> 4 个 `MapDelete` + `ctrl.ActiveCount = ctrl.ActiveCount - 1` + `MapSet(&ctrl.Completed, req.Key, true)` + `MapSet(&ctrl.CompletedOwner, req.Key, req.ProcessID)`。
     - `case SettleSuppressed`: 同守卫 -> 4 个 `MapDelete` + `actorspec.MapDelete(&ctrl.ExecCount, req.Key, 0)`（**关键：显式归零允许合法重试不触发正向 `ExecCount=2` 假反例！**）+ `ctrl.ActiveCount = ctrl.ActiveCount - 1`（不写 `Completed`）。
     - `case SettleFenced`: **同进程 `MarkFenced` 同步释放，跨进程迟到 `p1` 零写入！** 守卫同 `SettleSuppressed`（`req.ProcessID == ctrl.CurrentProcess && SlotPhase == 2 && SlotOwner == req.ProcessID && ActiveCount > 0`）-> 4 个 `MapDelete` + `MapDelete(&ctrl.ExecCount, req.Key, 0)` + `ctrl.ActiveCount = ctrl.ActiveCount - 1`（不写 `Completed`）；当 `req.ProcessID != ctrl.CurrentProcess` 时守卫自动为假，绝不触碰 `p2` 同名槽位！
     - `case SettleNotFound`: 零写入。
   - `//sofa:rpc method=OnSelfFenceRotate req=*domtypes.SelfFenceRotateReq resp=*domtypes.SelfFenceRotateResp`
     - `case RotateApplied`: `if ctrl.Initialized && req.NewProcessID != "" && req.NewProcessID != ctrl.CurrentProcess` -> 7 个有界 `for k := range ctrl.<Map>` 分别执行 `MapDelete(&ctrl.SlotPhase, k, 0)`、`MapDelete(&ctrl.SlotOwner, k, "none")`、`MapDelete(&ctrl.SlotAborted, k, false)`、`MapDelete(&ctrl.SlotPaused, k, false)`、`MapDelete(&ctrl.Completed, k, false)`、`MapDelete(&ctrl.CompletedOwner, k, "none")`、`MapDelete(&ctrl.ExecCount, k, 0)` + 置 `ctrl.ActiveCount = 0`、`ctrl.CurrentProcess = req.NewProcessID`。
     - `case RotateRejected`: 零写入。
   - 3 个薄透传动作（均直接调 `dom.*(req)` 返回 `actorspec.DomainResp[T]()`，不增 TLA+ 状态变量）：
     - `//sofa:rpc method=OnCheckPing req=*domtypes.CheckPingReq resp=*domtypes.CheckPingResp`
     - `//sofa:rpc method=OnRecordPauseCheckpoint req=*domtypes.RecordPauseCheckpointReq resp=*domtypes.RecordPauseCheckpointResp`
     - `//sofa:rpc method=OnCheckDecisionTarget req=*domtypes.DecisionTargetReq resp=*domtypes.DecisionTargetResp`
5. **6 条核心安全不变量（逐字落入 `worker_state_spec.go`，全部严格自洽且每条对应至少 1 条精确可达的负向反例！）**：
   ```go
   // 1. Stale or uninitialized process can never hold an active slot.
   func Inv_StaleProcessNeverAdmitted(ctrl *WorkerStateCtrl) bool {
       return actorspec.Implies(ctrl.SlotPhase["a1"] != 0, ctrl.Initialized && ctrl.SlotOwner["a1"] == ctrl.CurrentProcess) &&
           actorspec.Implies(ctrl.SlotPhase["a2"] != 0, ctrl.Initialized && ctrl.SlotOwner["a2"] == ctrl.CurrentProcess)
   }

   // 2. Every attempt executes at most once per process epoch across active & completed retries.
   func Inv_AtMostOncePerProcessAttempt(ctrl *WorkerStateCtrl) bool {
       return ctrl.ExecCount["a1"] <= 1 && ctrl.ExecCount["a2"] <= 1
   }

   // 3. Active slot count never exceeds dynamic MaxConcurrency and matches live slots.
   func Inv_CapacityNeverExceeded(ctrl *WorkerStateCtrl) bool {
       return ctrl.ActiveCount <= ctrl.MaxConcurrency &&
           actorspec.Implies(ctrl.SlotPhase["a1"] != 0 && ctrl.SlotPhase["a2"] != 0, ctrl.ActiveCount == 2) &&
           actorspec.Implies(ctrl.SlotPhase["a1"] != 0 && ctrl.SlotPhase["a2"] == 0, ctrl.ActiveCount == 1) &&
           actorspec.Implies(ctrl.SlotPhase["a1"] == 0 && ctrl.SlotPhase["a2"] != 0, ctrl.ActiveCount == 1) &&
           actorspec.Implies(ctrl.SlotPhase["a1"] == 0 && ctrl.SlotPhase["a2"] == 0, ctrl.ActiveCount == 0)
   }

   // 4. Uninitialized worker holds zero state; RESERVING slot cannot already be completed.
   func Inv_FencedOrRolledBackNeverCompletes(ctrl *WorkerStateCtrl) bool {
       return actorspec.Implies(!ctrl.Initialized,
           ctrl.ActiveCount == 0 && !ctrl.Completed["a1"] && !ctrl.Completed["a2"] &&
               ctrl.CompletedOwner["a1"] == "none" && ctrl.CompletedOwner["a2"] == "none" &&
               ctrl.ExecCount["a1"] == 0 && ctrl.ExecCount["a2"] == 0) &&
           actorspec.Implies(ctrl.SlotPhase["a1"] == 1, !ctrl.Completed["a1"]) &&
           actorspec.Implies(ctrl.SlotPhase["a2"] == 1, !ctrl.Completed["a2"])
   }

   // 5. A key cannot simultaneously occupy an active slot and reside in the current process completed ledger.
   func Inv_ActiveDisjointFromCompleted(ctrl *WorkerStateCtrl) bool {
       return actorspec.Implies(ctrl.SlotPhase["a1"] != 0, !ctrl.Completed["a1"]) &&
           actorspec.Implies(ctrl.SlotPhase["a2"] != 0, !ctrl.Completed["a2"])
   }

   // 6. EMPTY slots have cleared owner/flags, and Completed entries belong strictly to CurrentProcess.
   func Inv_RotatedProcessIsolated(ctrl *WorkerStateCtrl) bool {
       return actorspec.Implies(ctrl.SlotPhase["a1"] == 0,
           ctrl.SlotOwner["a1"] == "none" && !ctrl.SlotAborted["a1"] && !ctrl.SlotPaused["a1"]) &&
           actorspec.Implies(ctrl.SlotPhase["a2"] == 0,
               ctrl.SlotOwner["a2"] == "none" && !ctrl.SlotAborted["a2"] && !ctrl.SlotPaused["a2"]) &&
           actorspec.Implies(ctrl.Completed["a1"], ctrl.Initialized && ctrl.CompletedOwner["a1"] == ctrl.CurrentProcess) &&
           actorspec.Implies(!ctrl.Completed["a1"], ctrl.CompletedOwner["a1"] == "none") &&
           actorspec.Implies(ctrl.Completed["a2"], ctrl.Initialized && ctrl.CompletedOwner["a2"] == ctrl.CurrentProcess) &&
           actorspec.Implies(!ctrl.Completed["a2"], ctrl.CompletedOwner["a2"] == "none")
   }
   ```

### 步骤 3.3：`nib/worker/gen/workerstate/service.go` 薄适配层

1. **`type WorkerStateDomain = domain.State`**（必须带 `=` 号作为类型别名，使 `actorrt.CloneDomain` 命中零反射 `domain.State.Clone()`！）；
2. `type WorkerStateLogic struct{}`（零可变字段，满足 `var _ WorkerStateDomainLogic = (*WorkerStateLogic)(nil)`）：
   - **8 个带 `Eval` 的 4 返回值方法**（`Init`、`BeginReserve`、`CommitLaunch`、`RollbackReserve`、`RequestAbort`、`RequestPause`、`SettleActive`、`SelfFenceRotate`）：返回 `(WorkerStateDomain, <X>Outcome, *domain.<X>Resp, error)`；其中 `BeginReserve` 与 `RequestAbort`/`RequestPause` 入口先 `req.Key = ""` 清零，调完 `domain.*` 后分别回填 `req.Key = resp.Key` / `req.Key = resp.MatchedKey`；
   - **3 个透传的 3 返回值方法**（`CheckPing`、`RecordPauseCheckpoint`、`CheckDecisionTarget`）：返回 `(WorkerStateDomain, *domain.<X>Resp, error)`；
3. 薄构造器 `NewMachine(processID string, maxConcurrency, ledgerLimit int) (*TaskWorkerActor, error)`：
   - 调用生成的 `NewTaskWorkerActor(turnrt.Config[WorkerStateCtrl, WorkerStateDomain]{MachineType: "TaskWorkerActor", MachineID: processID}, &WorkerStateLogic{})`；
   - 立即调用 `resp, err := actor.OnInit(context.Background(), &domain.InitReq{ProcessID: processID, MaxConcurrency: maxConcurrency, LedgerLimit: ledgerLimit})`；
   - 若 `err != nil || resp == nil || resp.Outcome != domain.InitApplied`，调用 `actor.Close()` 并返回明确错误（确保绝不泄漏 goroutine 或产出未初始化机器）。

### 步骤 3.4：生成代码、TLC 证明与更新依赖快照命令

```powershell
# 1. 验证 gen_tla.go 1 行修改与 specgen 全量单测
go test -race -count=1 ./nib/specgen/...

# 2. 静态检查规格语法 [SPEC001]-[SPEC008]
go run ./cmd/sofa-spec-gen --spec nib/contracts/workerstate/worker_state_spec.go --check

# 3. 生成 nib/worker/gen/workerstate/{domain_iface.gen.go, task_worker_machine.gen.go}
go run ./cmd/sofa-spec-gen --spec nib/contracts/workerstate/worker_state_spec.go --go-out nib/worker/gen/workerstate

# 4. 增量 TLC 验证并刷入 proofs.lock.json（严禁加 -Force！）
./scripts/verify-tla.ps1 -UpdateLock
# 确认 TaskWorker exit=0 且 distinct_states <= 100,000（实测约 ~115 状态，<2s）

# 5. 更新 nib 依赖快照并验证架构边界
go test ./tests/arch -run TestNibDependencyGraphSnapshot -update
go test ./tests/arch/... -count=1

# 6. 运行负向变异测试与状态机单测
go test -tags formal ./nib/specgen/... -run TestFormalWorkerState -count=1 -v
go test -race -count=1 ./nib/worker/gen/workerstate/...
```

---

## 4. 绵密四维测试用例设计（全部必写，缺一不可）

### 4.1 形式化正负向变异测试（`nib/specgen/formal_worker_state_test.go`，`//go:build formal`）

| 编号 | 测试名 | 类型 | 精确构造 / 内存变异动作 | 精确断言 |
| :-: | :--- | :---: | :--- | :--- |
| **F1** | `TestFormalWorkerState_GeneratedArtifactsMatchSpec` | 一致性 | 内存重生成 `TaskWorker.{tla,cfg}` 并与 `verification/tla/generated/` 逐字节比对 | 字节完全一致；漂移即失败 |
| **F2** | `TestFormalWorkerState_PositiveAndStateBudget` | 正向 + 防爆炸 | 对正版 `TaskWorker.{tla,cfg}` 运行真实 TLC | `ExitCode == 0`、`0 < DistinctStates <= 100000` |
| **F3** | `TestFormalWorkerState_NegControl_StaleProcessAdmittedOnReserve` | 负向变异 1（TOCTOU 过期进程接单） | 变异 TLA+：`OnBeginReserve` 去掉 `req_process_id = state.current_process` 守卫（允许过期进程 `p2` 在 `current_process = "p1"` 时预留槽位并写入 `slot_owner["a1"] = "p2"`） | `ExitCode != 0` 且输出精确包含 `Invariant Inv_StaleProcessNeverAdmitted is violated` |
| **F4** | `TestFormalWorkerState_NegControl_MissingCompletedLedgerAllowsReexec` | 负向变异 2（Issue #84 bug #2） | 变异 TLA+：`OnSettleActive(SettleCompleted)` 去掉写入 `completed[req_key] = TRUE`（及 `completed_owner`），模拟任务快速完成后未记入去重账本导致延迟重试二次执行 | `ExitCode != 0` 且输出精确包含 `Invariant Inv_AtMostOncePerProcessAttempt is violated` |
| **F5** | `TestFormalWorkerState_NegControl_SkipCapacityCheckOnReserve` | 负向变异 3（容量超卖） | 变异 TLA+：`OnBeginReserve` 去掉 `state.active_count < state.max_concurrency` 守卫（在 `MaxActiveCount = 2` 下允许 `active_count` 涨到 `2 > max_concurrency = 1`） | `ExitCode != 0` 且输出精确包含 `Invariant Inv_CapacityNeverExceeded is violated` |
| **F6** | `TestFormalWorkerState_NegControl_RotationForgetsToClearCompleted` | 负向变异 4（跨进程账本污染） | 变异 TLA+：`OnSelfFenceRotate` 去掉清空 `completed` 与 `completed_owner` 的更新（令 `p1` 已完成条目残留至 `p2`） | `ExitCode != 0` 且输出精确包含 `Invariant Inv_RotatedProcessIsolated is violated` |

### 4.2 内存状态机四维单元测试（`nib/worker/gen/workerstate/machine_test.go`，全部 14 条必写）

#### A. 主流程（Happy Path）
1. **`TestMachine_DynamicConcurrencyAboveOneWorksInProduction`**：用 `NewMachine("uuid-p1", 4, 0)` 并发预留并提交 4 个不同任务（验证生产 Go 彻底忽略 `//tla:bound MaxMaxConcurrency = 1`！），第 5 个返回 `resp.Outcome == domain.ReserveCapacityFull` 且 `ctrl.ActiveCount == 4`。
2. **`TestMachine_TwoPhaseReserveCommitSettleAndCompletedDedup`**：完整跑通 `OnBeginReserve` -> `OnCommitLaunch` -> `OnSettleActive`（`SettleCompleted`）-> 重放 `OnBeginReserve` 返回 `resp.Outcome == domain.ReserveDuplicate, Duplicate=true` 且 `ctrl.ActiveCount == 0`、`ctrl.Completed[key] == true`。
3. **`TestMachine_SelfFenceRotateClearsCtrlAndDomainAtomically`**：`p1` 持有 2 个活跃任务与 1 个已完成记录 -> `OnSelfFenceRotate("uuid-p2")` -> 断言 `Snapshot()` 的 `ctrl` 与 `dom` 中 `CurrentProcess == "uuid-p2"`、`ActiveCount == 0`、`len(ctrl.SlotPhase) == 0`、`len(ctrl.SlotOwner) == 0`、`len(ctrl.Completed) == 0`、`len(ctrl.CompletedOwner) == 0`、`len(ctrl.ExecCount) == 0`（零残留键，验证循环内 `MapDelete` 零泄漏！）。
4. **`TestMachine_PauseCheckpointAndRetainedHandoffViaMachine`**：经 `OnRequestPause` -> `OnRecordPauseCheckpoint(accepted=true)` -> `OnSettleActive` -> 重放 `OnRequestPause` 返回 `resp.Outcome == domain.ControlRetained`（`200`）；`Close()` 幂等退出无 goroutine 泄漏。

#### B. 典型错误流程（Typical Error Flows）
5. **`TestMachine_NewMachineRejectsInvalidInitArgs`**：空 `processID` 或 `maxConcurrency <= 0` -> 返回错误且无后台 goroutine 泄漏。
6. **`TestMachine_RollbackAndSuppressedSettleAllowCleanRetry`**：
   - 子用例 (a)：`OnBeginReserve`（满容 1）-> `OnRollbackReserve` -> `ctrl.ActiveCount == 0` 且立即重试 `OnBeginReserve` 成功；
   - 子用例 (b)：`OnBeginReserve` -> `OnCommitLaunch` -> `OnSettleActive(SuppressCompletion: true)` -> 断言 `ctrl.ExecCount` 对应键已删且再次 `OnBeginReserve` -> `OnCommitLaunch` 成功且 `ctrl.ExecCount[key] == 1`；
   - 子用例 (c)：同进程 `OnSettleActive(MarkFenced: true)` -> 断言 `resp.Outcome == domain.SettleFenced` 且 `ctrl.ActiveCount == 0`、`dom.Active` 同步清空（绝不失步！）。
7. **`TestMachine_NilRequestAndClosedMachineReturnError`**：`Close()` 后再调 `OnBeginReserve`/`OnCheckPing` 返回 `turnrt.ErrClosed`；nil 请求返回错误且零 panic。

#### C. 对抗性边缘情况（Adversarial Edge Cases）
8. **`TestMachine_ConcurrentStartAndSelfFenceRace`（`-race` 压测）**：启动 16 个 goroutine 并发执行同一租约的 `OnBeginReserve`/`OnCommitLaunch`/`OnRollbackReserve`，同时另起 goroutine 触发 `OnSelfFenceRotate` 轮转 10 次 -> 断言 `-race` 零数据竞争、任意时刻 `ctrl.ActiveCount == len(dom.Active) <= MaxConcurrency`、每个进程世代内同租约至多 1 次 `CommitAccepted`！
9. **`TestMachine_ConcurrentPauseAbortCommitInterleaving`（`-race` 压测）**：`OnBeginReserve` 期间并发触发 `OnRequestPause`、`OnRequestAbort` 与 `OnCommitLaunch` -> 断言绝不出现既 `CommitAccepted` 又留存 `409` 的分裂态，且 `ctrl` 与 `dom` 保持一致。
10. **`TestMachine_LateOldProcessSettleAfterRotationPreservesNewProcessSlot`**：`p1` 启动 `l1` -> `OnSelfFenceRotate("p2")` -> `p2` 启动同名 `l1` -> 迟到 `OnSettleActive("p1", key)` 返回 `resp.Outcome == domain.SettleFenced`，`p2` 的 `ctrl.SlotPhase[key] == 2`（`RUNNING`）与 `dom.Active[key]` 毫发无损。
11. **`TestMachine_SnapshotIsolationPreventsExternalMutation`**：通过 `Snapshot()` 取出 `(ctrl, dom)` 后外部篡改其 map，再次 `Snapshot()` 断言内部状态零污染（间接验证 `WorkerStateDomain = domain.State` 走了 `State.Clone()`）。

#### D. 安全与隔离场景（Security & Isolation）
12. **`TestMachine_StaleAndEmptyProcessIDParityAcrossAllEndpoints`**：
    - 轮转至 `p2` 后，用旧 `"p1"` 打全部 9 个非 `Init`/`Rotate` 端点 -> 全部拒止且 `ctrl`/`dom` 零改动；
    - 用空 `""` 打 5 个强围栏租约端点（`OnBeginReserve`、`OnCommitLaunch`、`OnRollbackReserve`、`OnRecordPauseCheckpoint`、`OnSettleActive`）-> 全部拒止；
    - 用空 `""` 打已初始化 `p2` 的 4 个控制/Ping 端点（`OnCheckPing`、`OnRequestAbort`、`OnRequestPause`、`OnCheckDecisionTarget`）-> 按既有 `nib/worker/handlers.go` 契约合法放行，且 `ctrl` 与 `dom` 同步更新无漂移！
13. **`TestMachine_SequentialRequestReuseCannotSmuggleStaleKey`**：顺序复用同一个 `&domain.BeginReserveReq` / `&domain.ControlReq` 指针（带着上一次回填的 `Key`）发起失败或不同任务请求，断言 `service.go` 入口清零 `req.Key = ""` 生效，绝不误伤上一任务槽位。
14. **`TestMachine_WithTLATraceSerializationCompatibility`**：验证 `json.Marshal` 对任意中间态 `Snapshot()` 的 `ctrl` 与 `dom` 均返回 `nil` error，确保 `-tags with_tla` 下审计追踪日志完整不丢失。

---

## 5. 验收门禁清单（全部全绿方可提交本片）

1. `go test -race -count=1 ./nib/specgen/...` 全绿（含新增循环内 `MapDelete` 单测）；
2. `go run ./cmd/sofa-spec-gen --spec nib/contracts/workerstate/worker_state_spec.go --check` 全绿；
3. `go run ./cmd/hookspurity ./nib/...` 与 `go run ./cmd/nibboundary ./nib/...` 全绿；
4. `go test -race -count=1 ./nib/worker/gen/workerstate/...` 全绿（14 条状态机测试 + 22 条纯域测试）；
5. `go test -tags formal ./nib/specgen/... -run TestFormalWorkerState -count=1 -v` 全绿（F1–F6 含 4 条必达负向反例全绿）；
6. `./scripts/verify-tla.ps1`（默认 `--check-lock`，**不加 `-Force`**）全绿且 `TaskWorker` 在 `proofs.lock.json` 中 `distinct_states <= 100,000`；
7. `go test -count=1 ./tests/arch/...` 与 `go run ./scripts/check-go-quality.go` 全绿。
