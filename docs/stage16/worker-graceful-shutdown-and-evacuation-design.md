# Stage 16 总体设计：`nib worker` 优雅关机与任务级热迁移协议

> **文档角色**：Stage 16（`264`–`272`，关联 Issue [#160](https://github.com/lonegunmanb/sofa/issues/160)）的架构与协议唯一真源。
> **适用范围**：`nib/daprhost`、`cmd/nib`、`nib/worker`、`nib/actor/registry`、`nib/actor/task`、`nib/server`、`internal/cli`、`internal/server`、`internal/actor/run` 及对应 TLA+ 形式化模型。

---

## 1. 问题陈述与设计原则

### 1.1 现状缺陷
1. `cmd/nib/main.go:19` 仅通过 `signal.NotifyContext(context.Background(), os.Interrupt)` 监听 `SIGINT`，**未监听 `SIGTERM`**；容器/systemd/Kubernetes 下发 `SIGTERM` 会直接硬杀 `nib worker`。
2. `nib/daprhost/manager.go:863-882` 启动托管 `daprd`/`scheduler` 时未配置进程组隔离，交互式 `Ctrl+C` 会直接杀死 `daprd`，导致 `runWithWatch` 中断退出，无法支撑排空期间的 `/pause_task`、`Checkpoint()` 与 PubSub 通信。
3. 即便收到 `SIGINT`，`cmd/nib/worker_cmd.go` 会立刻取消 `ctx` 并调用 `TaskWorker.Stop()`，强制中止所有在途任务而不做协作 checkpoint 落盘，最终被控制面心跳超时误判为 `DEAD`。

### 1.2 核心设计原则
1. **双信号 + 进程组隔离 + 二次强退**：`daprhost` 为子进程隔离进程组（Unix `Setpgid: true` / Windows `CREATE_NEW_PROCESS_GROUP`）；`cmd/nib` 同时监听 `SIGINT` 与 `SIGTERM`（注：Windows 下 `signal.Notify` 可注册 `syscall.SIGTERM`，但控制台实际投递 `os.Interrupt`）。首次收到信号进入无限等待协作暂停；二次收到信号立即强退。
2. **`nib` 工作面原生任务级疏散**：编排落在 `nib` 层（`ProcessRegistryActor` + `TaskActor` + `TaskWorker` + `nib/server` `EvacuationCoordinator`），严守 `[NIB001]`/`[NIB002]`；粒度精确到**该 worker 上的在途任务**，绝不调用 #149 全局 `SystemPause` 波及其他健康 worker。
3. **免标 `DEAD` 且不新增 `ProcessStatus` 枚举**：保留 `HEALTHY` / `SUSPECT` / `DEAD` 三态，引入受保护的系统污点 `nib.system/shutting-down`（禁止外部 `untaint` 移除）。当 worker 携带该污点且 `ActiveSlots == 0` 时（无论处于 `HEALTHY` 还是 `SUSPECT`），通过 `ArchiveShutdownWorker` 及探活分支**静默归档**；若 `ActiveSlots > 0` 时崩溃则照常 `SUSPECT -> DEAD` 兜底。
4. **“先 `POST /pause_task`、后 `TaskActor.PauseTask`”的正确协作暂停时序**：`TaskActor` 永不主动调用 worker，且 `taskdomain.Pause` 会立刻清空活跃租约导致后续 `Checkpoint()` 被拒。因此 `EvacuationCoordinator` 必须在异步协程中**先调 `Workers.PauseTask`（`POST /pause_task`）等待 worker 完成协作 checkpoint 落盘并释放本地执行，再调 `Tasks.PauseTask(Source=evacuation)`** 触发租约释放与收敛至 `PAUSED`。
5. **无状态抗重启与跨进程暂停归属隔离**：`worker.shutdown_completed` 携带本次排空快照 `ActiveTasks`，使 `EvacuationCoordinator` 在 `nib server` 重启或 HA 多副本分流下仍 100% 无状态可恢复；通过 `PauseSource` 单调升级 + `ProcessRegistryActor.AutoResumeBlocked` 锁存，在嵌入式与分布式模式下均严格隔离手动暂停、#149 全局 `SystemPause` 与 #150 `E-Stop`。

---

## 2. 端到端协议时序

```mermaid
sequenceDiagram
    participant OS as OS (SIGINT/SIGTERM)
    participant W as nib worker (TaskWorker)
    participant Bus as Dapr PubSub (nib.worker.shutdown)
    participant EC as nib/server EvacuationCoordinator
    participant Reg as ProcessRegistryActor
    participant Task as TaskActor (per active task)

    OS->>W: 1st SIGINT / SIGTERM (daprd 独立进程组不受影响)
    Note over W: 1. w.mu 原子 OnBeginShutdown()<br/>Draining=true (拒接新单 503 WORKER_DRAINING)<br/>快照 active_tasks; 保持心跳、HTTP 与 daprd 存活
    W->>Bus: Publish worker.shutdown_requested(process_id, active_tasks)
    Bus->>EC: Deliver worker.shutdown_requested
    EC->>Reg: UpdateTaints(Add: ["nib.system/shutting-down"], System=true)
    Note over Reg: 立即阻断新调度 + reconcileDrain
    EC->>Reg: ListProcesses() 核对属于该 process_id 的活跃 Leases
    Note over EC: PubSub handler 立即返回 ack;<br/>异步启动去重 per-task 疏散协程
    par 每个核验通过的在途任务（异步）
        EC->>W: POST /pause_task (协作暂停, 可重试/幂等依赖 ControlRetained)
        W->>Task: Checkpoint() (此时租约仍活跃, 落盘成功!)
        W-->>EC: 200 OK (Paused handoff confirmed)
        EC->>Task: PauseTask(Source=evacuation, ExpectedProcessID=process_id)
        Task->>Reg: ReleaseSlot(LeaseID) -> ClosedClaims
        Task->>Task: ConfirmRelease -> PAUSED (PauseSource=evacuation)
    end
    Note over W: 所有 4 处 w.active 归零点触发 notifyDrainedLocked()<br/>ActiveTasks() == 0 (无限等待直至归零或二次信号)
    W->>Bus: Publish worker.shutdown_completed(process_id, active_tasks)
    W->>W: Stop() -> svc.Stop() -> mgr.Stop() -> Exit(0)
    Bus->>EC: Deliver worker.shutdown_completed
    EC->>Reg: ArchiveShutdownWorker(process_id) (静默归档, 不标 DEAD)
    Note over EC: 校验 !EmergencyStop 且 !AutoResumeBlocked (工作面锁存)
    loop 合并内存集合与 event.ActiveTasks, 逐一 GetTask 核验
        Note over EC: 仅 Status==PAUSED && PauseSource==evacuation<br/>&& EvacuationProcessID==process_id 才允许恢复
        EC->>Task: ResumeTask(Source=evacuation, EvacuationProcessID=process_id)
        Note over Task: PAUSED -> QUEUED (Attempt++)
        EC->>EC: Dispatcher.TrackTask(taskID, gen) + Dispatcher.Wake()
    end
    Note over EC: 调度至其他健康 worker 或进入 QUEUED_SLOT 等待新 worker
```

---

## 3. 关键契约与数据结构

### 3.1 系统污点与 PubSub 协议（`nib/actor/registry/types.go`）
- **系统保留污点**：`TaintShuttingDown = "nib.system/shutting-down"`（合法符合 `model.NormalizeTaints`）。
  - **防误清除保护**：在 `nib/actor/registry/domain/logic.go` 的 `UpdateTaints` 中，外部常规 `Set`/`Remove`（如 `sofa workers untaint --all`）**必须保留已存在的 `TaintShuttingDown`**（除非显式设置内部标志 `AllowSystemTaintMutation: true`），防止运维误操作把正在关机的 worker 重新放回调度池或导致后续归档失败。
- **PubSub 主题**：`TopicWorkerShutdown = "nib.worker.shutdown"`（复用 `daprhost.PubSubComponentName`）。
  - 在独立 `nib server` 中由 `nib/server/server.go` 订阅；
  - 在嵌入式 `sofa server --dev` 中（`nibSrv.StartInternal` 未启动），由 `internal/server/server.go` 订阅并转发至 `nibSrv.HandleWorkerShutdownEvent`。
- **事件结构**：
  ```go
  const (
      WorkerShutdownEventRequested = "shutdown_requested"
      WorkerShutdownEventCompleted = "shutdown_completed"
  )

  type ShutdownTaskRef struct {
      TaskID     string `json:"task_id"`
      Generation uint64 `json:"generation"`
      Attempt    uint64 `json:"attempt"`
      LeaseID    string `json:"lease_id"`
      LeaseKey   string `json:"lease_key"`
  }

  type WorkerShutdownEvent struct {
      EventID     string            `json:"event_id"`
      Kind        string            `json:"kind"` // shutdown_requested | shutdown_completed
      ProcessID   string            `json:"process_id"`
      AppID       string            `json:"app_id"`
      // shutdown_requested 携带关机时刻本机在跑任务快照；
      // shutdown_completed 同样携带该排空快照，使 EvacuationCoordinator 跨重启/多副本 100% 无状态可恢复。
      ActiveTasks []ShutdownTaskRef `json:"active_tasks,omitempty"`
      Timestamp   time.Time         `json:"timestamp"`
  }
  ```

### 3.2 `ProcessRegistryActor` 静默归档与全局自动恢复锁存（不新增 `ProcessStatus`）
1. **静默归档 RPC `ArchiveShutdownWorker`**：
   - 前置条件：不存在 → 幂等 `ArchiveAlreadyGone`；`StatusDead` → `ArchiveRejectedDead`；无 `TaintShuttingDown` → `ArchiveRejectedNotShuttingDown`；`ActiveSlots > 0` 或存在活租约 → `ArchiveRejectedActiveSlots`。
   - 动作：`clearDrainFor(st, "", processID)` + `delete(st.Processes, processID)`；不标 `StatusDead`、不入队 `PendingDeadAcks`、不发 `liveness_changed -> DEAD`。
2. **探活兜底覆盖 `HEALTHY` 与 `SUSPECT` 双态**：
   - 竞态防御：在 `OnBeginShutdown` 与 `UpdateTaints` 之间的极短窗口，`Dispatcher.dispatchGranted` 收到 `503 WORKER_DRAINING` 时**跳过 `reportSuspect`**（仍正常回滚释放租约）。
   - 同时，在 `Sweep` 与 `applyProbeOutcome` 中，对**无论是 `StatusHealthy`（超 `SuspectTimeout`）还是 `StatusSuspect`（发探针前或探针失败时）**、只要满足 `slices.Contains(proc.Taints, TaintShuttingDown) && proc.ActiveSlots == 0`，一律静默归档免标 `DEAD`；若 `ActiveSlots > 0` 则仍正常 `SUSPECT -> DEAD` 兜底。
3. **工作面 `AutoResumeBlocked` 锁存（解决分布式 `--nib-endpoint` #149 隔离）**：
   - 仿照 `#150` `EmergencyStop`（纯域状态、不进 `RegistryCtrl`、零 TLA+ 状态膨胀），在 `ProcessRegistryActor` 新增轻量的 `SetAutoResumeBlocked(blocked bool)` / 持久化布尔字段 `AutoResumeBlocked`（同步暴露在 `nib/server` REST API）；
   - `sofa` 的 `OperatorActor` 在开启/关闭 #149 全局 `SystemPause` 时同步调用它，从而在**单机嵌入式与多机分布式部署**下都能 100% 阻断 `EvacuationCoordinator` 绕过全局刹车自动恢复任务！

### 3.3 `TaskActor` 疏散暂停归属（Provenance）与 `ControlVersion` 交互
1. **`PauseSource` 枚举与 `GetTaskResp` 透出**：
   - `TaskRecord` 持久化 `PauseSource`（`""` / `"manual"` / `"evacuation"` / `"estop"`）与 `EvacuationProcessID string`，并透出到 `GetTaskResp`（`nib/actor/task/types.go:322`）。
   - 兼容存量数据：`PauseSource == "" && ManualPaused == true` 视同 `PauseSourceManual`。
2. **单调升级与严格校验**：
   - `PauseTask(Source=evacuation, ExpectedProcessID)`：**不消耗 `AppliedControlVersion`**，仅当 `rec.ProcessID == req.ExpectedProcessID`、处于活跃态且 `!rec.ManualPaused && rec.EstopGeneration == 0` 时生效；已 `PAUSED`/`WAITING_HUMAN`/`DECISION_ANSWERED`/终态直接拒绝。
   - 并发人工 `PauseTask` 或 `EstopGeneration > 0` 到来时，归属**单调升级**为 `manual`/`estop`、`ManualPaused = true`、清空 `EvacuationProcessID`。
   - `ResumeTask(Source=evacuation, EvacuationProcessID)`：**不消耗 `AppliedControlVersion`**，仅当 `rec.Status == PAUSED && rec.PauseSource == PauseSourceEvacuation && rec.EvacuationProcessID == req.EvacuationProcessID && !rec.ManualPaused && rec.EstopGeneration == 0` 才恢复至 `QUEUED`（`Attempt++`）。
   - 注：`contracts/actors/task_spec.go` 中 `TaskCtrl.ControlVersion` 仅作非围栏投影，`nib/actor/gen/task/{actor.go,logic.go}` 已直接透传 `*PauseTaskReq`/`*ResumeTaskReq` 给 `taskdomain`，因此分片 `265` 无需修改 `task_spec.go` 或生成代码。

### 3.4 `TaskWorker` 排空保活、4 处归零唤醒与 `selfFence` 守卫
1. **服务保活与 `daprhost` 进程组隔离**：
   - `nib/daprhost` 为子进程设置独立进程组（Unix `Setpgid: true` / Windows `CREATE_NEW_PROCESS_GROUP`），`cmd/nib` 使用两级信号上下文 `gracefulCtx` / `forceCtx`；首次信号触发 `w.BeginGracefulShutdown(runCtx)` 时保持心跳循环、`svc`（`/pause_task`）与 `mgr`（`daprd`）全部存活；二次信号或 `mgr.Watch()` 崩溃取消 `runCtx` 立即强退。
2. **所有 4 处 `w.active` 归零点统一唤醒**：
   - 在 `nib/worker` 中封装 `w.notifyDrainedLocked()`（在 `w.mu` 内检查 `w.draining && len(w.active) == 0` 并幂等关闭 `w.drainedCh`），并在所有 4 处减少 `w.active` 的路径调用：`settleActive`（`execute.go:370`）、`rollbackStartReserve`（`handlers.go:258`）、`commitStartLaunch` 失败/中止/fenced 分支（`handlers.go:315-360`）以及 `selfFence`（`worker.go:374`），彻底杜绝 `BeginGracefulShutdown` 假死。
3. **`selfFence` 停机守卫**：
   - 若 `selfFence` 在 `w.draining == true` 时触发，清空 `w.active`、调用 `w.notifyDrainedLocked()` 并**跳过 `RegisterOnce`**，防止正在关机的 worker 注册出新的僵尸身份。

---

## 4. 边界条件与并发竞态矩阵

| 并发/异常场景 | 协议行为与不变式保障 |
| :--- | :--- |
| **Worker 空闲时收到 `SIGINT`/`SIGTERM`** | `active_tasks` 为空 → 发 `shutdown_requested`（加污点）→ 立刻满足 `ActiveTasks == 0` → 发 `shutdown_completed` → 静默归档不标 `DEAD` 并秒级退出 |
| **`POST /pause_task` 耗时长（如 LLM 长轮次）** | `EvacuationCoordinator` 异步执行 `POST /pause_task`（不阻塞 PubSub handler），利用 `TaskWorker` 幂等 `OnRequestPause` + `ControlRetained` 缓存按退避重试直至 handoff 成功，绝不因 10s HTTP 超时放弃 |
| **`nib server` 在排空中途重启或 HA 多副本分流** | `shutdown_completed` 携带 `ActiveTasks` 快照；接收方直接基于快照逐一 `GetTask` 核验后 `ResumeTask` + `Dispatcher.TrackTask` + `Wake()`，100% 无状态零任务滞留 |
| **PubSub 乱序：`shutdown_completed` 先于 `shutdown_requested` 到达** | `ArchiveShutdownWorker` 因未见关机污点或 `ActiveSlots > 0` 返回可重试错误（`retry=true`），Dapr 短退避重投待 `shutdown_requested` 与任务收敛后完成归档与 `ResumeTask` |
| **运维误执行 `sofa workers untaint --all`** | `UpdateTaints` 保护 `nib.system/shutting-down` 不被外部移除，排空与静默归档不受影响 |
| **`Dispatcher` 撞上 `503 WORKER_DRAINING`** | 跳过 `reportSuspect` 直接释放租约改派；即使因其他原因已入 `StatusSuspect`，`Sweep` 仍对 `TaintShuttingDown && ActiveSlots == 0` 执行静默归档免标 `DEAD` |
| **排空期间并发人工 `Pause` / #149 `SystemPause` / #150 `E-Stop`** | 归属单调升级为 `manual`/`estop`，且 `EvacuationCoordinator` 恢复前检查 `ProcessRegistryActor` 的 `!EmergencyStop && !AutoResumeBlocked`（嵌入式与分布式一致），绝不绕过刹车 |
| **排空中途 `SIGKILL`/OOM 或二次信号强退** | 不发 `shutdown_completed`；若有 `ActiveSlots > 0`，`Sweep` 正常转 `SUSPECT -> DEAD` 兜底恢复；若 `ActiveSlots == 0`，`Sweep` 静默归档免标 `DEAD` |
| **单机部署（无其他健康 worker）** | `ResumeTask` 置为 `QUEUED` + `Dispatcher.TrackTask` + `Wake()`，进入 `QUEUED_SLOT`；新 worker 上线后自动无缝续跑 |

---

## 5. 形式化验证（TLA+）增量规划

延续 Stage 15“零 Model–Implementation Gap”标准，严守状态空间红线：
1. **`ProcessRegistry`（`contracts/actors/registry_spec.go`，`<= 500k`）**：
   - 新增 `WorkerShuttingDown map[string]bool`（**强约束 `WorkerShuttingDown[w] => WorkerTainted[w]`**，避免 `ShuttingDown && !Tainted` 无效组合膨胀状态空间）；
   - 新增 `ArchiveShutdownWorker` 动作，并在 `OnLivenessSweep` 增加 `SweepArchived` 明确投影分支（覆盖 `HEALTHY` 与 `SUSPECT` 且 `ActiveSlots == 0` 静默归档）；
   - 不变量：`NoLiveLeaseOnArchivedWorker`、`ShutdownIdleNeverDead`；配套 `//go:build formal` 负向变异测试。
2. **`WorkerState`（`nib/contracts/workerstate/worker_state_spec.go`，`<= 100k`）**：
   - 新增 `Draining bool`、`ReserveDraining` 与 `OnBeginShutdown`；
   - 不变量：`NoNewReserveWhileDraining`、`DrainingPreservesRunningForPause`；配套 `//go:build formal` 负向变异测试。
3. **`TaskWorkerCluster`（`nib/specgen/testdata/task_worker/`，`<= 200k`）**：
   - 补充 `Draining` 期间 `TaskActor` 协作暂停并释放槽位后 `Worker` 归零的组合路径验证（不对外部关机信号加 `WF_vars`）。
