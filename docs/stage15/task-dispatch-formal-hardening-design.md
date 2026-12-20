# 阶段十五（Stage 15）总体架构设计：`TaskActor` 与任务分配核心并发协议形式化封锁

> **一句话定位**：用形式化方法（受限 Go 规格 -> `sofa-spec-gen` 双端生成 -> 容器化 TLC 穷举 -> 负向变异反例 -> 生产同源绑定）把 `ProcessRegistryActor`、`TaskActor` 与 `TaskWorker` 在任务分配、幽灵槽位、进程轮转 Fencing、幂等去重、协作暂停、人机决策与终态收口上最容易出并发/时序/安全缺陷的协议面彻底覆盖并锁死，同时通过**正交双 Actor 因子分解**与**有限抽象预算**严防 TLC 状态空间组合爆炸。

---

## 1. 背景与待封锁的四类真实故障面

近期运行与 QC 审查（GitHub Issue `#84` 与 Issue `#137` / `#138`）集中暴露了两类高危分布式协议与并发盲区：

### 1.1 盲区一：幽灵槽位与跨世代重放饿死（Issue `#137` / `#138`）
- **根因**：同一 `(RunID, NodeAddr)` 的任务已经推进到更高世代 `g6` 并成功进入 `ActiveLeases`（离开 `PendingQueue`）后，网络延迟或旧 Dapr reminder 仍把旧世代 `g3` 的 `ClaimSlot` 重放进 `ProcessRegistryActor`。若 `ProcessRegistryActor` 未把 `g3` 与 `ActiveLeases` 中的 `g6` 做同 owner 世代比对，就会把过期的 `g3` 重新塞进 `PendingQueue` 并占据全局唯一的 `ActiveDrain` 预留位；结果即便集群存在空闲槽位，其他正常排队任务（例如 `#138`）也会被这个永远不会再获批的“幽灵 `ActiveDrain`”永久阻塞在 `QUEUED_SLOT`。
- **现有模型缺口**：
  1. 单机模型 `contracts/actors/registry_spec.go`（`ProcessRegistry.tla`）目前只有 `ClaimHeld` 与 `DrainHolder`，**既未投影同 owner 的活跃/排队世代关系，也未约束 `DrainHolder` 不得被同 owner 更高世代覆盖**；仅有 `Inv_DrainHolderNotLeased`（同 key 互斥），无法抓出“`g6` 已进入 `ActiveLeases`，而同 `(RunID, NodeAddr)` 的 `g3` 滞留在 `PendingQueue` 或 `ActiveDrain`”的跨世代幽灵缺陷；同时 `nib/actor/gen/registry/logic.go:234,247` 在 retarget 路径覆写 `req.LeaseKey = dom.ActiveDrain.LeaseKey`，丢失原始被拒绝/释放的 key。
  2. 组合模型 `TaskRegistryCluster`（`nib/specgen/gen_compose_template.go` -> `TaskRegistryCluster.tla`）目前存在四个缺口：
     - `NetworkReplayClaim` 要求 `c \in release_acked`，**未放开“`c2 (g6)` 已拿到 `ActiveLease` 后，网络/旧 reminder 仍重放未关闭的 `ClaimRequest(c1=g3)`”这条边**（对应 `#137` QC 第 2 轮提示）；
     - `RegistryReserveClaim(c, w)` 未校验 `w \in FreeWorkers` 且未体现 `drain_holder` 对无关任务 `c3` 的真实阻塞，因此既不能验证“无关任务 `c3` 不被幽灵 `ActiveDrain` 永久饿死”，又令 `reserved` 出现跨任务双订同一 worker 的冗余状态（导致现有状态数高达 `1,336,435`）；
     - 现有 `RegistryPromoteQueued`/`RegistryCloseQueued` 在清空 `drain_holder` 时直接置 `NONE`，若 `queued` 中存在多个合法任务（如 `{c2, c3}`），会直接违背 `ClusterInv_DrainOwnership` 并卡死队列尾部的 `c3`；
     - 现有 `Spec` 对外部动作 `TaskCancel`/`TaskPause` 施加了 `WF_vars`，会导致任何反饿死活性属性在有 bug 的模型上因强制取消 `c3` 而**空洞通过（Vacuous Liveness）**。

### 1.2 盲区二：`TaskWorker` 接单 / Fencing / 幂等去重 TOCTOU 与二次执行（Issue `#84` 目标 1）
- **根因**：
  1. `nib/worker/handlers.go` 的控制面端点（`handleStartTask`、`handleAbortTask`、`handlePauseTask`、`handleEnqueueDecision`、`handlePing`）存在**锁外读 `w.ProcessID()` 再进锁操作**的 TOCTOU 窗口，与 `selfFence` 轮转 `processID` 交错时可能放行过期 `process_id`、把控制信号打到新旧错误任务或泄露密钥/LLM Proxy；
  2. `handleStartTask` 在 `precheckReservation`（锁 1）-> `resolveSecrets`（锁外 I/O）-> `commitReservation`（锁 2）-> `attachLLMProxy`（锁外 I/O + 锁 3）-> `lookupActive`（锁 4）-> `go w.runTask` 之间存在多段非原子缝隙，并发重复 `start_task` 可双双通过 `precheckReservation` 重复解析密钥或与 `selfFence`/`abort_task`/`pause_task` 交错；
  3. 活跃集合 `active`、有界完成去重账本 `completed`（`assignments.go`）与暂停握手账本 `pauseHandoffs`（`pause_handoff.go`）均为手写 Go 状态机，未纳入 `hookspurity` 纯度门禁与 TLA+ 形式化证明。

### 1.3 盲区三：`TaskActor × TaskWorker` 跨 Actor 执行围栏、暂停/恢复与终态保护（Issue `#84` 目标 2）
- **根因**：`TaskActor` 目前仅有单机模型 `Task.tla`（879 状态）以及面向控制器/注册表的双机模型，**从未与 `TaskWorker` 组合验证**下列高频高危跨进程乱序场景：
  1. **派发与重试 Fencing**：`BindLease` -> `StartTask` 超时重传（在途重复或快速完成后重复）-> `SelfFenceAndRotate` / `WorkerDead` 回收 -> 新 `attempt` (`a2`) 派发期间，旧 `attempt` (`a1`) 延迟上报 `StartExecution` / `Checkpoint` / `CompleteTask` / `WaitForHuman`；
  2. **真实两阶段协作暂停与强制暂停竞态**：真实生产协议中，`graceful pause`（`nib/server/handlers.go:139-151`）先发 `PauseTask` 给 worker 等待其保存暂停 `Checkpoint`（此时 `TaskActor` 仍处于 `RUNNING`，因为 `nib/actor/task/domain/checkpoint.go:19-20` 拒绝 `PAUSING`/`PAUSED` 状态的 checkpoint）再调 `TaskActor.PauseTask` 转 `PAUSING`；而 `immediate pause` 直接转 `PAUSING` 并向 worker 发 `AbortTask`。两个窗口与 `StartTask`、`StartExecution`、`Checkpoint`、`CompleteTask`、`WorkerDead`、`SelfFence`、`Resume` 的任意乱序交错从未被穷举证明；
  3. **人机决策与终态不可逆保护**：`WAITING_HUMAN` / `DECISION_ANSWERED` / `PAUSED` / 终态（`SUCCEEDED` / `CANCELED`）拒绝一切过期回调，且绝不泄漏 `ProcessRegistryActor` 槽位释放义务（`PendingReleases`）。

### 1.4 盲区四：Model–Implementation Gap（模型与生产代码漂移）与工具链盲区
- 仅在 `.tla` 模板里证明协议远远不够：必须先补齐 `hookspurity`、`sofa-spec-gen`、`verify-tla.{sh,ps1}`、`formal-actor-specs.yml`、`check-go-quality.go` 对 `nib/worker` 与 `nib/contracts/*` 的发现与门禁，再通过同源生成 + 单锁薄适配器绑定 + `Dispatcher`/`TaskActor`/`TaskWorker` 逐边审计 + 三方真实 Go 运行时（`-race`）混沌集成测试，把“形式化证明”和“生产代码”死死咬合。

---

## 2. 防组合爆炸的核心架构策略：正交四模型因子分解

如果把 `ProcessRegistryActor × TaskActor × TaskWorker` 直接拼成一张三维笛卡尔积巨型 TLA+ 状态图，状态数会轻轻松松膨胀到 `10^8+`（TLC 跑爆内存或超时数小时）。

Stage 15 采用**严格正交的四模型因子分解（2 个单机同源模型 + 2 个双机组合模型）**，每一层只投影本边界所需的最小有限状态集，使**每一个模型都在秒级至半分钟内全量穷举完毕**：

```mermaid
flowchart LR
    subgraph Single["单机同源模型（Go 代码 + TLA+ 双端生成）"]
        PR["1. ProcessRegistry\n(contracts/actors/registry_spec.go)\n预算: 300k–500k 状态 (<30s)\n锁死: NoSupersededPendingOrDrain (零生产泄漏)"]
        WS["3. TaskWorker / WorkerState\n(nib/contracts/workerstate/worker_state_spec.go)\nruntime=memory + nib/turnrt\n预算: 10k–100k 状态 (<15s)\n锁死: 零 TOCTOU / At-Most-Once / 动态容量上限"]
    end

    subgraph Compose["双机跨 Actor 组合模型（显式网络乱序 / 重放 / 丢包）"]
        TRC["2. TaskRegistryCluster\n(TaskActor × ProcessRegistryActor)\n预算: 200k–800k 状态 (<45s)\n锁死: g6 持锁后 g3 重放 & 无幽灵饿死 c3"]
        TWC["4. TaskWorkerCluster\n(TaskActor × TaskWorkerActor)\n预算: 20k–200k 状态 (<20s)\n锁死: 至多单活 attempt / 两阶段暂停竞态 / 终态不可逆 / 零槽位泄漏"]
    end

    subgraph RealWiring["生产同源绑定 & 三方真实混沌验收"]
        Audit["Slice 262: TaskActor / Dispatcher / Worker 逐边防漂移审计"]
        E2E["Slice 263: 真实三方联动混沌测试 (-race) + 安全对抗 + 全门禁"]
    end

    PR --> TRC
    WS --> TWC
    TRC --> Audit
    TWC --> Audit
    Audit --> E2E
```

### 2.1 状态空间防爆炸硬预算表（NON-NEGOTIABLE）

| 模型名称 | 类型 | 有限抽象集合 / 上界 | 关键防爆炸收敛手段 | 状态数目标上限 | 实测 TLC 耗时目标 |
| :--- | :---: | :--- | :--- | :---: | :---: |
| **`ProcessRegistry`** | 单机同源 (`actor`) | `Workers={w1,w2}`, `LeaseKeys={c1,c2}`, `OwnerKeys={o1}`, `DrainHolderKeys={c1,c2}`, `DrainHolderOwners={o1}`, `MaxOwnerActiveGen=2`, `MaxOwnerPendingGen=2`, `MaxDrainGen=2`, `MaxLeaseGen=2`, `MaxDrainHolderGen=2`, `MaxRemainingActiveGen=2`, `MaxRemainingPendingGen=2`, `MaxProbeNonce=1`, `MaxDrainEpoch=1` | `OwnerKeys` 与 `DrainHolderOwners` 均取单元素 `{o1}`（`0`=无世代/`1`=g3/`2`=g6），且满足 `DrainOwner=="none" <=> DrainGen==0`；现有 `54,864` 状态乘以 6 组 `(OwnerActiveGen, OwnerPendingGen)` 合法组合，预期可达约 `330k–480k` 状态；**生产代码零硬编码字面量且通过 `MapDelete(..., 0)` 零内存泄漏** | `<= 500,000` | `< 30s` |
| **`TaskRegistryCluster`** | 组合 (`task_registry`) | `Workers={w1,w2}`, `Claims={c1(s025,g3), c2(s025,g4), c3(s026,g1)}` | `RegistryReserveClaim` 强制 `w \in FreeWorkers` 消除跨任务双订同一 worker 的非法冗余组合（反而**缩减**原 1.33M 状态空间！）；`NetworkReplayStaleGenClaim` 仅对 `c \in issued /\ c \notin closed` 且同 owner 存在更新活跃/预约世代时放行 | `<= 800,000`（严禁超过原 1.33M） | `< 45s` |
| **`TaskWorker` (`WorkerState`)** | 单机同源 (`runtime=memory`) | `ProcessIDs={p1,p2}`, `Attempts={a1,a2}`, `MaxConcurrency` 上界 `//tla:bound MaxMaxConcurrency=1`, `MaxActiveCount=1`, `MaxExecCount=2`, `MaxPauseEpoch=1` | TLA+ 侧 `MaxMaxConcurrency=1` 足以触发并发抢占、容量满拒止、完成态去重与两阶段 `RESERVING -> RUNNING` 轮转交错（**生产侧走动态 `ctrl.MaxConcurrency`，严禁硬编码 `< 1`**）；`p1 -> p2` 单向轮转避免无意义往返振荡 | `<= 100,000` | `< 15s` |
| **`TaskWorkerCluster`** | 组合 (`task_worker`) | 单任务模型，`Attempts={a1,a2}`, `Processes={p1,p2}`, `MaxControlVersion=2` | 与 `ProcessRegistry` 队列解耦（仅保留 `pending_releases` 槽位释放义务集合）；`rpc_inflight` 为无重复集合（`SUBSET`）而非无限序列；`process_id` 单向轮转 `p1 -> p2` | `<= 200,000` | `< 20s` |

> **红线警告**：若任意切片在运行 TLC 时出现某模型状态数突破上述上限 **2 倍以上**或单模型耗时超过 **120 秒**，**严禁硬跑或调大超时蒙混过关**，必须立即检查是否存在无界计数器未 clamp、冗余对称变量未约简、或跨层状态笛卡尔积泄露。

---

## 3. 四大协议面的精确设计契约

### 3.1 `ProcessRegistry` 单机规格强化（Slice 253）——多态、零泄漏、零硬编码 `"c1"`/`"c2"`

1. **为什么严禁在 `OnClaimSlot` 体内硬编码 `"c1"`/`"c2"`**：
   `contracts/actors/registry_spec.go` 同时生成 `ProcessRegistry.tla` 与生产 `nib/actor/gen/registry/process_registry_actor.gen.go`。生产 `LeaseKey` 形如 `"taskB|g6|a0|c1"`，若在 Action 体内写死 `"c1"`/`"c2"`，不仅生成代码在生产中形同死代码，还会导致持久化 `PersistedEnvelope` 无限泄漏旧键。
2. **多态世代投影方案（100% 同源，零 wire 变更，零生产泄漏）**：
   - 在 `nib/actor/registry/types.go` 的 `ClaimSlotReq` 与 `ReleaseSlotReq` 上追加**纯进程内、不落 wire JSON（`json:"-"`）的投影辅助字段**，由 `nib/actor/gen/registry/logic.go` 在 `domain` 计算完毕后填充：
     - `ClaimSlotReq` 新增（全部 `json:"-"`）：
       - `OwnerKey string`：规范 `runID + "|" + nodeAddr`（为空则不参与世代覆盖）；
       - `LeaseGen uint64`：来自 `parseLeaseKeyOrder(leaseKey)` 的单调世代序（在 `registry_spec.go` 通过 `//tla:bound MaxLeaseGen = 2` 投影为 `0=无世代 / 1=g3 / 2=g6`，生产 Go 忽略 `//tla:bound`，保持完整 `uint64`）；
       - `DrainHolderKey string`、`DrainHolderOwner string`、`DrainHolderGen uint64`：当 `ClaimRejectedDrainRetargeted` 迁移 `ActiveDrain` 时承载新 drain holder（**彻底废除 `logic.go:234` 覆写 `req.LeaseKey = holder` 的 hack**！）；
     - `ReleaseSlotReq` 新增（全部 `json:"-"`）：
       - `OwnerKey string`、`RemainingActiveGen uint64`、`RemainingPendingGen uint64`（释放后该 owner 在 `dom.Leases`/`dom.PendingQueue` 中剩余的最高世代；为 `0` 时用 `actorspec.MapDelete(..., 0)` 彻底删键，保证 `PersistedEnvelope` 零泄漏！）；
       - `DrainHolderKey string`、`DrainHolderOwner string`、`DrainHolderGen uint64`（当 `ReleaseReservationRetargeted` 迁移 `ActiveDrain` 时承载新 drain holder，**彻底废除 `logic.go:247` 覆写 `req.LeaseKey` 的 hack**！）。
   - 在 `contracts/actors/registry_spec.go` 顶部按 `nib/specgen/gen_tla.go:1061-1089` 的精确命名规则配齐所有模型集与上界声明：
     ```go
     //tla:model_set OwnerKeys = {o1}
     //tla:model_set DrainHolderKeys = {c1, c2}
     //tla:model_set DrainHolderOwners = {o1}
     //tla:bound MaxOwnerActiveGen = 2
     //tla:bound MaxOwnerPendingGen = 2
     //tla:bound MaxDrainGen = 2
     //tla:bound MaxLeaseGen = 2
     //tla:bound MaxDrainHolderGen = 2
     //tla:bound MaxRemainingActiveGen = 2
     //tla:bound MaxRemainingPendingGen = 2
     ```
   - 在 `RegistryCtrl`（`contracts/actors/registry_spec.go`）新增 4 个零泄漏有界投影字段（保留原有全部字段与 `ProbeNonce` 探针通道不冲突）：
     ```go
     OwnerActiveGen  map[string]uint64 `tla:"kind=Map, elem=OwnerKeys, desc=Highest active-lease generation per (RunID,NodeAddr) owner" json:"owner_active_gen,omitempty"`
     OwnerPendingGen map[string]uint64 `tla:"kind=Map, elem=OwnerKeys, desc=Highest pending-queue generation per (RunID,NodeAddr) owner" json:"owner_pending_gen,omitempty"`
     DrainOwner      string            `tla:"kind=Scalar, values={none,o1}, desc=Owner of the active drain reservation" json:"drain_owner,omitempty"`
     DrainGen        uint64            `tla:"kind=Scalar, desc=Generation of the active drain reservation" json:"drain_gen,omitempty"`
     ```
3. **关键状态转换覆盖与三条防非确定性反例守卫（TLA+ 与生产 Go 完全同构）**：
   - **无世代 legacy key 隔离规则（防反例 a）**：`req.LeaseGen == 0`（或 `req.OwnerKey == ""`）绝不写入 `OwnerActiveGen` / `OwnerPendingGen`；任何路径设置 `DrainOwner` 时，仅当对应 `gen > 0` 且 `owner != ""` 才写入 `DrainOwner = owner, DrainGen = gen`，否则恒置 `DrainOwner = "none", DrainGen = 0`（全局维持 `DrainOwner == "none" <=> DrainGen == 0`）；
   - `OnClaimSlot` 放开：当 `OwnerActiveGen[owner] == 2`（`g6` 已进入 `ActiveLeases` 且 `OwnerPendingGen[owner] == 0` 已离开 `PendingQueue`）后，同一 `owner` 的旧世代 `LeaseGen == 1`（`g3`）仍可再次打入 `OnClaimSlot`；
   - `ClaimGranted` / `ClaimGrantedDraining` / `ClaimIdempotent`：若 `req.OwnerKey != "" && req.LeaseGen > 0`：当 `req.LeaseGen > ctrl.OwnerActiveGen[req.OwnerKey]` 时推进 `OwnerActiveGen[req.OwnerKey] = req.LeaseGen`；若 `ctrl.OwnerPendingGen[req.OwnerKey] > 0 && ctrl.OwnerPendingGen[req.OwnerKey] <= req.LeaseGen`，原子执行 `MapDelete(&ctrl.OwnerPendingGen, req.OwnerKey, 0)`；若 `ctrl.DrainActive && ctrl.DrainOwner == req.OwnerKey && ctrl.DrainGen <= req.LeaseGen`，原子清空 `Drain*`（置 `"IDLE"` / `false` / `"none"` / `"none"` / `0`）；
   - `ClaimQueued` / `ClaimQueuedNoDrain`（防反例 b）：仅当 `req.OwnerKey != "" && req.LeaseGen > 0 && req.LeaseGen > ctrl.OwnerActiveGen[req.OwnerKey] && req.LeaseGen >= ctrl.OwnerPendingGen[req.OwnerKey]` **且 `!(ctrl.DrainActive && ctrl.DrainOwner == req.OwnerKey && ctrl.DrainGen < req.LeaseGen)`**（生产中同 owner 更高世代必覆盖旧 drain holder 并走 `ClaimQueuedReserved`，绝不保留旧 `DrainGen`）时才更新 `OwnerPendingGen`；被活跃高世代或排队高世代覆盖的旧世代**绝无可能**进入 `OwnerPendingGen` 或 `ActiveDrain`；
   - `ClaimQueuedReserved`：仅当 `!ctrl.ClaimHeld[req.LeaseKey]` 且（`req.LeaseGen == 0` 或 `req.LeaseGen > ctrl.OwnerActiveGen[req.OwnerKey] && req.LeaseGen >= ctrl.OwnerPendingGen[req.OwnerKey]`）时更新 `Drain*`（其中 `req.LeaseGen > 0` 时同步更新 `OwnerPendingGen[req.OwnerKey]` 与 `DrainOwner = req.OwnerKey, DrainGen = req.LeaseGen`；`req.LeaseGen == 0` 时设 `DrainOwner = "none", DrainGen = 0`）；
   - `ClaimRejectedDrainRetargeted` 与 `ReleaseReservationRetargeted`：以 `req.DrainHolderKey` / `req.DrainHolderOwner` / `req.DrainHolderGen` 迁移 `ActiveDrain`，仅当 `!ctrl.ClaimHeld[req.DrainHolderKey]` 且（`req.DrainHolderGen == 0` 或 `req.DrainHolderGen > ctrl.OwnerActiveGen[req.DrainHolderOwner] && req.DrainHolderGen >= ctrl.OwnerPendingGen[req.DrainHolderOwner]`）时写入 `Drain*`（`DrainHolderGen == 0` 时设 `DrainOwner = "none", DrainGen = 0`）；
   - `OnReleaseSlot` 单调缩减守卫（防反例 c）：
     - `ReleaseFreed` / `ReleaseClosed`：仅当 `req.OwnerKey != "" && req.RemainingActiveGen < ctrl.OwnerActiveGen[req.OwnerKey]` 时将 `OwnerActiveGen` 向下缩减（`= 0` 时调用 `MapDelete(..., 0)` 零残留）；
     - `ReleaseReservation` / `ReleaseReservationRetargeted`：仅当 `req.OwnerKey != "" && req.RemainingPendingGen < ctrl.OwnerPendingGen[req.OwnerKey]` 时将 `OwnerPendingGen` 向下缩减（`= 0` 时调用 `MapDelete(..., 0)`）；若缩减/清零导致同 owner 的 `ctrl.DrainActive && ctrl.DrainOwner == req.OwnerKey && ctrl.DrainGen > req.RemainingPendingGen`，同步清空或按 `DrainHolder*` 迁移 `Drain*`；
   - `OnReportProbeResults(ProbeFailed)` / `OnLivenessSweep(SweepApplied)`：同步清理 `DrainOwner = "none"`、`DrainGen = 0`。
4. **核心安全不变量（直接落入 `contracts/actors/registry_spec.go` -> `ProcessRegistry.tla`）**：
   ```go
   // Inv_NoSupersededPendingOrDrain asserts that neither PendingQueue nor ActiveDrain
   // can ever retain a generation superseded by a higher active lease or queued claim
   // of the same (RunID, NodeAddr) owner.
   func Inv_NoSupersededPendingOrDrain(ctrl *RegistryCtrl) bool {
       return actorspec.Implies(
           ctrl.OwnerPendingGen["o1"] > 0 && ctrl.OwnerActiveGen["o1"] > 0,
           ctrl.OwnerPendingGen["o1"] > ctrl.OwnerActiveGen["o1"],
       ) && actorspec.Implies(
           ctrl.DrainActive && ctrl.DrainOwner == "o1" && ctrl.OwnerActiveGen["o1"] > 0,
           ctrl.DrainGen > ctrl.OwnerActiveGen["o1"],
       ) && actorspec.Implies(
           ctrl.DrainActive && ctrl.DrainOwner == "o1" && ctrl.OwnerPendingGen["o1"] > 0,
           ctrl.DrainGen >= ctrl.OwnerPendingGen["o1"],
       ) && actorspec.Implies(
           !ctrl.DrainActive,
           ctrl.DrainOwner == "none" && ctrl.DrainGen == 0,
       ) && actorspec.Implies(
           ctrl.DrainOwner == "none",
           ctrl.DrainGen == 0,
       ) && actorspec.Implies(
           ctrl.DrainGen == 0,
           ctrl.DrainOwner == "none",
       )
   }
   ```

### 3.2 `TaskRegistryCluster` 组合规格强化（Slice 254）

在 `nib/specgen/gen_compose_template.go` 的 `taskRegistryModuleTemplate` 中：
1. **覆盖谓词与确定性队首迁移辅助算子**：
   ```tla
   HasNewerActiveOrQueued(c) ==
       \E newer \in Claims :
           Supersedes(newer, c) /\ (Leased(newer) \/ HasReservation(newer) \/ newer \in queued)

   NextDrainHolder(Q) ==
       IF Q = {} THEN NONE ELSE CHOOSE x \in Q : TRUE
   ```
   - 所有 4 条移除当前 `drain_holder` 的边（`RegistryPromoteQueued`、`RegistryCloseQueued`、`RegistryReserveClaim` 覆盖旧 `drain_holder`、`RegistryRejectSuperseded`）**统一使用 `drain_holder' = NextDrainHolder(queued')`**，彻底消除多元素 `queued` 破坏 `ClusterInv_DrainOwnership` 或卡死队尾 `c3` 的风险！
2. **放开旧世代重放边 `NetworkReplayStaleGenClaim(c)`**（直接覆盖 `#137` QC 第 2 轮提示）：
   - 守卫：`c \notin closed /\ c \notin queued /\ ~Leased(c) /\ ~HasReservation(c) /\ (\E newer \in Claims : Supersedes(newer, c) /\ (Leased(newer) \/ HasReservation(newer))) /\ ClaimRequest(c) \notin rpc_inflight`，允许在更高世代已拿到 `ActiveLease`/`Reserved` 后，网络或旧 Dapr reminder 把未关闭的旧世代 `ClaimRequest(c)` 重放进 `rpc_inflight`（注意不得附加 `c \in issued`，否则可归纳证得与前 5 条合取矛盾而不可达）。
3. **补齐物理单槽容量、真实 `ActiveDrain` 阻塞与互斥拒绝边**：
   - `RegistryReserveClaim(c, w)`：强制 `w \in FreeWorkers`、`~HasNewerActiveOrQueued(c)`、`drain_holder = NONE \/ drain_holder = c \/ Supersedes(c, drain_holder)`；授权时原子从 `queued` 驱逐任何被 `c` 覆盖的旧世代 `older`，写 `closed`/`close_reason="Superseded"`/`superseded`，并用 `NextDrainHolder(queued')` 迁移 `drain_holder'`；
   - `RegistryQueueClaim(c)`：强制 `~HasNewerActiveOrQueued(c)`，触发条件为 `FreeWorkers = {} \/ (drain_holder /= NONE /\ drain_holder # c /\ ~Supersedes(c, drain_holder))`；若存在被 `c` 覆盖的旧世代则驱逐并墓碑化；若 `drain_holder = NONE` 或原 `drain_holder` 被 `c` 覆盖，则 `drain_holder' = c`，否则保持原 `drain_holder` 不被偷占；
   - 新增 **`RegistryRejectSuperseded(c)`**：守卫 `ClaimRequest(c) \in rpc_inflight /\ c \notin closed /\ ~Leased(c) /\ ~HasReservation(c) /\ HasNewerActiveOrQueued(c)`（与 `RegistryRejectClosed` 严格互斥，且不误关仍持租约/预约的旧 key），消费请求、从 `pending`/`queued` 剔除 `c`、必要时用 `NextDrainHolder(queued')` 迁移 `drain_holder'`、并将 `c` 永久写入 `closed`（`close_reason[c] = "Superseded"`）与 `superseded`。
4. **根除活性假阳性（Vacuous Liveness）与保留 Stage 13 负向锚点**：
   - 从 `Spec` 中**移除外部环境动作 `TaskEnqueue`、`TaskCancel`、`TaskPause`** 的 `WF_vars`（以及一切 `Network*` 故障注入动作），仅对系统推进与释放动作（按 claim 粒度 `\A c \in Claims : WF_vars(...)`）施加弱公平性；
   - 新增 **`ClusterInv_NoSupersededPendingOrDrain`** 与 **`ClusterLive_NoGhostDrainStarvation`**：
     ```tla
     ClusterInv_NoSupersededPendingOrDrain ==
         \A c \in Claims : (c \in queued \/ drain_holder = c) => ~HasNewerActiveOrQueued(c)

     ClusterLive_NoGhostDrainStarvation ==
         \A c \in Claims :
             (c \in queued /\ c \notin canceled /\ c \notin paused /\ ~HasNewerActiveOrQueued(c))
                 ~> (HasReservation(c) \/ Leased(c) \/ c \in canceled \/ c \in paused \/ c \in closed)
     ```
     由于 `TaskCancel`/`TaskPause` 无 `WF_vars`，当负向测试注入幽灵 `ActiveDrain` 阻止 `c3` 晋升时，TLC 无法靠强行取消 `c3` 蒙混过关，必精准抓住 `c3` 永久饿死反例！
   - 严格保持 `verification/tla/negative_control_stage13_test.go` 的匹配锚点与 `ClusterFaultySpec`（`FaultyTaskAcceptGrant` 在 `w1`/`w2` 均空闲时仍可产生竞争预约）100% 兼容。

### 3.3 `TaskWorker` 纯域状态机与 `runtime=memory` 同源绑定（Slices 255–259）

完全复用 Stage 14 已实战跑通的 `runtime=memory` + `nib/turnrt` 基础设施（**零新造运行时轮子**）：
1. **包布局（100% 满足 `[NIB001]`/`[NIB002]`/`hookspurity`）**：
   - 规格文件：`nib/contracts/workerstate/worker_state_spec.go`（`//sofa:actor name=TaskWorker type=TaskWorkerActor package=workerstate domain_type=WorkerStateDomain runtime=memory`）；
   - 纯域包：`nib/worker/gen/workerstate/domain/`（受 `cmd/hookspurity` `HP001`–`HP005` 强制门禁，零锁、零 `time.Now()`、零 `uuid`、零网络/文件 I/O，**必须实现手写零反射 `Clone()` 方法**避免每次 turn 走 JSON 深拷贝）；
   - 生成包：`nib/worker/gen/workerstate/{domain_iface.gen.go, task_worker_machine.gen.go, service.go}`（严禁手改 `*.gen.go`）。
2. **动态 `MaxConcurrency` 与 `ProcessID` 初始化（严禁在 Spec 硬编码 `< 1`）**：
   - `WorkerStateCtrl` 声明 `CurrentProcess string`（`values={p1,p2}`）、`MaxConcurrency int`（`//tla:bound MaxMaxConcurrency = 1`，生产 Go 忽略 bound，支持任意 `opts.Capacity.MaxConcurrency >= 1`）、`ActiveCount int`（`//tla:bound MaxActiveCount = 1`），并提供 `OnInit(processID, maxConcurrency)` 动作在 `NewTaskWorker` 构造时注入真实 UUID `processID` 与真实容量上限。
3. **单一控制锁 `w.ctrlMu` + 句柄预登记协议（彻底消灭双锁窗口与 `RESERVING` 悬空死等）**：
   - `TaskWorker` 使用**唯一一把非 I/O 控制锁 `w.ctrlMu`** 同时包住“纯内存 `machine.On*` 调用 + `w.handles` 内存句柄表同步”；**一切 I/O（`resolveSecrets`、`startLLMProxy`、`sidecar.CleanupAll`、Dapr RPC、`waitForActiveDone`、`proxy.Close`/`Revoke`）严格在 `w.ctrlMu` 之外执行**！
   - 两阶段接单与全部竞态精确语义：
     ```text
     handleStartTask:
       Step 1 (持 w.ctrlMu 原子执行):
         outcome, resp := machine.OnBeginReserve(req, executorSupported)
         - 校验 req.ProcessID == state.ProcessID (否则 409 STALE_PROCESS)
         - 校验 Active(含 RESERVING & RUNNING) + Completed 账本按 LeaseID 及 (TaskID, Gen, Attempt) 去重 (命中则 200 Duplicate)
         - 校验 ActiveCount < MaxConcurrency (满则 409 CAPACITY_EXHAUSTED)
         - 校验 executorSupported (否则 422 UNSUPPORTED_EXECUTOR)
         - 原子写入 Active[key] = Entry{Phase: RESERVING, ProcessID: current, ...} 并预登记轻量 handle
           (含派生自当前 epochCtx 的 ctx/cancel、done chan、pauseCh chan、sessions) 到 w.handles[key]
       Step 2 (释放 w.ctrlMu 后执行锁外 I/O):
         - resolveSecrets(ctx, req)
         - startLLMProxy(ctx, req)
         - 若任一失败:
             持 w.ctrlMu 调 machine.OnRollbackReserve(key, req.ProcessID) + 删除 w.handles[key] + close(handle.done)
             释放锁后 clearSecrets + closeProxy (绝不污染 Completed 账本，绝不让并发 handlePauseTask 死等 504！)
       Step 3 (持 w.ctrlMu 原子执行):
         outcome := machine.OnCommitLaunch(key, req.ProcessID)
         - 若期间发生 SelfFenceRotate -> CommitFenced: 删槽位(若仍在) + 删除 w.handles[key] + close(handle.done)；
           锁外 clearSecrets + closeProxy，绝不记入新进程 Completed，绝不启动 runTask，返回 409 STALE_PROCESS；
         - 若期间发生 AbortTask -> CommitAborted: 删槽位 + 记入当前进程 Completed(防延迟重试再启动) + 删除 w.handles[key] + close(handle.done)；
           锁外 clearSecrets + closeProxy，绝不启动 runTask，返回 200 Accepted(已中止)；
         - 若正常(含期间收到 PauseTask): 晋升 Phase = RUNNING，挂接 secrets/proxy 到 handle，删除旧 pauseHandoff；
           (若期间已收到 PauseTask，handle.pauseCh 已在 RequestPause 时关闭，runTask 启动后立即走标准协作暂停收口并关闭 handle.done)；
           释放锁后启动 go w.runTask(handle)。
     ```
   - **全控制面单锁原子化 + 旁路读取对齐 + `(ProcessID, key)` 双键退场围栏**：
     - `handleAbortTask`、`handlePauseTask`、`handleEnqueueDecision`、`handlePing` 全部在 `w.ctrlMu` 内单次调用 `machine.On*` 完成 `process_id` 校验 + 状态更新 + handle 操作，**零锁外读 `w.ProcessID()`**；
     - `selfFence` 在 `w.ctrlMu` 内单次调用 `machine.OnSelfFenceRotate(newUUID)` 并取出旧 `epochCancel` 与所有旧 handles 移出 `w.handles`，在锁外取消旧 `epochCtx`、撤销旧 proxy、清理 sidecar；
     - `removeActive` / `finalizePauseHandoff` 必须按 `(assign.ProcessID, key)` 双键围栏，确保旧进程 `p1` 迟到退出的 `runTask` 绝不误删新进程 `p2` 复用同名 `activeKey` 的新任务；
     - 旁路读取点 `SessionsForTask`（`nib/worker/execute.go:196`）与 `sidecarRegistryFor`（`nib/worker/sidecar_handlers.go:88`）统一在 `w.ctrlMu` 下读取 `w.handles` 并过滤 `Phase != RUNNING` 或 `fenced` 的条目。
4. **核心安全不变量（由 `WorkerState.tla` 全量证明）**：
   - `Inv_StaleProcessNeverAdmitted`
   - `Inv_AtMostOncePerProcessAttempt`
   - `Inv_CapacityNeverExceeded`
   - `Inv_FencedOrRolledBackNeverCompletes`
   - `Inv_ActiveDisjointFromCompleted`
   - `Inv_RotatedProcessIsolated`

### 3.4 `TaskWorkerCluster` 跨 Actor 组合协议（Slices 260–261）

新增第 4 个冻结组合模板 `ComposePatternTaskWorker = "task_worker"`（`nib/specgen/gen_compose_task_worker_template.go`）与强类型连线文件 `contracts/actors/task_worker_compose.go`：
- **跨目录参与者声明**：`//sofa:compose name=TaskWorkerCluster pattern=task_worker specs=task_spec.go,../../nib/contracts/workerstate/worker_state_spec.go`（`specgen` 在写入 `proofs.lock.json` 时统一 `filepath.Clean` + `repoRelative` 规范化，不留 `..`，且自动挂接 `SelectAffectedModels` 增量传播边）。
- **核心建模动作（严格对齐真实 `nib` 生产协议）**：
  - `TaskBindAndDispatch(a, p)`（绑定 attempt 与 worker process，发 `StartTask`）；
  - `NetworkDuplicateStartTask(a, p)`（网络超时重传 `StartTask`，无论在途还是快速完成后）；
  - `WorkerAcceptStartTask(a, p)` / `WorkerDedupeStartTask(a, p)` / `WorkerRejectStaleProcess(a, p)`；
  - `WorkerSendStartExecution(a)` / `WorkerSendCheckpoint(a)` / `WorkerSendComplete(a)` / `WorkerSendWaitHuman(a)`；
  - `WorkerSelfFenceRotate`（`p1 -> p2`，标记旧活跃 attempt 为 `fenced` 并清空旧进程账本）；
  - `TaskOnWorkerDead(a)`（租约失效 -> `PAUSING` + `pending_releases \cup {a}` + `requeue_after_release`）；
  - **真实两阶段协作暂停 vs 强制暂停**：
    - `ControllerRequestGracefulPause`：置 `graceful_pause_pending = TRUE` 并向 worker 发 `PauseTask(a, p)`，**保持 `TaskActor` 仍为 `RUNNING` 以允许 worker 提交最终暂停 `Checkpoint(a)`**；期间 `CompleteTask`/`WorkerDead`/`SelfFence`/`ImmediatePause`/`Cancel` 均可并发竞态；待 worker 完成暂停握手后由 `TaskPauseAfterHandoff` 转 `PAUSING` + 写入 `pending_releases`；
    - `TaskRequestPauseImmediate`：直接将 `TaskActor` 转 `PAUSING` + 写入 `pending_releases` 并向 worker 发 `AbortTask(a, p)`，任何延迟到达的 `Checkpoint`/`CompleteTask` 均被 `TaskActor` 拒绝；
  - `TaskAcceptStartExecution` / `TaskAcceptCheckpoint` / `TaskAcceptComplete` / `TaskAcceptWaitHuman`（含严格 `attempt` 围栏与 `PAUSING`/`PAUSED`/`WAITING_HUMAN`/终态拒绝分支）；
  - `TaskSubmitDecision` / `TaskResume`（递增 `control_version` 与 `attempt` `a1 -> a2`）/ `TaskCancel` / `TaskConfirmRelease`。
- **弱公平性与防假阳性**：`Spec` **严禁**对外部/故障动作（`TaskCancel`、`WorkerSelfFenceRotate`、`TaskOnWorkerDead`、`NetworkDuplicateStartTask`、`ControllerRequestGracefulPause`、`TaskRequestPauseImmediate`）施加 `WF_vars`，仅对系统推进与释放确认动作施加 `WF_vars`。
- **核心证明义务**：
  - `ClusterInv_AtMostOneLiveAttempt`
  - `ClusterInv_TerminalImmutable`
  - `ClusterInv_WaitingAndPausedProtected`
  - `ClusterInv_ReleaseObligationPreserved`
  - `ClusterLive_PauseAndTerminalConverge`

---

## 4. 工具链对齐、架构快照与面向弱开发 Agent 的保姆级交付原则

### 4.1 仓库级门禁对齐（Slice 255 先行铺平）
- `tools/linters/hookspurity/analyzer.go`：扩展 `targetDomainScopes` 增加 `"/nib/worker/"`，并在 `forbiddenImportPrefixes` 增加 `"github.com/lonegunmanb/sofa/nib/turnrt"`；
- `cmd/sofa-spec-gen/main.go`：`discoverContracts` 扫描 `nib/contracts/*` 全部子目录（含 `turngate`、`workerstate`），`scanGeneratedPackages` 增加 `nib/worker/gen`；
- `scripts/verify-tla.sh` & `scripts/verify-tla.ps1`：自动发现 `nib/contracts/*/*_{spec,compose}.go`，补齐 `./verification/tla/...` 形式化测试执行，并对齐 `.ps1` 的 host `java` fallback 与 `-timeout 180m`；
- `.github/workflows/formal-actor-specs.yml`：`paths` 增加 `'nib/worker/**'`；
- `scripts/check-go-quality.go`：`computeScope` 增加 `nib/contracts/` 触发 `specgen` 与 `cmd/sofa-spec-gen` 测试；
- **依赖快照与死代码门禁**：新增 `nib/` 包或变更 import 的切片（`256`、`257`、`258`、`259`）必须同步更新 `tests/arch/testdata/nib_dependency_snapshot.json`（`go test ./tests/arch -run TestNibDependencyGraphSnapshot -update`），并保持最小化公开导出 API 以零违规通过 `deadcode` 门禁。

### 4.2 保姆级落笔与四维绵密测试原则
1. **严格小步切分**：全部 11 片 `SWU <= 10`（S/M 级），单文件行子能力 `<= 2`，严禁 `*.go` 通配符；
2. **保姆级深度**：每片蓝图写清精确文件路径、核心类型/函数签名、状态转移表、常见坑与禁区（禁止 `++`、禁止 `//tla:bound` 进 `s.Require`、禁止手改 `*.gen.go`、禁止无脑 `--force` 跑全量 TLC）及逐步验证命令；
3. **四维绵密测试矩阵（每片必配）**：
   - **主流程（Happy Path）**；
   - **典型错误流程（Typical Error Flows）**；
   - **对抗性边缘情况（Adversarial Edge Cases）**：并发 `-race` 交错、乱序重放、重复投递、有界环形缓冲区满载淘汰、跨代 `activeKey` 复用、空值/零值边界；
   - **安全与隔离场景（Security & Isolation）**：伪造/过期 `process_id`、跨 `(RunID, NodeAddr)` 租户串扰、伪造/畸形 `lease_key`、密钥内存清零与泄露阻断、Dapr `app-api-token` 鉴权防绕过、TOCTOU 强压验证；
   - 涉及形式化模型的切片额外必配 **`//go:build formal` 负向变异反例测试**。
