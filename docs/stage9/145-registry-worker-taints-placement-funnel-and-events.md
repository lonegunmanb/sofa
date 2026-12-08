# 分片 145：`ProcessRegistryActor` 污点集合状态、`Tainted` 准入漏斗、心跳污点回传与四类生命周期事件发布

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [worker-taints-tolerations-and-lifecycle-events-design.md](./worker-taints-tolerations-and-lifecycle-events-design.md) §2.1、§2.3、§2.4、§2.5。
> **前置依赖**：`143`（`internal/spec/taints.go` 的 `NormalizeTaintSet` 与 `ToleratesAll`）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：**仅修改 `internal/actor/registry/` 单包**，在生产 `ProcessRegistryActor` 中闭环实现：
  1. **Worker 污点持久化与动态变更 RPC（`UpdateTaints`）**：
     - `ProcessRecord` 新增 `Taints []string`（`json:"taints,omitempty"`）；`RegisterProcessReq` 新增 `Taints []string`（新注册时校验并写入；同存活 `process_id` 重发 `RegisterProcess` 刷新容量时**保留**既有 `existing.Taints` 不被覆盖）；
     - `HeartbeatResp` 新增 `Taints []string` 与 `TaintsKnown bool`：在正常 `StatusHealthy` 以及 `exists == true && proc.Status == StatusDead`（`FenceRequired: true`）两条分支均回传该 `process_id` 的权威污点快照，支撑分片 `147` 的 `selfFenceAndRotate` 无损继承；
     - 新增 Actor 方法 `UpdateTaints(ctx context.Context, req *UpdateTaintsReq) (*UpdateTaintsResp, error)`（并同步挂入 `ClientStub`）：支持 `Mode = "set" | "add" | "remove"`（及 `Add`/`Remove` 组合），校验 token 合法性、`<= 64` 上限、`add ∩ remove == ∅`、不存在返 `ErrWorkerNotFound`、`Status == StatusDead` 返 `ErrWorkerDead`；污点变更后立即复核 `state.ActiveDrain`——若 `ActiveDrain.TargetProcessID == processID` 且队首不再满足 `hostsClaimOnEmpty`，清除该预留并重算 `ensureDrainReservation`。
  2. **第 7 维调度准入漏斗（`PlacementRejections.Tainted`）与无队列短探针开关（`ClaimSlotReq.NoQueue`）**：
     - `ClaimSlotReq` 新增 `Tolerations []string`、`TaskKind string`（`"worker" | "merge" | "action" | "trap_poll"`，空默认 `"worker"`）与 `NoQueue bool`（为 `true` 时若未命中可用机器，不写入 `state.PendingQueue` 也不触发 `ActiveDrain`，供分片 `146` 的 `poll_trap` 单次 Tick 使用）；
     - `PendingClaim` 新增 `Tolerations []string` 与 `TaskKind string`；
     - `PlacementRejections` 新增 `Tainted int`（`json:"tainted,omitempty"`），在 `rankCandidates`（紧随 `HostDisabled` 之后、`Constraint` 之前）与 `hostsClaimOnEmpty` 中执行 `!corespec.ToleratesAll(tolerations, proc.Taints)` 硬拦截！`Summary()` 更新为包含 `tainted=%d`。
  3. **锁外异步发布 `sofa.worker.events` 四类生命周期事件**：
     - `persistedRegistryState` 新增单调递增 `NextEventSeq uint64`（`json:"next_event_seq,omitempty"`）；`Options` 新增 `EventPublisher WorkerEventPublisher`、`PubSubName string`（默认 `daprhost.PubSubComponentName`）、`WorkerEventsTopic string`（默认 `DefaultWorkerEventsTopic = "sofa.worker.events"`）；
     - 在锁内随业务状态一并递增 `NextEventSeq` 构造待发 `[]WorkerLifecycleEvent`，在 **`saveState` 落盘成功且 `a.mu.Unlock()` 释放锁之后** 逐条最佳努力发布至 PubSub（绝不持锁做总线 I/O，发布失败仅记录/忽略绝不回滚已提交租约）：
       1. `KindTaskStarted = "task_started"`：`ClaimSlot` **新分配**租约成功（同 `LeaseKey` 幂等重放不发！）；
       2. `KindWorkerDrained = "drained"`：仅在两类正向跃迁触发（`proc.Status != StatusDead`）：
          - ① `ReleaseSlot` 使 `proc.ActiveSlots` 从 `> 0` 降至 `0`（`Reason = "tasks_completed"`）；
          - ② `RegisterProcess`（首次带非空 `Taints` 注册且 `ActiveSlots == 0`）或 `UpdateTaints` 向 `ActiveSlots == 0` 的存活机器**引入了至少一个此前不在 `prev.Taints` 中的新污点**（`Reason = "tainted_while_idle"`）；
          - **硬性抑制**：幂等重设完全相同的污点集、`untaint` 移除部分/全部污点、以及机器转 `DEAD` 强制清空租约时**绝不发 `drained`**！
       3. `KindTaintsCleared = "taints_cleared"`：存活机器（`proc.Status != StatusDead`）经 `UpdateTaints` 使 `len(prev.Taints) > 0 && len(next.Taints) == 0`；
       4. `KindLivenessChanged = "liveness_changed"`：
          - `ReportSuspect` 或周期 `ReminderCall` 静默超时使 `HEALTHY -> SUSPECT`；
          - `applyProbeOutcomeLocked` / `ReportProbeResults` 连续失败达阈值使 `SUSPECT -> DEAD`（附 `PurgedLeases: len(purged)`）；
          - `Heartbeat` 或 `applyProbeOutcomeLocked` 探测成功使 `SUSPECT -> HEALTHY`（自愈恢复）。
- **严禁触碰的禁区**：
  - **严禁**修改 `internal/third_party/wontonsched/*`！
  - **严禁**在本分片修改 `internal/actor/registry/` 以外的包（若外部测试对 `PlacementRejections.Summary()` 精确字符串有断言，先用 `Select-String "host_disabled="` 核实，仅 `internal/cli/workers_cmd.go` 自带独立镜像不受影响）。

---

## 2. 精确修改文件清单（仅 `internal/actor/registry/` 单包）

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/actor/registry/types.go` | `DefaultWorkerEventsTopic`、`TaintUpdateMode`、`UpdateTaintsReq`/`Resp`、`ErrWorkerNotFound`/`ErrWorkerDead`、`ProcessRecord.Taints`、`RegisterProcessReq.Taints`、`HeartbeatResp.{Taints,TaintsKnown}`、`ClaimSlotReq.{Tolerations,TaskKind,NoQueue}`、`PendingClaim.{Tolerations,TaskKind}`、`PlacementRejections.Tainted`、`WorkerLifecycleEvent` 与 `WorkerEventPublisher` |
| Modify | `internal/actor/registry/scheduler.go` | `rankCandidates` 增加 `!corespec.ToleratesAll(req.Tolerations, proc.Taints)` → `outcome.rejections.Tainted++`；`hostsClaimOnEmpty` 与 `upsertPendingClaim` 同步纳入 `Tolerations` |
| Modify | `internal/actor/registry/actor.go` | `UpdateTaints`、`RegisterProcess`、`Heartbeat`、`ClaimSlot`（含 `NoQueue` 与 `task_started`）、`ReleaseSlot`（`1 -> 0` `drained`）、`ReportSuspect`/`ReminderCall`/`ReportProbeResults`（`liveness_changed`，且 `DEAD` 清租约不发 `drained`）、`ClientStub.UpdateTaints` 与锁外 `publishWorkerEvents` |
| Modify | `internal/actor/registry/scheduler_test.go`、`registry_test.go` | 全矩阵污点子集调度、排空预留驱逐、`NoQueue`、心跳回传以及 4 类生命周期事件的正反例单测 |

---

## 3. 保姆级 TDD 执行步骤

### Step 1（Red）：先在 `scheduler_test.go` 与 `registry_test.go` 编写失败单测

1. **污点准入与排空预留联动单测（`scheduler_test.go`）**：
   - 无污点机器 `w-clean` 与带污点 `["gpu", "canary"]` 机器 `w-tainted`：
     - 无 `Tolerations` 任务只能落 `w-clean`；当 `w-clean` 满载后，该任务排队且 `Rejections.Tainted == 1`、`Rejections.CPUMemory == 1`；
     - `Tolerations: ["gpu"]`（仅部分容忍，缺少 `"canary"`）仍被 `w-tainted` 拒绝（`Tainted == 1`）；
     - `Tolerations: ["canary", "gpu", "extra"]`（超集容忍）成功调度至 `w-tainted`！
   - `ActiveDrain` 联动：队首大规格任务原本在 `w-1` 上持有 `ActiveDrain` 预留，运维调用 `UpdateTaints` 给 `w-1` 打上该队首未容忍的 `["upgrading"]` 后，`state.ActiveDrain` 立即从 `w-1` 撤除（或转移至另一台可容忍机器 `w-2`）；
   - `ClaimSlotReq{NoQueue: true}` 在无可用机器时返回 `Granted: false, Pending: false`，且 `ListProcesses` 的 `PendingQueue` 保持为空。
2. **污点管理、心跳回传与四类事件单测（`registry_test.go`）**：
   - 注入内存 `recordingEventPublisher`，验证：
     - 新任务 `ClaimSlot` 发出 1 条 `task_started`；同一 `LeaseKey` 重调 `ClaimSlot` **不重复发** `task_started`；
     - 机器有 2 个任务时打污点 `["upgrading"]`：不提前发 `drained`；释放第 1 个任务（`2 -> 1`）不发 `drained`；释放第 2 个任务（`1 -> 0`）立即发出 1 条 `drained`（`reason == "tasks_completed"`, `tainted == true`, `taints == ["upgrading"]`）；
     - 机器处于 `0` 任务时：首次打污点 `["upgrading"]` → 发 1 条 `drained`（`reason == "tainted_while_idle"`）；幂等重调 `PUT ["upgrading"]` → **0 条新事件**；追加新污点 `PATCH add=["maint"]` → 发 1 条 `drained`（`reason == "tainted_while_idle"`）；移除单个污点 `PATCH remove=["maint"]`（仍剩 `["upgrading"]`）→ **0 条 `drained`、0 条 `taints_cleared`**；执行 `PUT []` 清空全部污点 → **0 条 `drained`、精确 1 条 `taints_cleared`（`previous_taints == ["upgrading"]`）**！
     - 健康跃迁：`HEALTHY -> SUSPECT` 发 `liveness_changed(status="SUSPECT")`；Ping 恢复 `SUSPECT -> HEALTHY` 发 `liveness_changed(status="HEALTHY")`；连续探活失败 `SUSPECT -> DEAD`（哪怕当时挂着 2 个活跃租约被清空为 0）→ **精确发 1 条 `liveness_changed(status="DEAD", purged_leases=2)`，绝不发 `drained`**！
     - `Heartbeat` 在 `StatusHealthy` 及 `StatusDead`（`FenceRequired: true`）时均返回 `TaintsKnown: true` 与最新 `Taints`；对 `DEAD` 机器调用 `UpdateTaints` 返回 `errors.Is(err, ErrWorkerDead)`。

运行红灯验证：
```powershell
go test ./internal/actor/registry/... -count=1
```

---

### Step 2（Green）：实现 `types.go`、`scheduler.go` 与 `actor.go`

1. **`WorkerLifecycleEvent` 统一总线载荷结构（`internal/actor/registry/types.go`）**：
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
3. **`ListProcesses` 深拷贝保护**：
   - 在 `ListProcesses` 拷贝 `ProcessRecord` 时同步执行 `p.Taints = cloneStrings(p.Taints)`，防止调用方原地篡改内存切片。

---

### Step 3（Verify）：全套验收命令

```powershell
gofmt -s -w internal/actor/registry
go vet ./...
go test ./... -count=1
```
