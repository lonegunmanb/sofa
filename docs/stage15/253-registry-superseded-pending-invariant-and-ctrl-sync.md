# 分片 253：`ProcessRegistry` 单机跨世代覆盖不变量（`Inv_NoSupersededPendingOrDrain`）与零泄漏多态 `RegistryCtrl` 同步

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [task-dispatch-formal-hardening-design.md](./task-dispatch-formal-hardening-design.md)（尤其是 §2.1 与 §3.1）。
> **所属阶段**：阶段 A（`ProcessRegistry` & `TaskRegistryCluster` 幽灵槽位与跨世代重放封锁）
> **前置依赖**：无。
> **工作量预算**：`C=3, B=1, L=1 (≈1,348 LOC: registry_spec.go 528 + gen/registry/logic.go 282 + registry/types.go 538), S=2, G=2 => SWU=9`（上限 `<=10`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在不破坏任何既有 wire JSON 协议、不引入生产内存泄漏、不破坏 `SkipUnchangedSave`（25s 排队续期零写放大）、且不突破 TLC 状态数红线（`<= 500,000`）的前提下，将“同 `(RunID, NodeAddr)` 高世代 `g6` 已进入 `ActiveLeases`（已离开 `PendingQueue`）后，旧世代 `g3` 再次打入 `ClaimSlot` 绝不可污染 `PendingQueue` 或 `ActiveDrain`”这一核心单机安全不变量落入 `contracts/actors/registry_spec.go` → `ProcessRegistry.tla` 与生产 `ProcessRegistryActor`：
  1. **非 wire 投影辅助字段、`ClaimIssuanceFence` 归属留痕与废除 `req.LeaseKey` 覆写 hack**：
     - 在 `nib/actor/registry/types.go` 的 `ClaimSlotReq` / `ReleaseSlotReq` 上增加纯进程内 `json:"-"` 投影字段；
     - 在 `ClaimIssuanceFence` 追加 `RunID`/`NodeAddr`（`json:"...,omitempty"`）并在 `rememberClaimIssuance` 写入，确保 Worker 死亡（`ProbeFailed` 清空 `Leases`）后的 `ReleaseClosed` 仍能精准清理 `OwnerActiveGen` 杜绝内存泄漏；
     - 在 `nib/actor/gen/registry/logic.go` 入口清零 `json:"-"` 投影字段，基于调用前/后真实域快照计算无溢出、零续期风暴的相对世代，彻底移除 `logic.go:234` 与 `logic.go:247` 覆写 `req.LeaseKey` 的旧 hack（仅保留 `domain/logic.go:836` 对 `LeaseID`-only `ReleaseFreed` 回填 `req.LeaseKey` 的既有契约）；
  2. **多态零泄漏 `RegistryCtrl` 与 `Inv_NoSupersededPendingOrDrain`**：在 `contracts/actors/registry_spec.go` 增加 `OwnerActiveGen`、`OwnerPendingGen`、`DrainOwner`、`DrainGen`、新增 `ClaimQueuedDrainRetargeted` 枚举分支（解决 `PendingQueue=[g3,b1]` 时 `g4` 覆盖 `g3` 将 `ActiveDrain` 迁给 `b1` 的真实生产场景）、补齐全部防 TLA+ 非确定性反例守卫与 `Inv_NoSupersededPendingOrDrain`，重生成 `nib/actor/gen/registry/*.gen.go` 与 `verification/tla/generated/ProcessRegistry.{tla,cfg}` 并刷新 `proofs.lock.json`；
  3. **负向变异反例测试与四维绵密单测**：在 `nib/specgen/formal_registry_supersede_test.go` 编写 `//go:build formal` 3 条负向变异测试（证明删去守卫时 TLC 必抓出 `Inv_NoSupersededPendingOrDrain` 反例），并在 `nib/actor/gen/registry/stage15_registry_ctrl_test.go` 补齐 16 条主流程/错误流/对抗边缘/安全隔离单元测试。
- **严禁触碰的禁区**：
  - 严禁在 `contracts/actors/registry_spec.go` 的 `OnClaimSlot` / `OnReleaseSlot` Action 体内硬编码字面量 `"c1"`/`"c2"`（仅 `Inv_*` 可按有限模型集展开，铁律 #5）；
  - 严禁手改 `nib/actor/gen/registry/domain_iface.gen.go`、`process_registry_actor.gen.go` 或 `verification/tla/generated/ProcessRegistry.*`（铁律 #4）；
  - 严禁改动 `ClaimSlotReq` / `ReleaseSlotReq` 的任何既有 `json:"..."` wire 字段名或序列化格式（新增投影字段**全部必须标注 `json:"-"`**）；
  - 严禁在 `contracts/actors/registry_spec.go` 使用 `++`/`--` 或在 `s.Require` 中引用 `//tla:bound` 上界常量；
  - 严禁导出任何生产不可达函数（否则 `scripts/check-go-quality.go` 的 `deadcode` 门禁直接红灯！）；
  - 严禁修改 `TaskRegistryCluster`（留给分片 `254`）或 `nib/worker/`（留给分片 `255`–`259`）；
  - 严禁日常验证传 `--force` / `SOFA_TLA_FORCE=1`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/actor/registry/types.go` | 为 `ClaimSlotReq`/`ReleaseSlotReq` 追加纯进程内 `json:"-"` 投影字段；为 `ClaimIssuanceFence` 追加 `RunID`/`NodeAddr` |
| Modify | `nib/actor/registry/domain/logic.go` | 在 `rememberClaimIssuance` 中顺带记录 `RunID`/`NodeAddr` 到 `ClaimIssuanceFence`（仅约 5 行改动） |
| Modify | `nib/actor/registry/domain/scheduler.go` | 导出 4 个生产全部真实调用的纯只读函数：`OwnerScopeKey`、`OwnerGenerationSnapshot`、`IsCanonicalLeaseKey`、`LeaseKeySupersedes`（严格满足 `hookspurity` 与 `deadcode`） |
| Modify | `contracts/actors/registry_spec.go` | 新增模型集/上界、`ClaimQueuedDrainRetargeted`、`RegistryCtrl` 4 字段、`OnClaimSlot`/`OnReleaseSlot`/`OnReportProbeResults`/`OnLivenessSweep` 守卫与 `Inv_NoSupersededPendingOrDrain` |
| Modify | `nib/actor/gen/registry/logic.go` | 入口清零 `json:"-"` 字段；基于调用前/后快照与 `LeaseKeySupersedes` 填充无溢出、零续期风暴的投影字段；支持 `ClaimQueuedDrainRetargeted` 与 `ClaimIssuanceFence` 回退查找；废除覆写 `req.LeaseKey` hack |
| Regenerate | `nib/actor/gen/registry/domain_iface.gen.go`、`process_registry_actor.gen.go` | 由 `cmd/sofa-spec-gen --spec contracts/actors/registry_spec.go --go-out nib/actor/gen/registry` 自动重生成 |
| Regenerate | `verification/tla/generated/ProcessRegistry.tla`、`ProcessRegistry.cfg`、`proofs.lock.json` | 由 `cmd/sofa-spec-gen --verify --tla-out verification/tla/generated --update-lock` 增量重生成并经 TLC 证明 |
| Create | `nib/specgen/formal_registry_supersede_test.go` | `//go:build formal` 正向一致性 + 状态预算 + 3 条负向变异测试 |
| Create | `nib/actor/gen/registry/stage15_registry_ctrl_test.go` | 16 条覆盖主流程、错误流程、对抗边缘与安全隔离的 `ProcessRegistryActor` 单元测试 |

---

## 3. 保姆级实施步骤与精确契约

### 步骤 3.1：`nib/actor/registry/types.go` 与 `domain/logic.go` 改动

1. 在 `ClaimSlotReq` 结构体末尾追加（**每个字段必须带 `json:"-"`，绝不落 wire JSON**）：
   ```go
   	// Process-local control-projection hints populated by RegistryLogic after
   	// domain evaluation; never serialized on the wire.
   	OwnerKey         string `json:"-"`
   	LeaseGen         uint64 `json:"-"`
   	DrainHolderKey   string `json:"-"`
   	DrainHolderOwner string `json:"-"`
   	DrainHolderGen   uint64 `json:"-"`
   ```
2. 在 `ReleaseSlotReq` 结构体末尾追加（同样全部 `json:"-"`）：
   ```go
   	// Process-local control-projection hints populated by RegistryLogic after
   	// domain evaluation; never serialized on the wire.
   	OwnerKey            string `json:"-"`
   	RemainingActiveGen  uint64 `json:"-"`
   	RemainingPendingGen uint64 `json:"-"`
   	DrainHolderKey      string `json:"-"`
   	DrainHolderOwner    string `json:"-"`
   	DrainHolderGen      uint64 `json:"-"`
   ```
3. 在 `ClaimIssuanceFence` 追加可选归属字段（用于 `ProbeFailed` 清除 `Leases` 后的 `ReleaseClosed` 回退定位 owner）：
   ```go
   	RunID    string `json:"run_id,omitempty"`
   	NodeAddr string `json:"node_addr,omitempty"`
   ```
   并在 `nib/actor/registry/domain/logic.go` 的 `rememberClaimIssuance`（约 578 行）传入 `req.RunID, req.NodeAddr` 写入新建的 `ClaimIssuanceFence`（若已存在且原 `RunID`/`NodeAddr` 为空可补齐，已有则保持不变）。

### 步骤 3.2：`nib/actor/registry/domain/scheduler.go` 导出 4 个纯只读函数（100% `hookspurity` & 零 `deadcode`）

> **为什么不能把 `(gen, attempt, claimSeq)` 位打包进 `uint64`？**
> 仓库真实运行中 merge 节点的 `gen` 可以是 64 位哈希值（如 `12161815182140675737`），且同 `gen` 下可能出现 `a2 > a1` 或 `c2 > c1`。真实三元组比较必须由 `LeaseKeySupersedes` 完成，`RegistryLogic` 仅写入相对于 `prevCtrl` 的单调序数。

在 `nib/actor/registry/domain/scheduler.go` 导出以下 **4 个**纯只读函数（**4 个函数在步骤 3.4 的生产 `logic.go` 中均会被真实调用，零 `deadcode` 风险**）：
1. **`OwnerScopeKey(runID, nodeAddr string) string`**：
   - 先对两者 `strings.TrimSpace`；任一为空返回 `""`；
   - 均非空时返回**长度前缀无碰撞编码**：`strconv.Itoa(len(runID)) + ":" + runID + ":" + nodeAddr`（`scheduler.go` 已导入 `strconv`，零新依赖；**数学上杜绝任何 `"|"`、`":"` 或 `"\x00"` 分隔符跨租户碰撞注入**！）。
2. **`IsCanonicalLeaseKey(key string) bool`**：直接返回 `_, ok := parseLeaseKeyOrder(key); return ok`。
3. **`LeaseKeySupersedes(incoming, existing string) bool`**：直接委托 `leaseKeySupersedes(incoming, existing)`。
4. **`OwnerGenerationSnapshot(st *State, runID, nodeAddr string) (hasActive bool, maxActiveKey string, hasPending bool, maxPendingKey string)`**：
   - 若 `st == nil` 或 `OwnerScopeKey(runID, nodeAddr) == ""` 返回全零值；
   - 遍历 `st.Leases`（跳过 `proc.Status == StatusDead` 的进程租约）筛选 `lease.RunID == runID && lease.NodeAddr == nodeAddr` 且 `IsCanonicalLeaseKey(lease.LeaseKey)` 的记录，用 `leaseKeySupersedes` 选出最大 `maxActiveKey`（置 `hasActive = true`）；
   - 遍历 `st.PendingQueue` 筛选同 `(runID, nodeAddr)` 且规范的记录，用 `leaseKeySupersedes` 选出最大 `maxPendingKey`（置 `hasPending = true`）。

### 步骤 3.3：`contracts/actors/registry_spec.go` 精确规格修改

1. **顶部模型集与上界声明**（紧接现有 `//tla:bound MaxDrainEpoch = 1` 下方，严格匹配 `nib/specgen/gen_tla.go:1061-1089`）：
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
2. **`ClaimOutcome` 新增 1 个枚举值**：
   ```go
   // ClaimQueuedDrainRetargeted is a queued claim (e.g. g4 superseding g3 when
   // PendingQueue=[g3, b1]) that left the drain reservation on another eligible
   // queued claim named by req.DrainHolderKey while advancing req.OwnerKey's
   // own pending generation.
   ClaimQueuedDrainRetargeted ClaimOutcome = "queued_drain_retargeted"
   ```
3. **`RegistryCtrl` 结构体新增 4 个字段**（保留既有 13 个字段与 `ProbeNonce` 探针通道不冲突）：
   ```go
   OwnerActiveGen  map[string]uint64 `tla:"kind=Map, elem=OwnerKeys, desc=Highest active-lease generation per owner" json:"owner_active_gen,omitempty"`
   OwnerPendingGen map[string]uint64 `tla:"kind=Map, elem=OwnerKeys, desc=Highest pending-queue generation per owner" json:"owner_pending_gen,omitempty"`
   DrainOwner      string            `tla:"kind=Scalar, values={none,o1}, desc=Owner of active drain reservation" json:"drain_owner,omitempty"`
   DrainGen        uint64            `tla:"kind=Scalar, desc=Generation of active drain reservation" json:"drain_gen,omitempty"`
   ```
4. **`OnClaimSlot` 逐分支精确转移规则**（**逐行核对，严禁遗漏任一守卫**）：
   - **清空 `Drain*` 的统一 6 赋值**：每次清 drain 必须同时写齐：
     ```go
     ctrl.DrainPhase = "IDLE"
     ctrl.DrainActive = false
     ctrl.DrainHolder = "none"
     ctrl.DrainOwner = "none"
     ctrl.DrainGen = 0
     ctrl.DrainEpoch = ctrl.DrainEpoch + 1
     ```
   - **`case ClaimGranted`**:
     - 原有授权逻辑不变；
     - 仅在 `req.OwnerKey != "" && req.LeaseGen > 0` 时：若 `req.LeaseGen > ctrl.OwnerActiveGen[req.OwnerKey]` 写 `OwnerActiveGen[req.OwnerKey] = req.LeaseGen`；若 `ctrl.OwnerPendingGen[req.OwnerKey] > 0 && ctrl.OwnerPendingGen[req.OwnerKey] <= req.LeaseGen` 执行 `actorspec.MapDelete(&ctrl.OwnerPendingGen, req.OwnerKey, 0)`；
     - 原有 `if ctrl.DrainActive` 清空 `Drain*`（补齐 `DrainOwner = "none"`, `DrainGen = 0`）。
   - **`case ClaimGrantedDraining`**:
     - 原有授权逻辑不变；
     - 同步推进 `OwnerActiveGen` 并驱逐 `<= req.LeaseGen` 的 `OwnerPendingGen`；
     - 若 `ctrl.DrainActive && ctrl.DrainOwner == req.OwnerKey && ctrl.DrainGen <= req.LeaseGen`（仅当 `req.OwnerKey != "" && req.LeaseGen > 0`），同步清空 `Drain*`！
   - **`case ClaimIdempotent`**:
     - 仅在 `req.OwnerKey != "" && req.LeaseGen > 0` 时推进 `OwnerActiveGen`、驱逐 `<= req.LeaseGen` 的 `OwnerPendingGen`，并在 `ctrl.DrainActive && ctrl.DrainOwner == req.OwnerKey && ctrl.DrainGen <= req.LeaseGen` 时清空 `Drain*`；原有 `DrainHolder == req.LeaseKey` 清空逻辑补齐 `DrainOwner = "none"`, `DrainGen = 0`。
   - **`case ClaimQueued`**:
     - 三重守卫（防 legacy 0 写 owner、防覆盖旧世代入队、防保留同 owner 旧 `DrainGen`）：
       ```go
       if req.OwnerKey != "" && req.LeaseGen > 0 &&
           req.LeaseGen > ctrl.OwnerActiveGen[req.OwnerKey] &&
           req.LeaseGen >= ctrl.OwnerPendingGen[req.OwnerKey] &&
           !(ctrl.DrainActive && ctrl.DrainOwner == req.OwnerKey && ctrl.DrainGen < req.LeaseGen) {
           actorspec.MapSet(&ctrl.OwnerPendingGen, req.OwnerKey, req.LeaseGen)
       }
       ```
   - **`case ClaimQueuedDrainRetargeted`（解决 `PendingQueue=[g3,b1]` 下 `g4` 覆盖 `g3` 将 `ActiveDrain` 迁给 `b1` 的真实路径！）**：
     - **Step A（先迁移 `Drain*` 到 `req.DrainHolderKey/Owner/Gen`）**：
       - 若 `req.DrainHolderKey != "" && !ctrl.ClaimHeld[req.DrainHolderKey]`：
         - 当 `req.DrainHolderOwner != "" && req.DrainHolderGen > 0`：守卫 `req.DrainHolderGen > ctrl.OwnerActiveGen[req.DrainHolderOwner] && req.DrainHolderGen >= ctrl.OwnerPendingGen[req.DrainHolderOwner]` -> 更新 `OwnerPendingGen[req.DrainHolderOwner] = req.DrainHolderGen`，并在 `!ctrl.DrainActive || ctrl.DrainHolder != req.DrainHolderKey || ctrl.DrainOwner != req.DrainHolderOwner || ctrl.DrainGen != req.DrainHolderGen` 时写 `Drain*`（`DrainHolder=req.DrainHolderKey, DrainOwner=req.DrainHolderOwner, DrainGen=req.DrainHolderGen`）+ `s.ScheduleReminder(...)`；
         - 当 `req.DrainHolderOwner == "" || req.DrainHolderGen == 0`：在 `!ctrl.DrainActive || ctrl.DrainHolder != req.DrainHolderKey || ctrl.DrainOwner != "none" || ctrl.DrainGen != 0` 时写 `Drain*`（`DrainHolder=req.DrainHolderKey, DrainOwner="none", DrainGen=0`）+ `s.ScheduleReminder(...)`。
     - **Step B（再推进本次入队任务 `req.OwnerKey` 的 `OwnerPendingGen`）**：
       - 同 `ClaimQueued` 三重守卫（含 `!(ctrl.DrainActive && ctrl.DrainOwner == req.OwnerKey && ctrl.DrainGen < req.LeaseGen)`；若 Step A 已将 `DrainOwner` 迁给 `b1`，则 `ctrl.DrainOwner != req.OwnerKey`，`g4` 的 `OwnerPendingGen` 立即成功推进！）。
   - **`case ClaimQueuedReserved`**:
     - 当 `req.OwnerKey != "" && req.LeaseGen > 0`：仅当 `!ctrl.ClaimHeld[req.LeaseKey] && req.LeaseGen > ctrl.OwnerActiveGen[req.OwnerKey] && req.LeaseGen >= ctrl.OwnerPendingGen[req.OwnerKey]` 时写入 `OwnerPendingGen[req.OwnerKey] = req.LeaseGen`，且仅当 `!ctrl.DrainActive || ctrl.DrainHolder != req.LeaseKey || ctrl.DrainOwner != req.OwnerKey || ctrl.DrainGen != req.LeaseGen` 时写 `Drain*` + `s.ScheduleReminder(...)`（**25s 续期复用相同 `LeaseGen` 时条件为 `false`，零写放大且零重复注册 Reminder！**）；
     - 当 `req.OwnerKey == "" || req.LeaseGen == 0`（legacy 无世代 key）：仅当 `!ctrl.ClaimHeld[req.LeaseKey] && (!ctrl.DrainActive || ctrl.DrainHolder != req.LeaseKey || ctrl.DrainOwner != "none" || ctrl.DrainGen != 0)` 时写 `Drain*`（`DrainOwner="none", DrainGen=0`）+ `s.ScheduleReminder(...)`。
   - **`case ClaimQueuedNoDrain`**:
     - 先若 `ctrl.DrainActive` 清空 `Drain*`；
     - 再按守卫 `req.OwnerKey != "" && req.LeaseGen > 0 && req.LeaseGen > ctrl.OwnerActiveGen[req.OwnerKey] && req.LeaseGen >= ctrl.OwnerPendingGen[req.OwnerKey]` 更新 `OwnerPendingGen`。
   - **`case ClaimRejectedDrainRetargeted`**:
     - **使用 `req.DrainHolderKey/Owner/Gen`（绝不读取 `req.LeaseKey`！）**，守卫与 `ClaimQueuedDrainRetargeted` Step A 完全一致（含 `req.DrainHolderKey != ""` 与变更判断防重复 Reminder）。
   - **`case ClaimRejectedDrainCleared`, `case ClaimDrainBlocked`**:
     - 原有清空 `Drain*` 处补齐 `DrainOwner = "none"` 与 `DrainGen = 0`。
   - **`case ClaimRejected`, `case ClaimNoFit`**:
     - 保持零写入。
5. **`OnReleaseSlot`、`OnReportProbeResults`、`OnLivenessSweep` 精确转移规则**：
   - **`case ReleaseFreed`, `case ReleaseClosed`**:
     - 保留 `MapDelete` 清理 `ClaimHeld`/`ClaimWorker`；
     - 新增单调向下缩减（归零删键防泄漏）：
       ```go
       if req.OwnerKey != "" && req.RemainingActiveGen < ctrl.OwnerActiveGen[req.OwnerKey] {
           if req.RemainingActiveGen == 0 {
               actorspec.MapDelete(&ctrl.OwnerActiveGen, req.OwnerKey, 0)
           } else {
               actorspec.MapSet(&ctrl.OwnerActiveGen, req.OwnerKey, req.RemainingActiveGen)
           }
       }
       ```
   - **`case ReleaseReservation`**:
     - 保留 `if ctrl.DrainActive && ctrl.DrainHolder == req.LeaseKey` 清空 `Drain*` 与 `MapDelete(&ctrl.ClaimHeld, req.LeaseKey, false)`；
     - **带跨活跃世代校验的 `OwnerPendingGen` 单调缩减（修死 B1 反例：`RemainingPendingGen` 要么归 `0`，要么仍严格大于 `OwnerActiveGen`！）**：
       ```go
       if req.OwnerKey != "" && req.RemainingPendingGen < ctrl.OwnerPendingGen[req.OwnerKey] &&
           (req.RemainingPendingGen == 0 || req.RemainingPendingGen > ctrl.OwnerActiveGen[req.OwnerKey]) {
           if req.RemainingPendingGen == 0 {
               actorspec.MapDelete(&ctrl.OwnerPendingGen, req.OwnerKey, 0)
           } else {
               actorspec.MapSet(&ctrl.OwnerPendingGen, req.OwnerKey, req.RemainingPendingGen)
           }
           if ctrl.DrainActive && ctrl.DrainOwner == req.OwnerKey && ctrl.DrainGen > req.RemainingPendingGen {
               ctrl.DrainPhase = "IDLE"
               ctrl.DrainActive = false
               ctrl.DrainHolder = "none"
               ctrl.DrainOwner = "none"
               ctrl.DrainGen = 0
               ctrl.DrainEpoch = ctrl.DrainEpoch + 1
           }
       }
       ```
   - **`case ReleaseReservationRetargeted`**:
     - 先执行与 `ReleaseReservation` 完全一致的 `OwnerPendingGen` 单调缩减块（含 `req.RemainingPendingGen == 0 || req.RemainingPendingGen > ctrl.OwnerActiveGen[req.OwnerKey]` 守卫，以及原同 owner `Drain*` 清理）；
     - 再按 `req.DrainHolderKey/Owner/Gen` 执行与 `ClaimRejectedDrainRetargeted` 完全一致的 `Drain*` 迁移与 `ScheduleReminder`（含 `req.DrainHolderKey != ""`、`!ctrl.ClaimHeld[req.DrainHolderKey]` 与变更判断）。
   - **`case ReleaseAlreadyEmpty`**: 保持原样。
   - **`OnReportProbeResults`（`ProbeFailed`）与 `OnLivenessSweep`（`SweepApplied`）**：在既有清空 `Drain*` 处补齐 `ctrl.DrainOwner = "none"` 与 `ctrl.DrainGen = 0`。
6. **新增单机安全不变量 `Inv_NoSupersededPendingOrDrain`**：
   ```go
   // Inv_NoSupersededPendingOrDrain asserts that neither PendingQueue nor ActiveDrain
   // can ever retain a generation superseded by a higher active lease or queued claim
   // of the same (RunID, NodeAddr) owner, and that DrainOwner/DrainGen stay consistent.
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

### 步骤 3.4：`nib/actor/gen/registry/logic.go` 保姆级投影算法（零写放大、零泄漏、零 `req.LeaseKey` 覆写）

> **重要避坑提醒（弱开发 Agent 必读）**：
> 1. **入口必须清零所有 `json:"-"` 字段**（`resetClaimProjection(req)` / `resetReleaseProjection(req)`），防止调用方顺序复用同一 `&ClaimSlotReq`/`&ReleaseSlotReq` 或在进程内预填脏值污染 `ClaimNoFit`/`ClaimRejected`/错误返回路径！
> 2. **绝不覆写调用方传入的 `req.LeaseKey`**（彻底删除原 `logic.go:234` 与 `logic.go:247` 的 `req.LeaseKey = ...`；仅保留 `domain/logic.go:836` 对 `LeaseID`-only `ReleaseFreed` 回填 `req.LeaseKey` 的既有逻辑）。
> 3. **拆分为小辅助函数**，确保每个函数严格满足 `funlen <= 80`、`gocognit <= 30`。
> 4. **并发测试禁忌**：`ProcessRegistryActor` 方法接收 `*ClaimSlotReq`/`*ReleaseSlotReq` 指针并写入 `json:"-"` 投影字段，测试中多 goroutine 并发请求时每个 goroutine 必须构造独立请求结构体，绝不可共享同一指针。

精确算法如下：
1. **`ClaimSlot(ctrl, dom, req)`**：
   - 第一步：若 `req != nil`，立即 `resetClaimProjection(req)`；
   - 第二步：在调用 `registrydomain.Claim` **之前**采集调用前快照：
     `beforeHasActive, beforeMaxActive, beforeHasPending, beforeMaxPending := registrydomain.OwnerGenerationSnapshot(&dom, req.RunID, req.NodeAddr)`；
   - 第三步：调用 `verdict, resp, err := registrydomain.Claim(&dom, l.Policy(), req, l.clock())`（出错直接返回，投影字段已清零）；
   - 第四步：计算 `owner := registrydomain.OwnerScopeKey(req.RunID, req.NodeAddr)`，填充 `req.OwnerKey = owner`；再按调用前/后快照与 `registrydomain.LeaseKeySupersedes` 精确计算 `req.LeaseGen`：
     - 若 `owner == ""` 或 `!registrydomain.IsCanonicalLeaseKey(leaseKey)` -> `req.LeaseGen = 0`；
     - 否则记 `prevActive := ctrl.OwnerActiveGen[owner]`、`prevPending := ctrl.OwnerPendingGen[owner]`、`nextOrd := max(prevActive, prevPending) + 1`：
       - **`ClaimGranted`**：若 `beforeHasActive && prevActive > 0 && prevPending == 0 && !registrydomain.LeaseKeySupersedes(leaseKey, beforeMaxActive)` 则复用 `prevActive`，否则取 `nextOrd`；
       - **`ClaimIdempotent`**：查调用后快照 `_, _, afterHasPending, afterMaxPending := registrydomain.OwnerGenerationSnapshot(&dom, req.RunID, req.NodeAddr)`：
         - 若 `afterHasPending && registrydomain.LeaseKeySupersedes(afterMaxPending, leaseKey)`（如老版本升级后旧 `g3` 幂等重试，且已有高世代 `g4` 在队列）：取 `prevActive`（若 `prevActive == 0` 则取 `0`，**绝不误杀高世代 `g4` 的 `OwnerPendingGen` 和 `ActiveDrain`！**）；
         - 否则若 `prevActive > 0 && prevPending == 0` 复用 `prevActive`，其余取 `nextOrd`；
       - **`ClaimQueued`**：若 `beforeHasPending && leaseKey == beforeMaxPending && prevPending > prevActive` 则**直接复用 `prevPending`**（**25s 续期零写放大、零重复 Reminder！**）；否则取 `nextOrd`；
       - **`ClaimRejected` / `ClaimDrainBlocked` / `ClaimNoFit`**：取 `prevActive`（若 `prevActive > 0` 则 `<= prevActive`，否则 `0`）。
   - 第五步：判定 `ClaimOutcome` 与 `DrainHolder*` 投影：
     - `ClaimQueued` -> 调用 `claimQueuedOutcome(ctrl, &dom, req, leaseKey)`：
       - 若 `dom.ActiveDrain == nil` -> `ClaimQueuedNoDrain`；
       - 若 `dom.ActiveDrain.LeaseKey == leaseKey` -> `ClaimQueuedReserved`；
       - 若 `!ctrl.DrainActive || ctrl.DrainHolder != dom.ActiveDrain.LeaseKey` -> 调用 `populateDrainProjection(ctrl, &dom, &req.DrainHolderKey, &req.DrainHolderOwner, &req.DrainHolderGen)` 并返回 **`ClaimQueuedDrainRetargeted`**（完美覆盖 `PendingQueue=[g3,b1]` 时 `g4` 覆盖 `g3` 将 `ActiveDrain` 迁给 `b1`！）；
       - 否则 -> `ClaimQueued`；
     - `ClaimRejected` -> 调用 `claimRejectedOutcome(ctrl, &dom, req)`：
       - 若 `dom.ActiveDrain == nil`：原 `ctrl.DrainActive` 为真返回 `ClaimRejectedDrainCleared`，否则 `ClaimRejected`；
       - 否则记 `holder := dom.ActiveDrain.LeaseKey`：若 `holder == "" || holder == leaseKey || (ctrl.DrainActive && ctrl.DrainHolder == holder)` 返回 `ClaimRejected`；否则调用 `populateDrainProjection(...)` 并返回 `ClaimRejectedDrainRetargeted`（**绝不改写 `req.LeaseKey`！**）。
   - **`populateDrainProjection(ctrl, dom, keyOut, ownerOut, genOut)`**：
     - `holder := dom.ActiveDrain`；`*keyOut = holder.LeaseKey`；
     - `dOwner := registrydomain.OwnerScopeKey(holder.RunID, holder.NodeAddr)`；
     - 若 `dOwner == "" || !registrydomain.IsCanonicalLeaseKey(holder.LeaseKey)` -> `*ownerOut = ""; *genOut = 0`；
     - 否则若 `ctrl.OwnerPendingGen[dOwner] > ctrl.OwnerActiveGen[dOwner]` 复用 `ctrl.OwnerPendingGen[dOwner]`，否则取 `max(ctrl.OwnerActiveGen[dOwner], ctrl.OwnerPendingGen[dOwner]) + 1`。
2. **`ReleaseSlot(ctrl, dom, req)`**：
   - 第一步：若 `req != nil`，立即 `resetReleaseProjection(req)`；
   - 第二步：调用 `registrydomain.Release` **之前**定位被释放 key 的 `(relRunID, relNodeAddr)`：
     - 先查 `dom.Leases`（按 `LeaseID` 或 `LeaseKey`）；
     - 找不到再查 `dom.PendingQueue`（按 `LeaseKey`）；
     - **仍找不到则回退查 `dom.ClaimIssuances[strings.TrimSpace(req.LeaseKey)]`**（覆盖 `ProbeFailed` 已清除 `Leases` 后的 `ReleaseClosed` 路径，彻底消灭 `OwnerActiveGen` 泄漏！）；
   - 第三步：调用 `verdict, resp, err := registrydomain.Release(&dom, l.Policy(), req, l.clock())`；
   - 第四步：计算 `owner := registrydomain.OwnerScopeKey(relRunID, relNodeAddr)`，填入 `req.OwnerKey = owner`；查释放后快照 `hasActive, _, hasPending, _ := registrydomain.OwnerGenerationSnapshot(&dom, relRunID, relNodeAddr)`：
     - `req.RemainingActiveGen = 0`（若 `!hasActive`）；否则 `ctrl.OwnerActiveGen[owner]`；
     - `req.RemainingPendingGen = 0`（若 `!hasPending`）；否则 `ctrl.OwnerPendingGen[owner]`；
     - 若 `verdict == registrydomain.ReleaseReservation && dom.ActiveDrain != nil && dom.ActiveDrain.LeaseKey != strings.TrimSpace(req.LeaseKey)`：调用 `populateDrainProjection(ctrl, &dom, &req.DrainHolderKey, &req.DrainHolderOwner, &req.DrainHolderGen)` 并返回 `ReleaseReservationRetargeted`（**绝不改写 `req.LeaseKey`！**）。

### 步骤 3.5：代码生成、TLC 证明与锁更新命令

```powershell
# 1. 静态检查规格语法 [SPEC001]-[SPEC008]
go run ./cmd/sofa-spec-gen --spec contracts/actors/registry_spec.go --check

# 2. 重新生成 ProcessRegistryActor 生产 Go 代码（严禁手改 *.gen.go）
go run ./cmd/sofa-spec-gen --spec contracts/actors/registry_spec.go --go-out nib/actor/gen/registry

# 3. 增量 TLC 验证并刷新 proofs.lock.json（绝不加 -Force！）
# 注意：因为 registry_spec.go 位于 MergeRegistryCluster 和 TaskRegistryCluster 的 source_specs 中，
# 本命令会依次增量重跑 ProcessRegistry (~380k-490k 状态)、MergeRegistryCluster (546 状态)
# 与 TaskRegistryCluster (当前 ~1.33M 状态，将在 254 压缩)，总耗时约 1-2 分钟，请耐心等待勿中断！
./scripts/verify-tla.ps1 -UpdateLock

# 4. 二次幂等校验：默认 --check-lock 必须毫秒级 SKIP 全绿
./scripts/verify-tla.ps1
```

---

## 4. 绵密四维测试用例设计（全部必写，缺一不可）

### 4.1 形式化正向与负向变异测试（`nib/specgen/formal_registry_supersede_test.go`，`//go:build formal`）

| 编号 | 测试名 | 类型 | 构造 / 变异动作 | 精确断言 |
| :-: | :--- | :---: | :--- | :--- |
| **F1** | `TestFormalProcessRegistry_GeneratedArtifactsMatchSpec` | 一致性 | 内存重生成 `ProcessRegistry.{tla,cfg}` 并与 `verification/tla/generated/` 逐字节比对 | 字节完全一致；漂移即失败 |
| **F2** | `TestFormalProcessRegistry_PositiveAndStateBudget` | 正向 + 防爆炸 | 对正版 `ProcessRegistry.{tla,cfg}` 运行真实 TLC | `ExitCode == 0`、`0 < DistinctStates <= 500000` |
| **F3** | `TestFormalProcessRegistry_NegControl_StaleGenEntersDrainAfterActiveLease` | 负向变异 1 | 变异生成 TLA+：在 `ClaimQueuedReserved` 去掉 `req_lease_gen > state.owner_active_gen[req_owner_key]` 守卫（允许 `g6` 持锁后旧 `g3` 挤入 `PendingQueue`/`ActiveDrain`） | `ExitCode != 0` 且输出精确包含 `Invariant Inv_NoSupersededPendingOrDrain is violated` |
| **F4** | `TestFormalProcessRegistry_NegControl_GrantForgetsToEvictPendingGen` | 负向变异 2 | 变异生成 TLA+：在 `ClaimGranted` 去掉驱逐 `owner_pending_gen <= req_lease_gen` 写操作 | `ExitCode != 0` 且输出精确包含 `Invariant Inv_NoSupersededPendingOrDrain is violated` |
| **F5** | `TestFormalProcessRegistry_NegControl_LegacyZeroGenWritesDrainOwner` | 负向变异 3 | 变异生成 TLA+：允许 `req_lease_gen = 0` 写入 `drain_owner = "o1"` 且 `drain_gen = 0` | `ExitCode != 0` 且输出精确包含 `Invariant Inv_NoSupersededPendingOrDrain is violated` |

### 4.2 生产 Actor 四维单元测试（`nib/actor/gen/registry/stage15_registry_ctrl_test.go`）

#### A. 主流程（Happy Path）
1. **`TestRegistryCtrl_SupersededG3RejectedAfterG6ActiveLease`**：`w1` 上 `g6` (`taskA|g6|a1|c1`) 获批进入 `ActiveLeases` 并离开 `PendingQueue` -> 重放同 `(run1, nodeA)` 旧世代 `g3` (`taskA|g3|a1|c1`) -> 断言 `Granted=false, Pending=false`、`PendingQueue` 为空、`ActiveDrain == nil`、持久化 `RegistryCtrl.OwnerActiveGen[owner] > 0`、`OwnerPendingGen` 无该 owner 条目、`DrainActive == false`。
2. **`TestRegistryCtrl_G6GrantEvictsExistingG3PendingAndDrain`**：`w1` 满载 -> `g3` 入 `PendingQueue` 并持 `ActiveDrain` -> 槽位空闲后 `g6` 获批 -> 断言 `g3` 从 `PendingQueue` 与 `ActiveDrain` 原子驱逐并写入 `ClosedClaims`，`RegistryCtrl.OwnerPendingGen` 中该 owner 被 `MapDelete` 删净且 `DrainOwner == "none"` / `DrainGen == 0`。
3. **`TestRegistryCtrl_QueuedG4SupersedesG3AndRetargetsDrainToB1`**：`w1` 满载 -> `g3`（`o1`）先入队持 `ActiveDrain` -> 无关任务 `b1`（`o2`）再入队形成 `PendingQueue=[g3, b1]` -> `g4`（`o1`）调用 `ClaimSlot` 覆盖 `g3`（走 `ClaimQueuedDrainRetargeted`）-> 断言 `dom.ActiveDrain.LeaseKey == b1`、持久化 `ctrl.DrainHolder == b1`、`ctrl.DrainOwner == OwnerScopeKey(b1)`、`ctrl.OwnerPendingGen[o1] > 0`、`g3` 已闭墓碑，彻底无幽灵 `g3` 残留！
4. **`TestRegistryCtrl_ReleaseZeroesAndDeletesOwnerMaps`**：申请 `g6` -> `ReleaseSlot(g6)` -> 断言持久化 `RegistryCtrl.OwnerActiveGen` 与 `OwnerPendingGen` 均为空（长度 `0`），验证零内存/StateStore 泄漏。
5. **`TestRegistryCtrl_RetargetDoesNotMutateCallerRequestLeaseKey`**：
   - 子用例 (a) **`ClaimRejectedDrainRetargeted`**：`w1` 满载，`g3` 占 `ActiveDrain`，`b1` 在队列尾部，`g6` 在 `w2` 获批后重放 `g3`（触发拒绝并将 `ActiveDrain` 迁给 `b1`）-> 断言调用方传入的 `req.LeaseKey` 仍为 `g3` 未被改写，且 `ctrl.DrainHolder == b1`；
   - 子用例 (b) **`ReleaseReservationRetargeted`**：`w1` 满载，`g3` 占 `ActiveDrain`，`b1` 在队列尾部，调用 `ReleaseSlot(g3)` -> 断言调用方 `req.LeaseKey` 仍为 `g3` 未被改写，且 `ctrl.DrainHolder == b1`、`ctrl.OwnerPendingGen[o1]` 已删净。
6. **`TestRegistryCtrl_PendingRetryRenewalDoesNotAmplifyWrites`**：`g3` 入队持 `ActiveDrain` 后，间隔 25 秒再次重试同一 `g3` -> 断言 `OwnerPendingGen[o1]`、`DrainGen` 与 `DrainEpoch` 均**保持不变**（零递增、零重复注册 Reminder、零写放大）。

#### B. 典型错误流程（Typical Error Flows）
7. **`TestRegistryCtrl_NilAndEmptyRequestsKeepCtrlClean`**：`ClaimSlot(nil)`、空 `LeaseKey`、`ReleaseSlot(nil)`、未知 `LeaseID` 释放 -> 返回预期错误或 `Released=false`，`OwnerActiveGen`/`OwnerPendingGen`/`Drain*` 不产生任何脏键（如 `""` 键）。
8. **`TestRegistryCtrl_LegacyNonCanonicalKeyIsolatesOwnerGen`**：使用非规范旧格式 key（如 `"legacy-key-1"`）入队获取 `ActiveDrain` -> 断言 `DrainActive == true, DrainHolder == "legacy-key-1", DrainOwner == "none", DrainGen == 0`，且 `OwnerPendingGen` 不写入该 key。
9. **`TestRegistryCtrl_NoQueueMissNeverMutatesOwnerMapsOrDrain`**：池满时发 `NoQueue: true` 的 `ClaimSlot` -> 断言返回 `Granted=false, Pending=false`，且 `OwnerActiveGen`/`OwnerPendingGen`/`Drain*` 完全不变。

#### C. 对抗性边缘情况（Adversarial Edge Cases）
10. **`TestRegistryCtrl_Uint64HashGenerationAndSameGenHigherAttempt`**：
    - 子用例 (a)：64 位极大哈希世代（`gen = 12161815182140675737`）入队与获批 -> 断言无 `uint64` 溢出；
    - 子用例 (b)：`t|g6|a1|c1` 在队列中被同世代高 attempt `t|g6|a2|c1` 覆盖 -> 断言 `a1` 被驱逐墓碑化、`a2` 接管队列与 `ActiveDrain`；
    - 子用例 (c)：`t|g6|a2|c1` 获批持锁后重放 `t|g6|a1|c1` -> 断言被拒绝且不污染 `RegistryCtrl`。
11. **`TestRegistryCtrl_UpgradeIdempotentG3DoesNotEvictQueuedG4`**：模拟老版本持久化升级场景（`dom.Leases` 已有 `g3` 但旧 `RegistryCtrl.OwnerActiveGen[o1] == 0`，且新版本 `g4` 已入队占 `ActiveDrain` 与 `OwnerPendingGen[o1] = 1`），此时 `g3` 幂等重试走 `ClaimIdempotent` -> 断言合法高世代 `g4` 的 `OwnerPendingGen` 与 `ActiveDrain` **绝不被误删**！
12. **`TestRegistryCtrl_MultipleActiveLeasesPartialReleasePreservesActiveGen`**：同一 `(run1, nodeA)` 存在两条活跃租约后仅释放其一 -> 断言 `OwnerActiveGen[owner]` 保持非零；释放最后一条后彻底 `MapDelete` 删净。
13. **`TestRegistryCtrl_DeadWorkerProbeFailedAndReleaseClosedCleansOwnerActiveGen`**：`w1` 持有 `g6` 租约后经 `ReportSuspect` + `ReportProbeResults(Healthy=false)` 转为 `DEAD`（`purgeProcessLeases` 清空 `Leases`）-> 断言 `DrainOwner == "none", DrainGen == 0` -> 随后 owner 调用 `ReleaseSlot(LeaseKey: g6)` 走 `ReleaseClosed`（通过 `ClaimIssuanceFence` 回退查到 owner）-> 断言持久化 `len(ctrl.OwnerActiveGen) == 0`（零泄漏！）。
14. **`TestRegistryCtrl_SequentialRequestReuseResetsInternalProjectionFields`**：同一 `&ClaimSlotReq` 变量先用于 `ClaimQueuedReserved`（写入 `json:"-"` 字段），随后仅改字段后顺序复用于 `ClaimNoFit` 与 `ClaimRejected` -> 断言入口清零生效，无上轮 `DrainHolder*`/`LeaseGen` 残留污染。

#### D. 安全与隔离场景（Security & Isolation）
15. **`TestRegistryCtrl_CrossTenantDelimiterInjectionCannotCollideOwners`**：租户 A 使用 `(RunID="run|1", NodeAddr="nodeA")` 与 `(RunID="run\x001", NodeAddr="nodeA")`，租户 B 使用 `(RunID="run", NodeAddr="1|nodeA")` 与 `(RunID="run", NodeAddr="1\x00nodeA")`，租户 A 申请 `g6` 持锁、租户 B 申请 `g3` -> 断言由于 `OwnerScopeKey` 使用长度前缀编码 `len(runID):runID:nodeAddr`，租户 A 的 `g6` **绝不能**跨租户覆盖或误拒租户 B 的 `g3`！
16. **`TestRegistryCtrl_SpoofedWireJSONAndMalformedLeaseKeyCannotForgeSupersession`**：
    - 子用例 (a)：恶意 JSON 显式携带 `"OwnerKey":"o1","LeaseGen":999,"DrainHolderKey":"victim","DrainHolderGen":999` 反序列化到 `ClaimSlotReq`/`ReleaseSlotReq` -> 断言因 `json:"-"` 标签，所有内部投影字段恒为零值，无法从 wire 伪造高世代抢占 `ActiveDrain`；
    - 子用例 (b)：畸形 key（`"t|g99999999999999999999999|a1|c1"` `uint64` 溢出、`"t|g-1|a1|c1"` 负数、`"t|g9|a1|c1|extra"` 多段、`"|g9|a1|c1"` 空前缀）打入 `ClaimSlot` -> 断言 `IsCanonicalLeaseKey == false`，绝不 panic、绝不覆盖合法排队任务、绝不写入 `OwnerPendingGen`。

---

## 5. 验收门禁清单（全部全绿方可提交本片）

1. `go run ./cmd/sofa-spec-gen --spec contracts/actors/registry_spec.go --check` 全绿；
2. `go run ./cmd/hookspurity ./nib/...` 与 `go run ./cmd/nibboundary ./nib/...` 全绿；
3. `go test -race -count=1 ./nib/actor/registry/... ./nib/actor/gen/registry/...` 全绿；
4. `go test -tags formal ./nib/specgen/... -run TestFormalProcessRegistry -count=1 -v` 全绿（含 3 条负向变异反例全红转绿）；
5. `./scripts/verify-tla.ps1`（默认 `--check-lock`，**不加 `-Force`**）全绿且 `ProcessRegistry` 在 `proofs.lock.json` 中 `distinct_states <= 500,000`；
6. `go run ./scripts/check-go-quality.go` 全绿（确认新增/修改函数满足 `funlen <= 80`, `gocognit <= 30` 且 `deadcode` 无新增未达符号）。
