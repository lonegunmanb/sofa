# 分片 269：`nib/server` 无状态异步 `EvacuationCoordinator`（`POST /pause_task` 先行 + 无状态 `Resume`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [worker-graceful-shutdown-and-evacuation-design.md](./worker-graceful-shutdown-and-evacuation-design.md)（尤其是 §2、§3.1–§3.3、§4）。
> **所属阶段**：Phase 1（核心协议与形式化验证）
> **前置依赖**：`265`, `268`。
> **工作量预算**：`C=3, B=2, L=1 (nib/server 新建协调器与接入), S=3, G=0 => SWU=9`（上限 `<=10`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 在 `nib/server/evacuation.go` 实现 `EvacuationCoordinator` 处理 `worker.shutdown_requested`：
     - **同步快路径（不阻塞 PubSub handler）**：立即调用 `Registry.UpdateTaints`（`Mode: Add`, `Add: [registry.TaintShuttingDown]`, `AllowSystemTaintMutation: true`）阻断新调度；调用 `Registry.ListProcesses` 核对当前绑定在该 `process_id` 上的活跃 `Leases`，与事件中的 `ActiveTasks` 合并核验；登记去重后的每任务疏散协程后**立即返回 PubSub ack**。
     - **异步每任务疏散协程（死守“先 worker、后 TaskActor”顺序！）**：
       1. **先调用 `Workers.PauseTask`（`POST /pause_task`）**触发 worker 协作暂停并等待 checkpoint 落盘；若单次 HTTP 请求超时（如长 LLM 轮次）或遇瞬时网络错误，按退避循环重试（依赖 `TaskWorker` 幂等 `OnRequestPause` + `ControlRetained` 缓存，且校验目标 `process_id` 仍存在），**绝不提前放弃或打断 worker**；
       2. **仅当 `POST /pause_task` 确认 handoff（或返回 `Found: false`）后**，再调用 `Tasks.PauseTask(Source=evacuation, ExpectedProcessID=process_id)` 释放租约并收敛至 `PAUSED (PauseSource=evacuation)`。
  2. 实现 `EvacuationCoordinator` 处理 `worker.shutdown_completed`（**100% 无状态抗重启与 HA 多副本分流**）：
     - 调用 `Registry.ArchiveShutdownWorker(process_id)` 静默归档（遇 `ArchiveRejectedActiveSlots` 或乱序 `ArchiveRejectedNotShuttingDown` 返回 `retry=true` 交由 Dapr 短退避重投）；
     - 校验工作面全局刹车：`!EmergencyStop && !AutoResumeBlocked`（若任一为真则跳过自动恢复）；
     - **合并内存集合与 `event.ActiveTasks` 快照**（即使 `nib server` 中途重启或由另一副本消费，也能无损获取全部待检查任务），逐一调用 `Tasks.GetTask` 严格核验 `Status == PAUSED && PauseSource == PauseSourceEvacuation && EvacuationProcessID == process_id`；
     - 核验通过者调用 `Tasks.ResumeTask(Source=evacuation, EvacuationProcessID=process_id)`，成功后**必须依次调用 `Dispatcher.TrackTask(taskID, generation)` 与 `Dispatcher.Wake()`**，触发立刻迁移至其他健康 worker（或单机进入 `QUEUED_SLOT`）。
- **严禁触碰的禁区**：
  - **严禁先调 `Tasks.PauseTask` 再调 `Workers.PauseTask`**（会立即清掉租约导致 worker `Checkpoint()` 被拒！）；
  - 严禁在 Dapr PubSub handler 内同步阻塞等待 `POST /pause_task`；
  - 严禁在 `nib/server` 导入 `sofa/internal/...`；
  - 严禁在 `ResumeTask` 后漏掉 `Dispatcher.TrackTask(taskID, generation)`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/server/evacuation.go` | 实现 `EvacuationCoordinator`（`HandleShutdownEvent`、异步 `POST /pause_task`-first 重试循环、无状态 `shutdown_completed` 归档与 `GetTask` 核验后 `ResumeTask` + `TrackTask` + `Wake`、生命周期停止清理） |
| Modify | `nib/server/server.go` | 挂载 `EvacuationCoordinator` 至 `HandleWorkerShutdownEvent` 并在 `Server.Stop` 时取消后台疏散上下文 |
| Create | `nib/server/evacuation_test.go` | 覆盖严格时序断言（`POST /pause_task` 必在 `Tasks.PauseTask` 之前）、长轮次重试不超时、空闲 worker 关机归档、`nib server` 重启/无内存态仅靠 `shutdown_completed.ActiveTasks` 无损恢复、`shutdown_completed` 乱序重投、已手动暂停零误恢复、`AutoResumeBlocked=true` 阻断自动恢复、`TrackTask`+`Wake` 调用验证 |

---

## 3. 实施要点与验收门禁

1. 业务拒绝（如任务已终态、已被手动暂停）必须吞掉并返回 `retry=false, nil`，严禁制造 PubSub poison-pill 无限重试循环。
2. 验收命令：
   - `go test -race ./nib/server/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
