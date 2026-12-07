# 分片 128：里程碑 M2a —— `ProcessRegistryActor` 多机规格建模、`wontonsched` 纯度封装与替换闭环

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [model-driven-actor-codegen-design.md](./model-driven-actor-codegen-design.md) §3、§4、§5。
> **前置依赖**：`122`（`hookspurity`）、`125`（Go 生成器）、`126`（TLA+ 生成器与容器化 TLC 执行器）。

---

## 1. 目标与严格保护红线

本分片完成阶段九第二个复杂生产试点 —— **`ProcessRegistryActor`（`internal/actor/registry`）** 的双端代码生成迁移与安全/活性（Safety + Liveness）形式化验证：

1. **`wontonsched` 源码零改动红线（NON-NEGOTIABLE）**：
   - `internal/third_party/wontonsched/` 下任何源码与测试 **一行不许改**；
   - `internal/actor/registry/domain` 直接 `import "github.com/lonegunmanb/sofa/internal/third_party/wontonsched"` 复用 `binpack`/`spread` 打分、`NodeDeviceGroup` 设备账本、`constraint`/`affinity` 过滤与软 GPU 保护逻辑。
2. **对外接口 100% 兼容**：
   - `package registry` 保留全部导出常量、类型与方法签名：`ActorType = "ProcessRegistryActor"`、`GlobalActorID = "global"`、`Options`、`NewProcessRegistryActor(opts Options) *ProcessRegistryActor`、`RegisterProcess`、`Heartbeat`、`ReportSuspect`、`ClaimSlot`、`ReleaseSlot`、`ListProcesses`、`ReportProbeResults`、`AckOutbox`、`ReminderCall`、`PendingDeadMessageID`。
   - 未列入本阶段的 `RunActor`、`NodeActor`、`ConfigActor`、`OperatorActor`、`MCPEventJournalActor` 及 `internal/cli/server_cmd.go` **一行不许改**。
3. **一刀切切换至 `actorrt.PersistedEnvelope`**：
   - 废除原手工 `"process_registry_v1"` 状态键读写，统一使用 `actorrt.KeyActorEnvelope`（`"sofa:actor:envelope"`）；
   - 同步更新 `internal/actor/registry/registry_test.go` 中原第 809、959、1633 行直接读写 `"process_registry_v1"` 的单测构造逻辑为新 `PersistedEnvelope` 格式，不保留历史格式迁移代码。

---

## 2. 精确文件清单

| 操作 | 相对路径 | 包名 | 职责说明 |
| :---: | :--- | :--- | :--- |
| Create | `contracts/actors/registry_spec.go` | `actors` | 多机器池控制态规格、`ProbeNonce` 防重计、防饿死排空锁及 Safety/Liveness 断言 |
| Create | `internal/actor/registry/domain/state.go` | `domain` | `RegistryDomain` 状态定义（完整进程表、租约详情、硬件/GPU 拓扑、`PendingQueue`、`Clone()`） |
| Create | `internal/actor/registry/domain/scheduler.go` | `domain` | 剥离 Dapr 后的 `wontonsched` 放置调度、心跳/探测状态转移与排空预留纯计算（0 告警通过 `hookspurity`） |
| Generate | `internal/actor/registry/domain_iface.gen.go` | `registry` | 生成的 `RegistryCtrl`、结果枚举、`RegistryDomainLogic` 与 `RegistryEffects` 接口 |
| Generate | `internal/actor/registry/registry_actor.gen.go` | `registry` | 生成的 `ProcessRegistryActor` 生产状态机代码 |
| Create | `internal/actor/registry/effects.go` | `registry` | 薄外部适配器：桥接 `Options.ProbeDispatcher` / `Prober` 锁外 Ping 探测、`RelayPublisher` 与旧 `DeadNotifier` 测试回环 |
| Modify | `internal/actor/registry/actor.go`、`scheduler.go`、`types.go` | `registry` | 保留对外 `Options`、`NewProcessRegistryActor` 与类型导出，移除已被 `.gen.go` 与 `domain/` 接管的手写持久化与锁逻辑 |
| Modify | `internal/actor/registry/registry_test.go` | `registry_test` | 更新 3 处旧键名存档夹具，新增 `BranchRequire` 超卖防火墙与 `MemHarness` 钝化测试 |
| Create | `internal/actor/registry/formal_tlc_test.go` | `registry_test` | `//go:build formal`：运行容器化 TLC 验证 `ProcessRegistry.tla`（含 `Live_DrainEventuallyClears` 活性检验） |
| Generate | `verification/tla/generated/ProcessRegistry.tla`、`.cfg` | TLA+ | 生成的多机器池形式化模型与配置 |

---

## 3. 保姆级多机器池控制态与规格设计（`contracts/actors/registry_spec.go`）

### 3.1 模型规模控制（确保 TLC 秒级跑完！）

为兼顾多机掉线隔离与秒级验证速度，模型常量严格设为：
- `//tla:model_set Workers = {w1, w2}`
- `//tla:model_set Leases  = {l1, l2}`
- `const MaxSlots int = 1`（2 台机器共 2 个并发坑位，足以完整触发满载、单机死机驱逐与跨机排空等待，且状态数控制在 $10^4 \sim 10^5$ 级！）
- `const MaxNonce uint64 = 2`、`const MaxDrainEpoch uint64 = 2`

### 3.2 `RegistryCtrl` 控制态字段定义

```go
type RegistryCtrl struct {
    WorkerStatus map[string]string `json:"worker_status" tla:"domain=[Workers -> {\"NONE\", \"HEALTHY\", \"SUSPECT\", \"DEAD\"}],init=[w \\in Workers |-> \"NONE\"]"`
    WorkerSlots  map[string]int    `json:"worker_slots" tla:"domain=[Workers -> 0..MaxSlots],init=[w \\in Workers |-> 0]"`
    ProbeNonce   map[string]uint64 `json:"probe_nonce" tla:"domain=[Workers -> 0..MaxNonce],init=[w \\in Workers |-> 0]"`
    LeaseWorker  map[string]string `json:"lease_worker" tla:"domain=[Leases -> Workers \\cup {\"none\"}],init=[l \\in Leases |-> \"none\"]"`
    DrainPhase   string            `json:"drain_phase" tla:"domain={\"IDLE\", \"RESERVED\"},init=\"IDLE\""`
    DrainWorker  string            `json:"drain_worker" tla:"domain=Workers \\cup {\"none\"},init=\"none\""`
    DrainEpoch   uint64            `json:"drain_epoch" tla:"domain=0..MaxDrainEpoch,init=0"`
}
```
*(注：真实运行时 Go `map[string]...` 天然支持任意数量动态注册的 `ProcessID` 和 `LeaseID`，只需在读取不存在的 key 时按默认值 `"NONE"` / `0` / `"none"` 解释即可，100% 兼容线上任意多 Worker 规模！)*

### 3.3 关键动作与 `BranchRequire` 双向契约防火墙

1. **`OnRegisterProcess` & `OnHeartbeat`**：
   - `RegisterProcess`：将目标 `WorkerStatus[w]` 置 `"HEALTHY"`；若此前为 `"DEAD"` 或重注册清理旧槽位，同步清理残留并推进 `ProbeNonce[w]`。
   - `Heartbeat`：若 `WorkerStatus[w] == "DEAD"`，返回 `HeartbeatFenceRequired`（控制态不变，通知僵尸 Worker 自杀隔离！）；若为 `"HEALTHY"` 或 `"SUSPECT"`，置 `WorkerStatus[w] = "HEALTHY"` 且递增 `ProbeNonce[w]`（使在途过期 Ping 结果失效！）。
2. **`OnClaimSlot`（核心调度入口，封装 `wontonsched` 四种 `Outcome`）**：
   - `case ClaimIdempotentExisting:` `s.BranchRequire(actorspec.MapGet(ctrl.LeaseWorker, req.LeaseID) != "none")` → 幂等返回已有租约，控制态不变；
   - `case ClaimGranted:`
     - **核心防超卖防火墙**：
       ```go
       s.BranchRequire(
           actorspec.MapGet(ctrl.LeaseWorker, req.LeaseID) == "none" &&
           actorspec.MapGet(ctrl.WorkerStatus, outWorker) == "HEALTHY" &&
           actorspec.MapGet(ctrl.WorkerSlots, outWorker) < MaxSlots,
       )
       ```
       （注意：生产生成代码中 `MaxSlots` 映射为该 Worker 在 `Domain` 中的 `MaxConcurrency` 或通过 `ctrl` 槽位上界校验，一旦 `wontonsched` 包装层出现满载误批或把任务分给 `SUSPECT`/`DEAD` 机器，运行时当场抛出 `actorrt.ErrBranchContractViolation` 拒绝写盘！）
     - 更新 `MapSet(&ctrl.LeaseWorker, req.LeaseID, outWorker)`、`MapSet(&ctrl.WorkerSlots, outWorker, slots + 1)`；若此次分配兑现了当前排空预留，同步复位 `ctrl.DrainPhase = "IDLE"`、`ctrl.DrainWorker = "none"`。
   - `case ClaimDrainReserved:`
     - `s.BranchRequire(ctrl.DrainPhase == "IDLE" && actorspec.MapGet(ctrl.WorkerStatus, outWorker) == "HEALTHY" && ctrl.DrainEpoch < MaxDrainEpoch)`
     - 置 `ctrl.DrainPhase = "RESERVED"`、`ctrl.DrainWorker = outWorker`、`ctrl.DrainEpoch = ctrl.DrainEpoch + 1`。
   - `case ClaimQueuedOrRejected:` 控制态不变。
3. **`OnReleaseSlot`**：
   - 若 `w := MapGet(ctrl.LeaseWorker, req.LeaseID); w != "none"`：要求 `MapGet(ctrl.WorkerSlots, w) > 0`，置 `LeaseWorker[l] = "none"`、`WorkerSlots[w] = slots - 1`；若释放了持有排空预留的等待请求，同步复位 `DrainPhase = "IDLE"`、`DrainWorker = "none"`。
4. **`OnReminder_LivenessSweep` & `OnReportProbeResults`（世代隔离与死机驱逐）**：
   - 周期扫描：超时静默机器转为 `"SUSPECT"` 并递增 `ProbeNonce[w]`，锁外通过尾调用 `ext.DispatchProbes(...)` 异步发起 Ping；若 `DrainPhase == "RESERVED"` 超时到期，复位 `DrainPhase = "IDLE"` 与 `DrainWorker = "none"`！
   - `OnReportProbeResults`：**严格校验 `req.ProbeNonce == MapGet(ctrl.ProbeNonce, w)`**！过期探测回包直接忽略；达到 `DeadThreshold` 转 `"DEAD"` 时，将该机器名下所有 `LeaseWorker[l] == w` 清为 `"none"`、`WorkerSlots[w] = 0`（若 `DrainWorker == w` 同步复位 `DrainPhase = "IDLE"`），并为每条被驱逐租约调用 `s.Emit("REGISTRY_TO_OWNER", ...)` 发出持久化 `OnWorkerDead` 通知！

### 3.4 必检安全与活性断言

1. **`Inv_NoOversubscription`（Safety）**：所有机器 `WorkerSlots[w] <= MaxSlots` 且等于当前归属该机器的活跃租约数。
2. **`Inv_DeadWorkerZeroLoad`（Safety）**：凡 `WorkerStatus[w] == "DEAD"` 的机器，`WorkerSlots[w] == 0` 且不存在指向 `w` 的活跃租约，且 `DrainWorker != w`。
3. **`Inv_ConsistentDrainHolder`（Safety）**：`(ctrl.DrainPhase == "RESERVED") == (ctrl.DrainWorker != "none")`。
4. **`Live_DrainEventuallyClears`（Liveness，配 `WF_vars`）**：一旦进入 `ctrl.DrainPhase == "RESERVED"`，在槽位释放或排空超时扫描推进下，最终必然回到 `ctrl.DrainPhase == "IDLE"`（证明防饿死排空锁绝不会永久死锁集群！）。

---

## 4. 下游 Agent 防踩坑清单

1. **`domain/scheduler.go` 纯度合规要点**：
   - 原 `internal/actor/registry/actor.go` 中使用 `a.now()` 调系统时钟、使用 `uuid.NewString()` 生成 `LeaseID` —— 迁入 `domain/` 后，**必须改为由外层请求入口传入 `now time.Time` 和预分配的候选 `candidateLeaseID string`**，否则必败于 `hookspurity` `HP002`/`HP004`！
   - `domain.Scheduler` 结构体可以保留构造期只读配置字段（如 `alg wontonsched.ScoringStrategy`、`suspectTimeout time.Duration`、`deadThreshold int`），但绝不能在方法内修改 `s.xxx`（`HP005`）！

---

## 5. 强制验收门禁命令

```powershell
# 1. 双端代码生成与零手改校验
go run ./cmd/sofa-spec-gen --spec contracts/actors/registry_spec.go --go-out internal/actor/registry --tla-out verification/tla/generated/ProcessRegistry
gofmt -w ./contracts/actors ./internal/actor/registry

# 2. wontonsched 零改动红线检查 + 领域包纯度检查
git diff --exit-code internal/third_party/wontonsched/
go run ./cmd/hookspurity ./internal/actor/...

# 3. 全仓单元与竞态回归测试
go vet ./...
go test -v -race ./internal/actor/registry/... -count=1
go test -v -tags with_tla ./internal/actor/registry/... -count=1
go test ./... -count=1

# 4. 容器化 TLC 检验（Safety + Live_DrainEventuallyClears 活性全绿）
go test -v -tags formal ./internal/actor/registry/... -count=1
```
