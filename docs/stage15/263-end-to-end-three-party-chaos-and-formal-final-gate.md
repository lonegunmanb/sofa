# 分片 263：三方真实混沌验收（零核心 Mock）、安全对抗与 Stage 15 全量总门禁

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [task-dispatch-formal-hardening-design.md](./task-dispatch-formal-hardening-design.md)。
> **所属阶段**：阶段 D（跨边界 Model–Implementation Gap 审计与端到端混沌验收）
> **前置依赖**：分片 `262`（阶段 A/B/C/D 全部生产实现、形式化模型与跨边界加固均已合入）。
> **工作量预算**：`C=2, B=3, L=0 (纯新增集成测试夹具与 10 条端到端混沌/安全测试，零生产代码修改), S=2, G=2 (三方真实 Actor/Worker -race 混沌压测 + Stage 15 全量 7 项总门禁) => SWU=9`（上限 `<=10`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 在 `nib/server/stage15_three_party_rig_test.go` 与 `nib/server/stage15_three_party_chaos_test.go`（`package server_test`）搭建 **100% 真实三方进程内测试装配体（`stage15Rig`）**——将真实 `genregistry.ProcessRegistryActor`、真实 `gentask.TaskActor`（按 `taskID` 路由的多任务真实 Actor 集合）、真实 `server.Dispatcher`、真实 `server.Server`（启用 `testAPIToken` 鉴权）与真实 `worker.TaskWorker`（启用 `MuxWithAppToken` `dapr-api-token` 鉴权与分片 `258`–`259` 切流后的 `workerstate` 内存状态机）首尾真实串联，**三大核心状态机零 Mock**；
  2. 编写 **10 条四维端到端混沌与安全对抗测试**（全部使用确定性 channel/barrier 同步，零 `time.Sleep` 脆弱等待，全部在 `-race` 下稳定通过），完整闭环验收 Issue `#84` 目标 1 & 2 以及 Issue `#137`/`#138` 幽灵槽位/世代覆盖全链路；
  3. 执行 **Stage 15 全量 7 项总门禁**（`hookspurity`、`nibboundary`、增量 `verify-tla` + 全套 `-tags formal -run TestFormal`、`tests/arch` 依赖图快照、全量 `-race` 单元测试、`check-go-quality.go` 与 4 座堡垒状态预算核验），标志 Stage 15 正式收官。
- **严禁触碰的禁区**：
  - **严禁**对 `ProcessRegistryActor`、`TaskActor` 或 `TaskWorker` 核心状态机使用手写 fake/stub 替代（仅允许在 HTTP 传输包装层、`stage15Prober`、`regAdapter.heartbeatGate` 与测试执行器 `chaosExecFunc` 注入受控延迟、并发重传或故障信号）；
  - **严禁**在 `nib/server/` 测试文件中导入任何 `github.com/lonegunmanb/sofa/internal/...` 包（严格遵守 `[NIB001]`！校验 `proofs.lock.json` 直接使用标准库 `os.ReadFile` + `encoding/json`，零新增外部依赖，确保 `tests/arch` 快照 0 漂移）；
  - **严禁**修改任何 `nib/` 或 `internal/` 生产代码（若三方真实混沌测试暴露真实并发或协议 bug，必须先停下定位并按需回溯前置分片修复，绝不允许弱化断言来凑绿！）；
  - **严禁**在 `stage15TaskRouter` 持有 `router.mu` 期间调用 `beforeComplete` / `beforeCheckpoint` 阻塞钩子（必与并发 `CancelTask` 死锁！必须锁内拷贝函数指针、锁外调用）；
  - **严禁**用 `time.Sleep` 作为并发时序同步手段，**严禁**在总门禁中使用 `--force` 或 `SOFA_TLA_FORCE=1`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/server/stage15_three_party_rig_test.go` | `package server_test`；零核心 Mock 的三方真实装配体 `stage15Rig`（真实 `genregistry.ProcessRegistryActor` + 多任务 `stage15TaskRouter` 封装真实 `*gentask.TaskActor` + 真实 `server.Dispatcher` + 真实 `server.Server` + 真实 `worker.TaskWorker` 及 `dapr-api-token` HTTP 路由器 `stage15WorkerInvoker` + `blob.NewLocalStore(t.TempDir())` + 可控 `chaosExecFunc` 执行器） |
| Create | `nib/server/stage15_three_party_chaos_test.go` | `package server_test`；10 条四维端到端三方混沌、幽灵槽位、安全对抗与 4 座形式化堡垒预算核验测试 |

---

## 3. 保姆级实施步骤与精确契约

### 步骤 3.1：`nib/server/stage15_three_party_rig_test.go` 零核心 Mock 三方装配体设计

> **拆分两文件的原因（保 `funlen <= 80` & 可读性）**：装配体放 `stage15_three_party_rig_test.go`，10 条测试放 `stage15_three_party_chaos_test.go`，所有辅助函数 `< 60` 行；直接复用同包 `server_test` 已有的 `newTestServer`、`doJSONRequest`、`decodeResponse`、`testAPIToken`（`nib/server/server_test_helpers_test.go`）。

装配体 5 个核心组件精确连线契约（**全部核对过真实导出签名，禁止编造不存在方法**）：

1. **真实 `genregistry.ProcessRegistryActor` + `stage15Prober` + `stage15DeadNotifier`**：
   - 使用 `actorrt.NewMemStateManager()` 构造：
     ```go
     regActor := genregistry.NewProcessRegistryActor(genregistry.Options{
         Prober:            prober,       // atomic.Bool 控制 Ping 返回 nil 或 errors.New("probe failed")
         DeadNotifier:      deadNotifier, // 直接调用 taskRouter.WorkerDead(ctx, ownerID, ...)
         Clock:             clock,        // 互斥锁保护的可推进时钟
         Now:               clock,
         SchedulerAlg:      wontonsched.ScoringSpread,
         HeartbeatInterval: heartbeatInterval, // 常规测试默认 5s；Test #6 传 20ms
         DeadThreshold:     1,                 // 1 次探针失败即转 DEAD
     })
     ```
   - `stage15DeadNotifier.NotifyWorkerDead(ctx, _, ownerID, notice)` 直接调用 `taskRouter.WorkerDead(ctx, ownerID, &tasktypes.WorkerDeadReq{LeaseID: notice.LeaseID, LeaseKey: notice.LeaseKey, ProcessID: notice.ProcessID, AppID: notice.AppID, Reason: notice.Reason})`。（注：`actorrt.FlushHeadOutbox` 在 `nib/actorrt/runtime.go:382` 调用 `DeliverOutbox` 前已释放 `regActor.turnMu`，因此 `DeadNotifier -> OnWorkerDead -> afterCommit(ReleaseSlot)` 同步闭环无死锁！）
2. **真实多任务路由器 `stage15TaskRouter`（同时实现 `server.TaskClient` 与 `worker.TaskClient`）**：
   - 内部维护 `mu sync.Mutex` + `actors map[string]*gentask.TaskActor`；
   - `ensureActor(taskID)` 懒创建真实 `gentask.NewTaskActor(gentask.Options{Clock: clock, Releaser: releaser, ReminderScheduler: qc137ReminderScheduler{}})`（每个 `taskID` 独占一个 `actorrt.NewMemStateManager()`，`SetID(taskID)`）；
   - `Releaser.ReleaseClaim` 真实调用 `regActor.ReleaseSlot(ctx, &registry.ReleaseSlotReq{LeaseID: req.LeaseID, LeaseKey: req.LeaseKey})` 返回 `tasktypes.ReleaseClaimResp{Closed: true}`；
   - 注：`TaskActor` 的 `afterCommit`（`nib/actor/gen/task/actor.go:255-278`）在每次 turn 提交后已同步执行 `Releaser.ReleaseClaim` + `applyClosedRelease`；`drainReleases(t, taskID)` 辅助方法可按需调用真实导出方法 `actor.RetryQueues(ctx, &tasktypes.RetryQueuesReq{})`（`nib/actor/gen/task/task_actor.gen.go:1329`）作为幂等收敛兜底（**绝无 `OnReminder` 方法！**）；
   - 可选阻塞钩子 `beforeComplete func(*tasktypes.CompleteTaskReq)` / `beforeCheckpoint func(*tasktypes.CheckpointReq)`：**必须**在 `router.mu` 锁内读取局部副本，**释放 `router.mu` 后再调用**（参考 `nib/server/issue137_consolidated_test.go:70-76`，防止 Test #7b 中与 `CancelTask` 死锁！）。
3. **真实 `worker.TaskWorker`（带 `MuxWithAppToken` 与真实 `blob.NewLocalStore`）**：
   - 执行器注册：`execReg := executor.NewBuiltinExecutor()` + `execReg.Register("chaos.exec", chaosExecFunc(...))`（`nib/worker/executor/builtin.go:34-41`）；
   - 检查点存储：`store, err := blob.NewLocalStore(t.TempDir())`（`nib/blob/local.go:29`，真实本地存储，零 Mock，支持带 `Data` 的暂停检查点）；
   - 构造真实 `TaskWorker`：
     ```go
     w, err := worker.NewTaskWorker(worker.Options{
         ProcessID: "proc-1",
         AppID:     "app-w1",
         Executors: execReg,
         Capacity: worker.Capacity{
             MaxConcurrency:         maxConcurrency,
             AllocatableMilliCPU:    4000,
             TotalMilliCPU:          4000,
             AllocatableMemoryBytes: 8 << 30,
             TotalMemoryBytes:       8 << 30,
         },
         HeartbeatInterval:  heartbeatInterval,
         Registry:           regAdapter, // 转发 RegisterProcess/Heartbeat/ReportSuspect 到 regActor，支持可选 heartbeatGate
         Tasks:              taskRouter,
         BlobStore:          store,
         Clock:              clock,
         OnProcessIDChanged: onProcessIDChanged, // Test #6 用于感知 selfFence 轮转后的新 UUID
     })
     ```
   - 常规测试（不需要后台心跳循环）调用 `_, err := w.RegisterOnce(context.Background()); require.NoError(t, err)`（`nib/worker/worker.go:161`）并注册 `t.Cleanup(w.Stop)`（`nib/worker/worker.go:255`，**绝无 `w.Register` / `w.Close` 方法！**）；
   - Test #6 需要后台心跳触发 `selfFence`，使用 `go func() { defer close(startDone); _ = w.Start(workerCtx) }()` + `<-w.Ready()`（`nib/worker/worker.go:185, 211`），并在 `t.Cleanup` 中依次 `cancelWorker(); w.Stop(); <-startDone` 彻底回收 goroutine。
4. **真实 HTTP 传输包装器 `stage15WorkerInvoker`（实现 `server.WorkerInvoker`）**：
   - 按 `appID` 路由到对应 `w.MuxWithAppToken(stage15WorkerToken)`（`common.APITokenKey == "dapr-api-token"`）；
   - 每次请求构造 `httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))`、清除 `chi.RouteCtxKey`（`context.WithValue(ctx, chi.RouteCtxKey, nil)`，参考 `pause_rework_test.go:265`）、注入 `req.Header.Set(common.APITokenKey, token)`，由真实 `TaskWorker` HTTP handler 处理。
5. **真实 `server.Dispatcher` + 真实 `server.Server`**：
   - `server.Dispatcher{Tasks: taskRouter, Registry: regActor, Workers: workerInvoker, Clock: clock, Interval: 50 * time.Millisecond}`；
   - `newTestServer(t, server.Config{Tasks: taskRouter, Registry: regActor, Workers: workerInvoker, Dispatcher: disp, Clock: clock})`。

### 步骤 3.2：常见坑点与防抖动纪律（给弱开发 Agent 的保姆级提示）

- **时钟并发安全**：`rig.now` 必须用 `rig.clockMu sync.Mutex` 保护（`rig.clock()` 加锁读、`rig.advance(d)` 加锁写），杜绝 `-race` 报警。
- **Pending 队列 `25s` 退避时钟推进**：`ProcessRegistryActor.ClaimSlot` 将任务入队（`Pending: true`）时返回的 `RetryAfter` 是 `registry.DefaultClaimRetryInterval`（`25s`，`nib/actor/registry/types.go:47`），`Dispatcher.handleClaim` 据此设置 `nextEligible = now + 25s`。在 Tests #3 和 #4 释放前置槽位后，**必须**调用 `rig.advance(registry.DefaultClaimRetryInterval + time.Second)`（`26s`，严格小于 `30s` `DefaultDrainReservationTTL`）再执行 `disp.Step(ctx)`，否则 `dueSnapshot` 会静默跳过排队任务！
- **确定性同步**：阻塞执行器必须配 `started chan struct{}` 与 `release chan struct{}`；等待后台收敛用 `require.Eventually(t, ..., 5*time.Second, 10*time.Millisecond)`，严禁裸 `time.Sleep`。
- **不导入 `internal/`**：Test #10 读取 `../../verification/tla/generated/proofs.lock.json` 仅用标准库 `os.ReadFile` + `encoding/json`，零 `[NIB001]` 违规、零 `tests/arch` 变更。

---

## 4. 绵密四维端到端测试用例设计（`nib/server/stage15_three_party_chaos_test.go`，全部 10 条必写）

#### A. 主流程（Happy Path — 2 条）
1. **`TestStage15E2E_HappyPathSubmitDispatchExecuteCompleteAndRelease`**：
   - 经 `Server.PublicHandler()` `POST /api/v1/tasks` 提交任务 -> `disp.Step(ctx)` 驱动 `RecordPendingClaim -> ClaimSlot -> BindLease -> POST /start_task` -> 真实 `TaskWorker` 执行器调用 `rt.Checkpoints().Save(ctx, executor.Checkpoint{OutcomeDigest: "sha-1", Data: []byte(`{"step":1}`)})` 并返回完成 -> 断言 `GET /api/v1/tasks/{id}` 收敛为 `SUCCEEDED` 且 `ProcessRegistry.ListProcesses` 中 `Leases == 0`、`PendingQueue == 0`、`ActiveDrain == nil`。
2. **`TestStage15E2E_WaitForHumanSubmitDecisionResumeAndSecondAttempt`**：
   - 执行器返回 `WaitForHuman` -> `TaskActor` 收敛至 `WAITING_HUMAN`（`ProcessRegistry.Leases == 0`）；
   - 经真实决策回答路由 **`POST /api/v1/decisions/dec-1/answer`**（**切忌**误调 `POST /api/v1/tasks/{id}/decisions`，那是给活跃 worker 发实时插话的 `handleEnqueueTaskDecision`！）提交 `client.AnswerDecisionRequest{TaskID: taskID, Generation: 1, Answer: json.RawMessage(`{"approved":true}`)}` -> 断言 `GET /api/v1/tasks/{id}` 变为 `DECISION_ANSWERED` 且 `PendingDecisionID == "dec-1"`；
   - 调用 `POST /api/v1/tasks/{id}/resume` 携带 **`task.ResumeTaskReq{Generation: 1, DecisionID: "dec-1"}`**（缺 `DecisionID` 会报 `409 DECISION_ID_MISMATCH`！）-> 断言状态变为 `QUEUED` 且 `Attempt == 2`；
   - 调用 `rig.advance(disp.Interval + time.Millisecond)` + `disp.Step(ctx)` 在真实 `TaskWorker` 跑完 `Attempt == 2` 至 `SUCCEEDED`；期间向 `taskRouter` 重放旧 `Attempt == 1` 的 `Checkpoint`/`CompleteTask` 均被 `TaskActor` 围栏拒绝（`Accepted == false`）。

#### B. 幽灵槽位与跨代乱序重放闭环（Issue #137 / #138 — 2 条）
3. **`TestStage15E2E_GhostSlotStaleGenReplayNeverStarvesQueuedSibling`**：
   - 单槽 worker（`MaxConcurrency: 1`）；同 `(run-137, node.s025)` 的 `g6` 先提交并通过 `disp.Step(ctx)` 在真实 `TaskWorker` 持有唯一活跃租约（阻塞在 `releaseG6`）；
   - 构造完整字段的旧世代 `g3` 重放请求直接打入 `regActor.ClaimSlot`：
     `&registry.ClaimSlotReq{LeaseKey: taskIDG3 + "|g3|a0|c1", OwnerActorType: tasktypes.ActorType, OwnerActorID: taskIDG3, RunID: "run-137", NodeAddr: "node.s025", Executor: "chaos.exec", IssuedAt: rig.clock()}` -> 断言立刻被拒（`Granted == false, Pending == false`），`ListProcesses` 中 `PendingQueue` 与 `ActiveDrain` 均**不含** `g3`；
   - 通过 HTTP 提交无关任务 `#138`（`(run-137, node.s026)` `g1`）并执行 `disp.Step(ctx)` -> `#138` 进入 `PendingQueue` 并持有 `ActiveDrain`；
   - `close(releaseG6)` 让 `g6` 在真实 `TaskWorker` 完成并释放槽位 -> 调用 `rig.advance(registry.DefaultClaimRetryInterval + time.Second)`（跳过 `25s` 退避）+ `disp.Step(ctx)` -> `#138` 立即拿到空闲槽位并在真实 `TaskWorker` 上跑完至 `SUCCEEDED`（零幽灵饿死、零槽位泄漏！）。
4. **`TestStage15E2E_SupersededPendingDrainRetargetsToSiblingAndConverges`**：
   - 单槽 worker 先用预热占位任务占满唯一槽位；先提交同 owner `g3`（`taskIDG3`）并 `disp.Step` 入队拿到 `ActiveDrain`，再提交无关 `#138` 排在第二位；
   - 提交更高世代 `g6`（同 `(run-137, node.s025)`）并 `disp.Step` -> 断言 `ProcessRegistry` 驱逐 `g3` 且将 `ActiveDrain` 迁移给 `#138`，`PendingQueue` 中零 `g3`；
   - 调用 `POST /api/v1/tasks/{taskIDG3}/cancel` 终结已被覆盖的 `g3`（对齐 `RunActor` 取消旧世代的行为，避免 `g6` 完成后未取消的 `g3` 凭空复活）；
   - 释放预热占位租约，推进 `rig.advance(registry.DefaultClaimRetryInterval + time.Second)` 并轮询 `disp.Step` -> 断言 `#138` 与 `g6` 先后在真实 `TaskWorker` 上跑完至 `SUCCEEDED`，最终 `Leases == 0`、`PendingQueue == 0`、`ActiveDrain == nil`。

#### C. 对抗性混沌竞态（Issue #84 目标 1 & 2 `-race` 强压 — 3 条）
5. **`TestStage15E2E_FastCompleteAndStartTaskRetryAtMostOnce`**：
   - 真实 `TaskWorker` 快速完成 `Attempt == 1` 并向真实 `TaskActor` 结算 `SUCCEEDED`（底层执行器 `atomic.Int32` 计数 `== 1`）；
   - **必须先用 `require.Eventually` 等到 `GET /api/v1/tasks/{id}` 为 `SUCCEEDED` 且 `rig.w.ActiveTasks() == 0`**（确保 `defer w.settleActive` 已把该任务落入 `workerstate` `Completed` 账本，而非仍在 `Active` 中！）；
   - 随后用 8 个并发 goroutine 向真实 `TaskWorker` `/start_task` 重放完全相同的 `StartTaskReq` -> 断言全部 8 次均返回 `HTTP 200` 且 **`resp.Accepted == true && resp.Duplicate == true`**，执行器计数严格保持 `1`，`TaskActor` 保持 `SUCCEEDED` 且 `ProcessRegistry.Leases == 0`。
6. **`TestStage15E2E_SelfFenceRotateStormZeroTOCTOUAndRequeue`**：
   - `ProcessRegistryActor` 配 `DeadThreshold: 1, HeartbeatInterval: 20*time.Millisecond`；`regAdapter.heartbeatGate` 阻塞首次心跳直到 `<-releaseHeartbeat`；`worker.Options.OnProcessIDChanged` 记录新 UUID `newID` 并关闭 `rotated`；
   - 启动 `go func() { defer close(startDone); _ = w.Start(workerCtx) }()` 并等待 `<-w.Ready()`（`t.Cleanup` 依次 `cancelWorker(); w.Stop(); <-startDone`）；
   - 派发 `Attempt == 1` 到 `proc-1`，等待 `<-exec1Started`；
   - 置 `prober.fail.Store(true)`，调用 `regActor.ReportSuspect(ctx, &registry.ReportSuspectReq{ProcessID: "proc-1", Reason: "chaos"})` + `regActor.ReminderCall(genregistry.LivenessReminderName, nil, "", "")` -> 断言 `proc-1` 已变 `DEAD` 且 `stage15DeadNotifier` 已同步驱动 `TaskActor` 收敛至 `QUEUED (Attempt == 2)`；
   - 重置 `prober.fail.Store(false)`，启动 8 路并发旧 `proc-1` 轰炸（`/start_task`、`/pause_task`、`/abort_task`）的同时 `close(releaseHeartbeat)`，触发真实心跳收到 `FenceRequired: true` -> `selfFence` 轮转至随机新 UUID `newID` 并向 `ProcessRegistry` 重新注册 `HEALTHY`；
   - 等待 `<-rotated` 且 `require.Eventually` 确认 `newID` 在 `ListProcesses` 为 `HEALTHY` 后，再打一波旧 `proc-1` 控制/派发请求验证 **100% 返回 `409 STALE_PROCESS`**；推进时钟并执行 `disp.Step(ctx)` 将 `Attempt == 2` 派发至 `newID` 跑完至 `SUCCEEDED`（`-race` 零告警！）。
7. **`TestStage15E2E_GracefulPauseVsCancelAndDelayedCompleteRace`**：
   - 包含 2 个子用例，全部走真实三方链路：
     - `(a) TwoPhaseGracefulPauseAndResume`：真实 `TaskWorker` 阻塞执行，经 HTTP `POST /api/v1/tasks/{id}/pause` 触发两阶段协作暂停 -> 执行器收到 pause 信号后通过 `rt.Checkpoints().Save(ctx, executor.Checkpoint{OutcomeDigest: "sha-pause", Data: []byte(`{"paused":true}`)})` 落盘暂停检查点 -> `TaskActor` 收敛 `PAUSING -> PAUSED`（`Leases == 0`）-> HTTP `POST /api/v1/tasks/{id}/resume` 推进 `Attempt == 2` 并携带 `CheckpointSeq == 1` 恢复跑完至 `SUCCEEDED`；
     - `(b) CancelVsDelayedCompleteIrreversible`：通过锁外调用的 `beforeComplete` 钩子卡住 `Attempt == 1` 的 `CompleteTask` 回调，此时 HTTP `POST /api/v1/tasks/{id}/cancel` 将任务终结为 `CANCELED` 并向真实 worker 发 `/abort_task` -> 放行迟到的 `CompleteTask(SUCCEEDED)` -> 断言迟到回调被 `TaskActor` 拒绝，`GET /api/v1/tasks/{id}` 严格停留在 `CANCELED`，且 `ProcessRegistry` 槽位归零。

#### D. 安全与隔离场景（Security & Isolation — 3 条）
8. **`TestStage15E2E_WorkerAppAPITokenEnforcementAndHeaderSpoofingBlocked`**：
   - 针对启用 `MuxWithAppToken("stage15-worker-token")` 的真实 `TaskWorker`，依次以缺失 `dapr-api-token`、空字符串与伪造错误 token 请求 `/ping`、`/start_task`、`/pause_task`、`/abort_task`、`/enqueue_decision` -> 全部必须返回 `401 Unauthorized`，执行器计数 `== 0`，`workerstate` 零状态变更。
9. **`TestStage15E2E_CrossTenantOwnerCollisionAndForgedLeaseCannotHijack`**：
   - 配置 `MaxConcurrency: 2`，同时提交两个易触发分隔符碰撞且**跨世代**的跨租户任务：`T1 = (RunID: "run:a", NodeAddr: "b", Generation: 6)`（先持活跃租约阻塞在执行器中）与 `T2 = (RunID: "run", NodeAddr: "a:b", Generation: 3)`（若 `OwnerScopeKey` 误用裸 `:` 拼接，`g3` 会被 `g6` 误覆盖拒绝！）；
   - 断言二者同时持有合法并发租约；活跃期间向真实 `TaskActor` 注入伪造 `ProcessID: "proc-forged"` 的 `WorkerDeadReq`（返回 `Accepted: true, Requeued: false`）与错 `LeaseID` 的 `Checkpoint`/`CompleteTask`（返回 `Accepted: false`）；放行后 `T1`、`T2` 各自独立完成至 `SUCCEEDED`，槽位归零。
10. **`TestStage15E2E_FourFormalFortressesPresentAndWithinStateBudgets`**：
    - 使用标准库 `os.ReadFile` + `encoding/json` 读取 `../../verification/tla/generated/proofs.lock.json`（零 `internal/` 导入，遵守 `[NIB001]`），按真实 JSON schema 字段 `models`、`distinct_states`、`source_specs`、`tla_file`、`cfg_file` 断言全部路径不含 `..`、`\` 或前导 `/`，且 Stage 15 四座形式化堡垒全部在账并落于防爆炸预算红线内：
      - `ProcessRegistry`：`0 < distinct_states <= 500000`；
      - `TaskRegistryCluster`：`0 < distinct_states <= 800000`；
      - `TaskWorker`：`0 < distinct_states <= 100000`；
      - `TaskWorkerCluster`：`0 < distinct_states <= 200000`。

---

## 5. Stage 15 全量总验收门禁清单（7 项全部全绿方可宣告 Stage 15 完工）

> PowerShell 5.1 请使用 `;` 分隔命令并逐条核验 `$LASTEXITCODE -eq 0`；严禁使用 `--force` 或 `SOFA_TLA_FORCE=1`。

1. **三方真实混沌与安全专项 `-race` 门禁**：
   ```powershell
   go test -race -count=1 -v ./nib/server -run TestStage15E2E
   ```
2. **领域纯度门禁（含 `nib/worker/gen/workerstate/domain` 与全部 Actor `domain`）**：
   ```powershell
   go run ./cmd/hookspurity ./internal/actor/... ./nib/...
   ```
3. **`nib` 物理隔离边界门禁（`[NIB001]`/`[NIB002]`）**：
   ```powershell
   go run ./cmd/nibboundary ./nib/...
   ```
4. **全链路相关包 `-race` 回归门禁**：
   ```powershell
   go test -race -count=1 ./nib/worker/... ./nib/actor/task/... ./nib/actor/registry/... ./nib/actor/gen/... ./nib/server/... ./nib/specgen/... ./cmd/sofa-spec-gen/... ./verification/tla/... ./internal/actor/run/...
   ```
5. **形式化模型增量锁账与全套 `-tags formal` 负向反例门禁（不加 `-Force`！）**：
   ```powershell
   ./scripts/verify-tla.ps1
   ```
6. **架构依赖快照门禁**：
   ```powershell
   go test -count=1 ./tests/arch/...
   ```
7. **仓库质量总门禁（`funlen <= 80`、`gocognit <= 30`、`deadcode` 与反向依赖测试闭包）**：
   ```powershell
   go run ./scripts/check-go-quality.go
   ```
