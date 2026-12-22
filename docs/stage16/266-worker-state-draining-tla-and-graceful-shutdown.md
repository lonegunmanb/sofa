# 分片 266：`WorkerState` 排空态 TLA+ 模型与 `TaskWorker.BeginGracefulShutdown`

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [worker-graceful-shutdown-and-evacuation-design.md](./worker-graceful-shutdown-and-evacuation-design.md)（尤其是 §3.1、§3.4、§5）。
> **所属阶段**：Phase 1（核心协议与形式化验证）
> **前置依赖**：`264`。
> **工作量预算**：`C=3, B=2, L=1 (workerstate/domain ~977 LOC + surgical nib/worker edits), S=2, G=2 => SWU=10`（上限 `<=10`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 在 `nib/contracts/workerstate/worker_state_spec.go` 与 `nib/worker/gen/workerstate/domain/{types.go,transitions.go,control.go}` 新增 `Draining bool`、`ReserveDraining` 与 `OnBeginShutdown` 动作：`BeginReserve` 在 `Draining == true` 时立即返回 `ReserveDraining`；`OnBeginShutdown` **不标 `SlotAborted`**，允许在途 `PhaseRunning` 任务继续完成 `RequestPause` + `RecordPauseCheckpoint` + `SettleActive`。重新生成 `nib/worker/gen/workerstate/*.gen.go` 与 `verification/tla/generated/TaskWorker`，刷新 `proofs.lock.json` 并补充 `//go:build formal` 负向反例测试。
  2. 在 `nib/worker/{types.go,adapters.go,handlers.go,execute.go,worker.go}` 实现：
     - `WorkerShutdownPublisher`（`DaprShutdownPublisher` 发布到 `registry.TopicWorkerShutdown`）及 `handleStartTask` 的 `ReserveDraining -> 503 WORKER_DRAINING` 映射；
     - 统一封装 `w.notifyDrainedLocked()`（在 `w.mu` 内检查 `w.draining && len(w.active) == 0` 幂等唤醒 `drainedCh`），并接入**全部 4 处减少 `w.active` 的路径**：`settleActive`（`execute.go:370`）、`rollbackStartReserve`（`handlers.go:258`）、`commitStartLaunch` 失败/中止/fenced 分支（`handlers.go:315-360`）以及 `selfFence`（`worker.go:374`）；
     - `selfFence` 停机守卫：若 `w.draining == true`，清空 `w.active`、调用 `w.notifyDrainedLocked()` 并**跳过 `RegisterOnce`**，防止排空中途重新注册出僵尸身份；
     - `TaskWorker.BeginGracefulShutdown(forceCtx context.Context) error`：`w.mu` 内原子调 `OnBeginShutdown` 并快照 `active_tasks`；锁外发布 `worker.shutdown_requested`（失败按退避重试直至成功或 `forceCtx.Done()`）；保持心跳运行无限等待 `<-drainedCh` 或 `<-forceCtx.Done()`；正常归零后发布**同样携带 `active_tasks` 快照的** `worker.shutdown_completed`（确保协调器跨重启无状态）；若被 `forceCtx.Done()` 打断则直接返回（不发 `shutdown_completed`）。
- **严禁触碰的禁区**：
  - 严禁在持有 `w.mu` 期间执行 PubSub 发布、等待或 `w.closeStateMachine()`；
  - 严禁在 `BeginGracefulShutdown` 中直接取消在途任务（在途任务必须由控制面下发的 `/pause_task` 协作暂停，仅当 `forceCtx` 取消/调用 `Stop()` 时才强杀）；
  - 严禁手改 `*.gen.go` 或 `verification/tla/generated/*.{tla,cfg}`；
  - 严禁触碰 `cmd/nib` 或 `nib/server`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/contracts/workerstate/worker_state_spec.go` | `WorkerStateCtrl` 新增 `Draining bool`；新增 `ReserveDraining`、`ShutdownOutcome`、`OnBeginShutdown` 与 2 条安全不变量 |
| Modify | `nib/worker/gen/workerstate/domain/types.go`、`transitions.go`、`control.go` | 域状态增加 `Draining bool`；实现 `BeginShutdown` 与 `BeginReserve` 的 `ReserveDraining` 守卫 |
| Regenerate | `nib/worker/gen/workerstate/domain_iface.gen.go`、`task_worker_machine.gen.go`、`verification/tla/generated/TaskWorker/*`、`verification/tla/generated/proofs.lock.json` | 通过 `sofa-spec-gen` + `./scripts/verify-tla.ps1 --update-lock` 自动生成 |
| Modify | `nib/worker/types.go`、`nib/worker/adapters.go` | 新增 `WorkerShutdownPublisher`、`Options.ShutdownPublisher`、`DaprShutdownPublisher`、`draining`/`drainedCh`/`drainedOnce` 字段 |
| Modify | `nib/worker/handlers.go`、`nib/worker/execute.go` | `handleStartTask` 映射 `ReserveDraining -> 503 WORKER_DRAINING`；在 `settleActive`、`rollbackStartReserve`、`commitStartLaunch` 失败分支接入 `w.notifyDrainedLocked()` |
| Modify | `nib/worker/worker.go` | 实现 `BeginGracefulShutdown(forceCtx)`、`notifyDrainedLocked()` 及 `selfFence` 停机跳过 `RegisterOnce` 守卫 |
| Create | `nib/worker/stage16_graceful_shutdown_test.go` | 覆盖空闲排空、在途任务协作暂停归零、`PhaseReserving` 回滚触发 `drainedCh`、排空期 `selfFence` 不重注册、排空拒接新单（503）、`forceCtx` 二次强退不发 `shutdown_completed`、并发 `-race` |
| Create | `nib/specgen/formal_worker_draining_test.go` | `//go:build formal` 负向变异测试（验证 `Draining` 放行接单与误标 `SlotAborted` 均被 TLC 捕获） |

---

## 3. 实施要点与验收门禁

1. 验收命令：
   - `go test -race ./nib/worker/...`
   - `go run ./cmd/hookspurity ./nib/worker/gen/workerstate/domain`
   - `./scripts/verify-tla.ps1`（`WorkerState <= 100k`）
   - `go test -tags=formal ./nib/specgen -run TestFormalWorkerDraining`
