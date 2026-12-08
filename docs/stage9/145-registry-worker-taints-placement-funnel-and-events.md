# 分片 145：`ProcessRegistryActor` 污点集合状态、`Tainted` 准入漏斗、心跳污点回传与四类生命周期事件发布

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md)、[129d-gen-registry-actor-cutover-and-process-cleanup.md](./129d-gen-registry-actor-cutover-and-process-cleanup.md) 与 [worker-taints-tolerations-and-lifecycle-events-design.md](./worker-taints-tolerations-and-lifecycle-events-design.md) §2.1、§2.3、§2.4、§2.5。
> **前置依赖**：`129d`（`ProcessRegistryActor` 模型驱动生成版 `internal/actor/gen/registry` 已硬接线上线，老包 `internal/actor/registry` 仅承载共享协议 DTO 与 `ClientStub`）、`143`（`internal/spec/taints.go` 的 `NormalizeTaintSet` 与 `ToleratesAll`）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：遵循 `129d` 渐进式双轨架构——**仅在老包 `internal/actor/registry/` 中扩充共享协议 DTO（`types.go`）与 `ClientStub.UpdateTaints`（不动老手写状态机逻辑），并在模型驱动线上真源 `contracts/actors/registry_spec.go` + `internal/actor/gen/registry/` 中闭环实现**：
  1. **Worker 污点持久化与动态变更 RPC（`UpdateTaints`）**：
     - `ProcessRecord` 新增 `Taints []string`（`json:"taints,omitempty"`）；`RegisterProcessReq` 新增 `Taints []string`（新注册时校验并写入；同存活 `process_id` 重发 `RegisterProcess` 刷新容量时**保留**既有 `existing.Taints` 不被覆盖）；
     - `HeartbeatResp` 新增 `Taints []string` 与 `TaintsKnown bool`：在正常 `StatusHealthy` 以及 `exists == true && proc.Status == StatusDead`（`FenceRequired: true`）两条分支均回传该 `process_id` 的权威污点快照与 `TaintsKnown: true`，而在 `!exists` 分支返回 `TaintsKnown: false`（保护分片 `147` 旋转重注册瞬态失败时不丢失内存污点）；
     - 新增 Actor 方法 `UpdateTaints(ctx context.Context, req *UpdateTaintsReq) (*UpdateTaintsResp, error)`（并同步挂入 `ClientStub`）：支持 `Mode = "set" | "add" | "remove"`（及 `Add`/`Remove` 组合），校验 token 合法性、`<= 64` 上限、`add ∩ remove == ∅`、不存在返 `ErrWorkerNotFound`、`Status == StatusDead` 返 `ErrWorkerDead`；污点发生实际变更后**无条件调用 `a.reconcileDrain(&state, now)`，且当 `state.ActiveDrain == nil` 时立即补调 `a.ensureDrainReservation(&state, a.drainEligibleClaim(&state), now)`**（既能在打污点封锁时撤除/迁移不再容忍该机器的旧预留，又能在 `untaint` 解封机器时立即为排队中的大规格任务建立 `ActiveDrain` 防饿死预留！）。
  2. **第 7 维调度准入漏斗（`PlacementRejections.Tainted`）、无死信同步租约所有者哨兵与无队列短探针免写放大开关（`ClaimSlotReq.NoQueue`）**：
     - 定义常量 `EphemeralSyncOwnerActorType = "TaskDispatcher"`：当持有租约的机器转 `DEAD` 时，对 `lease.OwnerActorType == EphemeralSyncOwnerActorType` 的短同步 RPC 租约正常清理槽位，但**跳过生成 `PendingDeadAcks` / `OnWorkerDead` 通知**（避免向无 `OnWorkerDead` 的控制面派发器永久死信重试）；
     - `ClaimSlotReq` 新增 `Tolerations []string`、`TaskKind string`（`"worker" | "merge" | "action" | "trap_poll"`，空默认 `"worker"`）与 `NoQueue bool`（为 `true` 时若未命中可用机器，不写入 `state.PendingQueue` 也不触发 `ActiveDrain`；且**仅当 `pruneDeadRecords` 或 `prunePendingClaims` 实际修改了状态时才调用 `saveState`**，彻底消除全污点维护期 `poll_trap` 空探测的 StateStore 写放大！）；
     - `PendingClaim` 新增 `Tolerations []string` 与 `TaskKind string`；
     - `PlacementRejections` 新增 `Tainted int`（`json:"tainted,omitempty"`），在 `rankCandidates`（紧随 `HostDisabled` 之后、`Constraint` 之前）与 `hostsClaimOnEmpty` 中执行 `!corespec.ToleratesAll(tolerations, proc.Taints)` 硬拦截！`Summary()` 更新为包含 `tainted=%d`。
  3. **锁外异步发布 `sofa.worker.events` 四类生命周期事件**：
     - `persistedRegistryState` 新增单调递增 `NextEventSeq uint64`（`json:"next_event_seq,omitempty"`）；`Options` 新增 `EventPublisher WorkerEventPublisher`、`PubSubName string`（默认 `daprhost.PubSubComponentName`）、`WorkerEventsTopic string`（默认 `DefaultWorkerEventsTopic = "sofa.worker.events"`）；事件中的 `Hostname` 统一从 `proc.Attributes["hostname"]` 提取；
     - 在锁内随业务状态一并递增 `NextEventSeq` 构造待发 `[]WorkerLifecycleEvent`，在 **`saveState` 落盘成功且 `a.mu.Unlock()` 释放锁之后** 逐条最佳努力发布至 PubSub（绝不持锁做总线 I/O，发布失败仅记录/忽略绝不回滚已提交租约）：
       1. `KindTaskStarted = "task_started"`：`ClaimSlot` **新分配**租约成功（同 `LeaseKey` 幂等重放不发！）；
       2. `KindWorkerDrained = "drained"`：仅在两类正向跃迁触发（`proc.Status != StatusDead`）：
          - ① `ReleaseSlot` 使 `proc.ActiveSlots` 从 `> 0` 降至 `0`（`Reason = "tasks_completed"`）；
          - ② `RegisterProcess`（首次带非空 `Taints` 注册且 `ActiveSlots == 0`）或 `UpdateTaints` 向 `ActiveSlots == 0` 的存活机器**引入了至少一个此前不在 `prev.Taints` 中的新污点**（`Reason = "tainted_while_idle"`）；
          - **硬性抑制**：幂等重设完全相同的污点集、`untaint` 移除部分/全部污点、以及机器转 `DEAD` 强制清空租约时**绝不发 `drained`**！
       3. `KindTaintsCleared = "taints_cleared"`：存活机器（`proc.Status != StatusDead`）经 `UpdateTaints` 使 `len(prev.Taints) > 0 && len(next.Taints) == 0`（显式填 `Taints: []string{}, Tainted: false`）；
       4. `KindLivenessChanged = "liveness_changed"`：
          - `ReportSuspect` 或周期 `ReminderCall` 静默超时使 `HEALTHY -> SUSPECT`；
          - `applyProbeOutcomeLocked` / `ReportProbeResults` 连续失败达阈值使 `SUSPECT -> DEAD`（附 `PurgedLeases: len(purged)`）；
          - `Heartbeat`、**同 `process_id` 重调 `RegisterProcess` 容量刷新（当原状态为 `StatusSuspect` 时）**、或 `applyProbeOutcomeLocked` 探测成功使 `SUSPECT -> HEALTHY`（自愈恢复）。
- **严禁触碰的禁区**：
  - **严禁**修改 `internal/third_party/wontonsched/*`！
  - **严禁**手改 `*.gen.go`（必须更新 `contracts/actors/registry_spec.go` 后运行 `sofa-spec-gen` 与 `./scripts/verify-tla.ps1 -UpdateLock`），也**严禁**回退去维护老包 `internal/actor/registry` 中的旧手写状态机逻辑（老包仅更新共享协议 `types.go` 与 `ClientStub.UpdateTaints`）。
  - **严禁**在本分片修改 `contracts/actors/`、`internal/actor/registry/`（仅协议类型/客户端桩）与 `internal/actor/gen/registry/` 以外的业务包。

---

## 2. 精确修改文件清单（共享协议 DTO + 模型驱动 `gen/registry`）

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/actor/registry/types.go`（及 `ClientStub` 所在文件） | 扩充全仓共享协议类型：`DefaultWorkerEventsTopic`、`TaintUpdateMode`、`UpdateTaintsReq`/`Resp`、`ErrWorkerNotFound`/`ErrWorkerDead`、`ProcessRecord.Taints`、`RegisterProcessReq.Taints`、`HeartbeatResp.{Taints,TaintsKnown}`、`ClaimSlotReq.{Tolerations,TaskKind,NoQueue}`、`PendingClaim.{Tolerations,TaskKind}`、`PlacementRejections.Tainted`、`WorkerLifecycleEvent`、`WorkerEventPublisher` 与 `ClientStub.UpdateTaints` |
| Modify | `contracts/actors/registry_spec.go` + 生成产物 | 仅引入 **1-bit 零值安全布尔控制态投影**（`WorkerTainted map[string]bool` 标记 `len(proc.Taints) > 0`；完整 `[]string` 污点集合仅保存在 `RegistryDomain` 中，**严禁将 `[]string` 污点切片塞入 `RegistryCtrl` 导致 TLC 状态空间爆炸**！）；新增 `OnUpdateTaints` RPC 动作（覆盖排空预留保持/撤除迁移/解封新建三分支，确保 `DrainPhase == "RESERVED"` 时目标机器始终满足持有者容忍关系；参数非法/不存在/`DEAD` 由 `DomainLogic` 直接返回 `ErrWorkerNotFound`/`ErrWorkerDead` 精确错误哨兵而非 `s.Require`），重新生成 `internal/actor/gen/registry/*.gen.go`、`ProcessRegistry.tla` 与 `proofs.lock.json` |
| Modify | `internal/actor/gen/registry/domain/*.go` | 纯领域 `rankCandidates` 增加 `!corespec.ToleratesAll(req.Tolerations, proc.Taints)` → `outcome.rejections.Tainted++`；`hostsClaimOnEmpty`、`upsertPendingClaim`、`UpdateTaints` 排空预留双向复核、`NoQueue`、`EphemeralSyncOwnerActorType` 与待发 `[]WorkerLifecycleEvent` 纯计算（`0` 告警通过 `cmd/hookspurity`） |
| Modify | `internal/actor/gen/registry/effects.go`、`actor.go` | 锁外最佳努力发布 `publishWorkerEvents` 至 `sofa.worker.events` |
| Modify | `internal/actor/gen/registry/scheduler_test.go`、`registry_test.go` | 全矩阵污点子集调度、排空预留驱逐、`NoQueue`、心跳回传以及 4 类生命周期事件的正反例单测 |

---

## 3. 保姆级 TDD 执行步骤

### Step 1（Red）：先在 `scheduler_test.go` 与 `registry_test.go` 编写失败单测

1. **污点准入与排空预留联动单测（`scheduler_test.go`）**：
   - 无污点机器 `w-clean` 与带污点 `["gpu", "canary"]` 机器 `w-tainted`：
     - 无 `Tolerations` 任务只能落 `w-clean`；当 `w-clean` 满载后，该任务排队且 `Rejections.Tainted == 1`、`Rejections.CPUMemory == 1`；
     - `Tolerations: ["gpu"]`（仅部分容忍，缺少 `"canary"`）仍被 `w-tainted` 拒绝（`Tainted == 1`）；
     - `Tolerations: ["canary", "gpu", "extra"]`（超集容忍）成功调度至 `w-tainted`！
   - `ActiveDrain` 双向联动：① 队首大规格任务在 `w-1` 上持有 `ActiveDrain` 预留，给 `w-1` 打上未容忍的 `["upgrading"]` 后，`state.ActiveDrain` 立即从 `w-1` 撤除/迁移；② 全集群均带污点导致大规格排队任务 `ActiveDrain == nil` 时，对 `w-1` 执行 `untaint` 清空污点后，**同一 `UpdateTaints` 回合立即在 `w-1` 上建立 `ActiveDrain` 预留**，阻止后续小任务插队饿死大任务！
   - `ClaimSlotReq{NoQueue: true}` 在无可用机器时返回 `Granted: false, Pending: false`、`PendingQueue` 保持为空，且当无过期记录清理时不触发 `StateManager.Save` 写盘；`OwnerActorType: EphemeralSyncOwnerActorType` 的租约在机器转 `DEAD` 时正常清零 `ActiveSlots` 但 `PendingDeadAcks` 保持为空。
2. **污点管理、心跳回传与四类事件单测（`registry_test.go`）**：
   - 注入内存 `recordingEventPublisher`，验证：
     - 新任务 `ClaimSlot` 发出 1 条 `task_started`；同一 `LeaseKey` 重调 `ClaimSlot` **不重复发** `task_started`；
     - 机器有 2 个任务时打污点 `["upgrading"]`：不提前发 `drained`；释放第 1 个任务（`2 -> 1`）不发 `drained`；释放第 2 个任务（`1 -> 0`）立即发出 1 条 `drained`（`reason == "tasks_completed"`, `tainted == true`, `taints == ["upgrading"]`）；
     - 机器处于 `0` 任务时：首次打污点 `["upgrading"]` → 发 1 条 `drained`（`reason == "tainted_while_idle"`）；幂等重调 `PUT ["upgrading"]` → **0 条新事件**；追加新污点 `PATCH add=["maint"]` → 发 1 条 `drained`（`reason == "tainted_while_idle"`）；移除单个污点 `PATCH remove=["maint"]`（仍剩 `["upgrading"]`）→ **0 条 `drained`、0 条 `taints_cleared`**；执行 `PUT []` 清空全部污点 → **0 条 `drained`、精确 1 条 `taints_cleared`（`previous_taints == ["upgrading"]`）**！
     - 健康跃迁：`HEALTHY -> SUSPECT` 发 `liveness_changed(status="SUSPECT")`；Ping 恢复与 `SUSPECT` 状态下重调 `RegisterProcess` 刷新均发 `liveness_changed(status="HEALTHY")`；连续探活失败 `SUSPECT -> DEAD`（哪怕当时挂着 2 个活跃租约被清空为 0）→ **精确发 1 条 `liveness_changed(status="DEAD", purged_leases=2)`，绝不发 `drained`**！
     - `Heartbeat` 在 `StatusHealthy` 及 `exists && StatusDead`（`FenceRequired: true`）时均返回 `TaintsKnown: true` 与最新 `Taints`，在未知 `process_id`（`!exists`）时返回 `TaintsKnown: false`；对 `DEAD` 机器调用 `UpdateTaints` 返回 `errors.Is(err, ErrWorkerDead)`。

运行红灯验证：
```powershell
go test ./internal/actor/gen/registry/... -count=1
```

---

### Step 2（Green）：实现 `registry/types.go`、`contracts/actors/registry_spec.go` 与 `internal/actor/gen/registry`

1. **`WorkerLifecycleEvent` 统一总线载荷结构（共享协议包 `internal/actor/registry/types.go`）**：
   ```go
   const DefaultWorkerEventsTopic = "sofa.worker.events"

   const (
       WorkerEventTaskStarted     = "task_started"
       WorkerEventDrained         = "drained"
       WorkerEventTaintsCleared   = "taints_cleared"
       WorkerEventLivenessChanged = "liveness_changed"
   )

   type WorkerLifecycleEvent struct {
       EventID        string    `json:"event_id"`
       Seq            uint64    `json:"seq"`
       Kind           string    `json:"kind"`
       ProcessID      string    `json:"process_id"`
       AppID          string    `json:"app_id,omitempty"`
       Hostname       string    `json:"hostname,omitempty"`
       Timestamp      time.Time `json:"timestamp"`
       ActiveSlots    int       `json:"active_slots"`
       MaxConcurrency int       `json:"max_concurrency"`
       Taints         []string  `json:"taints"`
       Tainted        bool      `json:"tainted"`
       // task_started fields
       LeaseID  string `json:"lease_id,omitempty"`
       LeaseKey string `json:"lease_key,omitempty"`
       TaskKind string `json:"task_kind,omitempty"`
       RunID    string `json:"run_id,omitempty"`
       NodeAddr string `json:"node_addr,omitempty"`
       // drained & liveness_changed fields
       Reason         string   `json:"reason,omitempty"`
       PreviousTaints []string `json:"previous_taints,omitempty"`
       PrevStatus     string   `json:"prev_status,omitempty"`
       Status         string   `json:"status,omitempty"`
       PurgedLeases   int      `json:"purged_leases,omitempty"`
   }
   ```
   注：`Taints` 字段在序列化前若为 `nil` 一律置为 `[]string{}`，确保 JSON 始终为 `[]` 而非 `null`。
2. **`hasIntroducedNewTaint(prev, next []string) bool`**：
   - 遍历 `next`，只要存在任意元素不在 `prev` 中即返回 `true`，否则返回 `false`。只有当 `proc.Status != StatusDead && proc.ActiveSlots == 0 && hasIntroducedNewTaint(prev, next)` 时才触发 `reason = "tainted_while_idle"` 的 `drained` 事件！
3. **全路径深拷贝保护（防 `actorrt.CloneDomain` 内存快照切片别名污染）**：
   - `RegistryDomain.Clone()`（`internal/actor/gen/registry/domain/state.go`）：`maps.Clone(d.Processes)` 仅浅拷贝结构体值，必须遍历克隆后的 map 对每条记录执行 `p.Taints = slices.Clone(p.Taints)`（及 `Attributes` / `Devices`）；
   - `clonePendingQueue`（`internal/actor/gen/registry/domain/`）：同步执行 `out[i].Tolerations = slices.Clone(claim.Tolerations)`；
   - `QueryListProcesses`：拷贝 `ProcessRecord` 时同样执行 `p.Taints = slices.Clone(p.Taints)`。
4. **锁外事件发布桥接（外层 `internal/actor/gen/registry/{effects,actor}.go`）**：
   - `RegistryDomain` 维护单调递增 `NextEventSeq uint64` 并在纯领域转移中产出本回合待发事件切片（暂存于领域返回或外层回合收集槽，严禁在 `domain/` 包做 PubSub I/O），在 `SaveAtomic` 落盘成功并释放 `a.turnMu` 后由外层适配器最佳努力发布至 `sofa.worker.events`。

---

### Step 3（Verify）：双端生成、纯度检查、TLC 锁校验与全仓测试门禁

```powershell
# 1. 重新生成生产 Go 状态机并更新/校验 TLA+ 证明指纹账本（必须先跑 --go-out 写盘，再跑 verify-tla！）
go run ./cmd/sofa-spec-gen --spec contracts/actors/registry_spec.go --go-out internal/actor/gen/registry
./scripts/verify-tla.ps1 -UpdateLock
gofmt -s -w contracts/actors internal/actor/registry internal/actor/gen/registry
./scripts/verify-tla.ps1

# 2. 领域纯度静态检查（0 告警）
go run ./cmd/hookspurity ./internal/actor/gen/registry/...

# 3. 竞态与全仓回归测试
go vet ./...
go test -v -race ./internal/actor/gen/registry/... ./internal/actor/registry/... -count=1
go test ./... -count=1
```
