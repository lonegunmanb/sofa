# 分片 258：`TaskWorker` 切流一（接单、轮转 Fencing 与即时控制路径绑定 `workerstate` 状态机，根除 TOCTOU）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [task-dispatch-formal-hardening-design.md](./task-dispatch-formal-hardening-design.md)（尤其是 §3.3）。
> **所属阶段**：阶段 B（工具链小步扩展 & `TaskWorker` 接单/Fencing/去重纯状态机）
> **前置依赖**：`257`。
> **工作量预算**：`C=3, B=2, L=2 (nib/worker/{worker,handlers,llm_proxy,types,assignments}.go ≈1,420 LOC + surgical edits to execute.go/sidecar_handlers.go ≈25 lines), S=3, G=0 => SWU=10`（上限 `<=10`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  将 `nib/worker` 的接单（`handleStartTask`）、进程身份轮转（`selfFence`）、停机收口（`stopActive`/`Stop`/`Start`）、即时控制（`handleAbortTask`、`handleEnqueueDecision`、`handlePing`）及旁路查询（`SessionsForTask`、`sidecarRegistryFor`、`ProcessID`、`ActiveTasks`）切至分片 `257` 已验证的 `nib/worker/gen/workerstate` 内存状态机，彻底消灭所有锁外读 `w.ProcessID()` TOCTOU 窗口与手写 `assignments.go`：
  1. **单一非 I/O 控制锁 `w.mu`（即上位设计中的 `ctrlMu`）+ 预登记句柄表 + `epochCtx`**：
     - 沿用既有字段名 `w.mu`（减少过渡期噪音）作为唯一非 I/O 控制锁，同时包住“纯内存 `w.stateMachine.On*` 调用 + `w.active` 运行时句柄表同步 + 局部字段快照”；
     - **一切 I/O（`resolveSecrets`、`startLLMProxy`、`proxy.Close()`/`Revoke()`、`sidecar.CleanupAll()`、Dapr RPC、`waitForActiveDone`）及 `w.closeStateMachine()` 严格在 `w.mu` 之外执行**（`turnrt.Machine.Close()` 会等待 `inFlight.Wait()`，严禁持锁调用！）；
     - 所有调用 `w.stateMachine.On*` 的位置均必须防御 `err != nil || resp == nil`（覆盖 `Stop()` 关闭后并发收尾收到 `turnrt.ErrClosed` 的窗口，零空指针 panic！）；
  2. **两阶段原子接单闭环（消除双解析、TOCTOU 与密钥/代理/槽位泄漏）**：
     - 保留 `req.TaskID == "" -> req.Spec.TaskID` 向下兼容回退；
     - Step 1（持 `w.mu`）：`OnBeginReserve` 成功即预登记 `*activeTask`（派生自 `w.epochCtx`，带幂等 `closeDone()` 与 `phase = domain.PhaseReserving`）；
     - Step 2（锁外）：`resolveSecrets` + `startLLMProxy`；任一失败则 `rollbackStartReserve`（`OnRollbackReserve` + 删句柄 + `closeDone` + 锁外清密钥/关代理，绝不污染 `Completed`）；
     - Step 3（持 `w.mu`）：`OnCommitLaunch`：处理 `CommitFenced`/`CommitMissing`/`turnrt.ErrClosed`、`CommitAborted`（若 `handle.pauseEpoch > 0` 临时写入 `w.pauseHandoffs` 409 留存）与 `CommitAccepted`（挂接 `secrets`/`proxy`、晋升 `PhaseRunning`、解锁后 `go w.runTask(handle)`）；
  3. **全控制面单锁原子化 + 锁内快照 + 清理旧死代码**：
     - `handleAbortTask`、`handleEnqueueDecision`、`handlePing` 单锁原子执行（零锁外 `w.ProcessID()`）；
     - `selfFence`、`handleAbortTask` 与 `stopActive` 统一在 `w.mu` 内快照 `proxy := act.proxy` 与 `reserving := act.phase == domain.PhaseReserving`，解锁后仅操作局部变量，零锁外读受保护字段、零锁内 I/O；
     - 补全 `selfFence` 末尾的 `w.sidecar.CleanupAll()`、`w.opts.OnProcessIDChanged(oldID, newID)` 与 `w.RegisterOnce(ctx)`；
     - 删除 `nib/worker/assignments.go` 及全部被替代的私有旧辅助函数；在 `scripts/deadcode-allowlist.txt` 登记外部测试/嵌入式调用保留方法 `TaskWorker.EnqueueDecision`，并保留 `worker.go:271` 的 `w.ActiveTasks()` 调用；
     - 更新 `tests/arch/testdata/nib_dependency_snapshot.json`。
- **严禁触碰的禁区**：
  - 严禁在本片删除 `nib/worker/pause_handoff.go` 或 `handlers.go:404 controlActive`（`handlePauseTask` 在 `258` 过渡期仍依赖它，完整切流与删除留给分片 `259`）；
  - 严禁在持有 `w.mu` 期间调用任何 I/O 或 `w.closeStateMachine()`；
  - 严禁解锁后直接读取 `act.phase` 或 `act.proxy`（必须在持锁期间快照到局部变量！）；
  - 严禁手改 `nib/worker/gen/workerstate/*.gen.go`；
  - 严禁修改既有 HTTP 路由、状态码或 JSON 响应契约；
  - 严禁触碰 `TaskActor`、`ProcessRegistryActor` 或任何 `.tla` 模型。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Delete | `nib/worker/assignments.go` | 删除手写 `assignmentLedger`（全部收敛至已验证的 `workerstate/domain`） |
| Modify | `nib/worker/types.go` | `TaskWorker` 增加 `stateMachine *workerstate.TaskWorkerActor`、`closeSMOnce sync.Once`、`epochCtx`/`epochCancel`，移除 `completed *assignmentLedger`；`activeTask` 增加 `key string`、`phase domain.EntryPhase`、`doneOnce sync.Once` 与 `closeDone()`；`Options` 增加可选 `LedgerLimit int` |
| Modify | `nib/worker/worker.go` | `NewTaskWorker` 初始化 `workerstate.NewMachine` 与 `epochCtx`；`selfFence` 切至单次 `OnSelfFenceRotate` + 锁内快照 + 锁外收尾（含 `sidecar.CleanupAll`/`OnProcessIDChanged`/`RegisterOnce`）；`stopActive` 改锁内快照 + 锁外 revoke/cancel/`closeDone`；`Start`（含 `RegisterOnce` 失败分支）与 `Stop` 锁外调用 `w.closeStateMachine()`；删除旧 `fenceActiveLocked`（保留 `heartbeatOnce` 中 `w.ActiveTasks()`） |
| Modify | `nib/worker/handlers.go` | `handleStartTask` 保留 `TaskID -> Spec.TaskID` 回退并切至两阶段 `beginStartReserve` / `commitStartLaunch` / `rollbackStartReserve`；`handleAbortTask`、`handleEnqueueDecision`、`handlePing` 切至单锁原子状态机调用（均防御 `err != nil || resp == nil`）；删除旧 `reserveTask`/`precheckReservation`/`commitReservation`/`findDuplicateLocked`/`assignmentMatches`/`activeKey`/`lookupActive`（**保留 `controlActive` 供 `handlePauseTask` 过渡期使用**） |
| Modify | `nib/worker/llm_proxy.go` | 删去不再需要的二次锁 `attachLLMProxy`、`rollbackReservation` 与已无调用方的 `(*activeTask).revokeProxy`（仅保留纯锁外 `startLLMProxy`、`closeProxy` 等辅助） |
| Modify | `nib/worker/execute.go` | `runTask` 改用 `defer act.closeDone()`；`removeActive` 桥接 `OnSettleActive`（容忍 `turnrt.ErrClosed` 并按指针身份删 `w.active[act.key]`）；`SessionsForTask` 过滤非 `PhaseRunning`/fenced 条目；`newTaskRuntime:500` 改用 `act.assign.ProcessID`；`EnqueueDecision` 委托 `OnCheckDecisionTarget` 并删除多余 `enqueueDecisionForRequest` |
| Modify | `nib/worker/sidecar_handlers.go` | `sidecarRegistryFor`（L81–96）过滤 `act == nil || act.phase != domain.PhaseRunning || act.fenced` |
| Modify | `scripts/deadcode-allowlist.txt` | 新增 1 条：`nib/worker/execute.go TaskWorker.EnqueueDecision # exported in-process decision enqueue helper used by worker tests and embedded callers` |
| Modify | `nib/worker/worker_test.go`、`nib/worker/human_handoff_test.go` | 3 处旧 `w.completed` 白盒测试迁至 `Options.LedgerLimit` + `w.stateMachine.Snapshot()`；在 `newTestWorker`（`worker_test.go:167`）补充 `t.Cleanup(w.Stop)` 防 `wakeLoop` 协程残留 |
| Create | `nib/worker/stage15_admission_fencing_test.go` | 15 条覆盖两阶段接单、并发 `-race` TOCTOU 强压、密钥/proxy 零泄漏、Dapr AppToken 与安全隔离的绵密测试（全部 `t.Cleanup(w.Stop)`） |
| Update | `tests/arch/testdata/nib_dependency_snapshot.json` | 纳入 `nib/worker -> nib/worker/gen/workerstate` 依赖快照 |

---

## 3. 保姆级实施步骤与精确契约

### 步骤 3.1：`TaskWorker` 结构、锁规约与生命周期改造（`types.go`、`worker.go`）

1. **锁规约与句柄辅助（`types.go`）**：
   - `TaskWorker` 沿用现有 `w.mu` 作为上位设计唯一的非 I/O 控制锁 `ctrlMu`，新增 `stateMachine *workerstate.TaskWorkerActor`、`closeSMOnce sync.Once`、`epochCtx context.Context`、`epochCancel context.CancelFunc`，移除 `completed *assignmentLedger`；
   - `activeTask` 新增 `key string`、`phase domain.EntryPhase`、`doneOnce sync.Once`，并定义幂等方法：
     ```go
     func (a *activeTask) closeDone() {
         if a != nil && a.done != nil {
             a.doneOnce.Do(func() { close(a.done) })
         }
     }
     ```
   - 新增局部快照辅助结构体（彻底消除锁外读 `act.phase`/`act.proxy` 的 `-race` 风险！）：
     ```go
     type handleStopSnapshot struct {
         act       *activeTask
         proxy     *llmproxy.Attempt
         reserving bool
     }
     ```
2. **`NewTaskWorker`、`closeStateMachine`、`Start`、`Stop`（`worker.go`）**：
   - `NewTaskWorker` 派生 `epochCtx, epochCancel := context.WithCancel(runCtx)`，调用 `sm, err := workerstate.NewMachine(processID, opts.Capacity.MaxConcurrency, opts.LedgerLimit)`（失败即 `cancelRun()` 并返回错误）；
   - 定义 `func (w *TaskWorker) closeStateMachine()`：**严禁在持有 `w.mu` 期间调用**，通过 `w.closeSMOnce.Do` 调用 `if w.stateMachine != nil { w.stateMachine.Close() }`；
   - `Start()` 在 `RegisterOnce` 失败早退分支、以及 `<-ctx.Done()` / `<-w.stopCh` 退出分支均调用 `w.closeStateMachine()`；`Stop()` 在 `w.stopActive(true)` 之后、锁外调用 `w.closeStateMachine()`；
   - 保留 `heartbeatOnce`（`worker.go:271`）中的 `w.ActiveTasks()` 调用（防 `TaskWorker.ActiveTasks` 触发 `deadcode`）。
3. **`selfFence` 完整收尾（补齐原 `worker.go:333-340` 全部 3 步 + 锁内快照！）**：
   ```go
   func (w *TaskWorker) selfFence(ctx context.Context, authoritativeTaints []string, known bool) error {
       newID := uuid.NewString()
       w.mu.Lock()
       resp, err := w.stateMachine.OnSelfFenceRotate(context.Background(), &domain.SelfFenceRotateReq{NewProcessID: newID})
       if err != nil || resp == nil || resp.Outcome != domain.RotateApplied {
           w.mu.Unlock()
           return err
       }
       oldID := w.processID
       w.processID = newID
       oldEpochCancel := w.epochCancel
       w.epochCtx, w.epochCancel = context.WithCancel(w.runCtx)
       snaps := make([]handleStopSnapshot, 0, len(w.active))
       for _, act := range w.active {
           act.fenced = true
           snaps = append(snaps, handleStopSnapshot{
               act:       act,
               proxy:     act.proxy,
               reserving: act.phase == domain.PhaseReserving,
           })
       }
       clear(w.active)
       w.pauseHandoffs.reset()
       if known {
           w.taints = append([]string(nil), authoritativeTaints...)
       }
       w.mu.Unlock()

       // Everything below runs STRICTLY outside w.mu using local snapshots only!
       if oldEpochCancel != nil {
           oldEpochCancel()
       }
       for _, snap := range snaps {
           if snap.proxy != nil {
               _ = snap.proxy.Revoke()
           }
           snap.act.cancel()
           if snap.reserving {
               snap.act.closeDone()
           }
       }
       if w.sidecar != nil {
           w.sidecar.CleanupAll()
       }
       if w.opts.OnProcessIDChanged != nil {
           w.opts.OnProcessIDChanged(oldID, newID)
       }
       _, err = w.RegisterOnce(ctx)
       return err
   }
   ```
4. **`stopActive(markAborted bool)` 同步消除锁内 I/O 与锁外读竞争（`worker.go:351`）**：
   - 在 `w.mu` 内收集 `snaps := make([]handleStopSnapshot, 0, len(w.active))`（`if markAborted { act.aborted = true }`，并快照 `act.proxy` 与 `act.phase == domain.PhaseReserving`）；
   - 解锁后对每个 `snap` 执行 `if snap.proxy != nil { _ = snap.proxy.Revoke() }`、`snap.act.cancel()`，且 `if markAborted && snap.reserving { snap.act.closeDone() }`；
   - 删除旧的 `fenceActiveLocked`。

### 步骤 3.2：全控制面单锁原子化与 `ErrClosed` 防护（`handlers.go`、`llm_proxy.go`）

1. **`handleStartTask(wr, r)`**：
   - 先保留兼容性回退：`req.TaskID = strings.TrimSpace(req.TaskID); if req.TaskID == "" { req.TaskID = strings.TrimSpace(req.Spec.TaskID) }`；
   - **Step 1 `beginStartReserve(req)`（持 `w.mu`）**：
     - 查 `_, execOK := w.executors.Lookup(req.Spec.Executor)`；
     - 调 `resp, err := w.stateMachine.OnBeginReserve(...)`；
     - 若 `err != nil || resp == nil`：解锁后若 `errors.Is(err, turnrt.ErrClosed)` 返回 `503 WORKER_STOPPING`，否则 `500 INTERNAL`；
     - 按 `resp.Outcome` 映射：`ReserveInvalidInput` -> `400 INVALID_INPUT`；`ReserveStaleProcess` -> `ErrStaleProcess`（`409 STALE_PROCESS`）；`ReserveCapacityFull` -> `ErrWorkerCapacity`（`409 CAPACITY_EXHAUSTED`）；`ReserveUnsupportedExecutor` -> `ErrUnsupportedExecutor`（`422 UNSUPPORTED_EXECUTOR`）；`ReserveDuplicate` -> `200 StartTaskResp{Accepted: true, Duplicate: true, ProcessID: resp.ProcessID}`；
     - `ReserveAccepted` -> 在同一把 `w.mu` 内基于 `w.epochCtx` 预创建 `&activeTask{key: resp.Key, phase: domain.PhaseReserving, ...}` 存入 `w.active[resp.Key]`，解锁。
   - **Step 2（锁外 I/O）**：
     - `resolved, err := w.resolveSecrets(r.Context(), req)`；失败 -> `w.rollbackStartReserve(req.ProcessID, key, handle, nil, nil)` + `writeReserveError(wr, err)`；
     - `proxyAttempt, err := w.startLLMProxy(r.Context(), req)`；失败 -> `w.rollbackStartReserve(req.ProcessID, key, handle, resolved, nil)` + `writeReserveError(wr, err)`（保留 `"llm proxy"` 错误文本以兼容 `llm_proxy_test.go:546`）；
   - **Step 3 `commitStartLaunch(req.ProcessID, key, handle, resolved, proxyAttempt)`（持 `w.mu`）**：
     - 调 `resp, err := w.stateMachine.OnCommitLaunch(...)`；
     - 若 `err != nil || resp == nil || resp.Outcome == domain.CommitFenced || resp.Outcome == domain.CommitMissing`：
       - 若 `w.active[key] == handle` 则 `delete(w.active, key)`；解锁后 `handle.closeDone()`、`handle.cancel()`、`if resolved != nil { resolved.Clear() }`、`if proxyAttempt != nil { _ = proxyAttempt.Close() }`；若 `errors.Is(err, turnrt.ErrClosed)` 返回 `503 WORKER_STOPPING`，否则 `409 STALE_PROCESS`（绝不启动 `runTask`！）；
     - 若 `resp.Outcome == domain.CommitAborted`：
       - 若 `w.active[key] == handle` 则 `delete(w.active, key)`；
       - 若 `handle.pauseEpoch > 0`，临时写入 `w.pauseHandoffs.record(pauseHandoffKeyForAssign(handle.assign, resp.ProcessID), pauseHandoffResult{status: http.StatusConflict, reason: "pause checkpoint handoff was interrupted by abort"})`（259 删除 `w.pauseHandoffs` 后由 `domain` 统一接管）；
       - 解锁后 `handle.closeDone()`、`handle.cancel()`、`resolved.Clear()`、关闭 `proxyAttempt`，返回 `200 StartTaskResp{Accepted: true, ProcessID: resp.ProcessID}`（绝不启动 `runTask`！）；
     - 若 `resp.Outcome == domain.CommitAccepted`：
       - 挂接 `handle.secrets = resolved`、`handle.proxy = proxyAttempt`、`handle.phase = domain.PhaseRunning`；移除 `w.pauseHandoffs` 同键旧项；解锁后 `go w.runTask(handle)` 并返回 `200 StartTaskResp{Accepted: true, ProcessID: resp.ProcessID}`！
   - **`rollbackStartReserve(pid, key, handle, resolved, proxyAttempt)`**：
     - 持 `w.mu` 调 `_, _ = w.stateMachine.OnRollbackReserve(...)`（容忍 `turnrt.ErrClosed`），且**无论错误与否**只要 `w.active[key] == handle` 就 `delete(w.active, key)`；
     - 解锁后 `handle.closeDone()`、`handle.cancel()`、`if resolved != nil { resolved.Clear() }`、`if proxyAttempt != nil { _ = proxyAttempt.Close() }`。
2. **`handlePing`、`handleAbortTask`、`handleEnqueueDecision`**（全部防御 `err != nil || resp == nil`，零锁外 `w.ProcessID()`）：
   - `handlePing`：持 `w.mu` 调 `OnCheckPing` -> `ErrClosed` 返 `503`，`ControlStaleProcess` 返 `409 STALE_PROCESS`，`ControlMatched` 返 `200 PingResponse{OK: true, ProcessID: resp.ProcessID, AppID: w.AppID(), ActiveTasks: resp.ActiveCount}`；
   - `handleAbortTask`：持 `w.mu` 调 `OnRequestAbort` -> `ControlStaleProcess` 返 `409`；`ControlMatched` 在**持锁期间**取出 `act := w.active[resp.MatchedKey]`、置 `act.aborted = true`、快照 `proxy := act.proxy`，**解锁后**执行 `if proxy != nil { _ = proxy.Revoke() }` 与 `act.cancel()`，返 `200 {Accepted: true, Found: true, ProcessID: resp.ProcessID}`；`ControlNotFound` 返 `200 {Accepted: true, Found: false, ProcessID: resp.ProcessID}`；
   - `handleEnqueueDecision`：持 `w.mu` 调 `OnCheckDecisionTarget` -> `ControlStaleProcess` 返 `409`；`ControlMatched` 直接向 `w.active[resp.MatchedKey].enqueueDecision(req.Decision)` 入队并返 `200 {Accepted: true, Found: true, ProcessID: resp.ProcessID}`；`ControlNotFound`/`ControlAmbiguous` 返 `200 {Accepted: false, Found: false, ProcessID: resp.ProcessID, Reason: "no matching active attempt"}`。
3. **清理被替代的旧辅助函数**：删除 `handlers.go` 中的 `reserveTask`、`precheckReservation`、`commitReservation`、`findDuplicateLocked`、`assignmentMatches`、`activeKey`、`lookupActive`，以及 `llm_proxy.go` 中的 `attachLLMProxy`、`rollbackReservation`、`(*activeTask).revokeProxy`（`llm_proxy.go:124`，由局部快照 `proxy.Revoke()` 替代，不删会触发 `deadcode`）；**明确保留 `handlers.go:404 controlActive` 供 `handlePauseTask` 在 `258` 过渡期使用**！

### 步骤 3.3：`execute.go`、`sidecar_handlers.go`、`deadcode-allowlist.txt` 与依赖快照

1. `execute.go`：
   - `runTask` 改为 `defer act.closeDone()`；
   - `removeActive(act)`：在 `w.mu` 内调 `_, _ = w.stateMachine.OnSettleActive(context.Background(), &domain.SettleActiveReq{ProcessID: act.assign.ProcessID, Key: act.key, MarkFenced: act.fenced, SuppressCompletion: act.suppressCompletion})`（容忍 `turnrt.ErrClosed`），且仅当 `w.active[act.key] == act` 时 `delete(w.active, act.key)`；解锁后 `act.cancel()`；
   - `SessionsForTask` 与 `sidecar_handlers.go:89`（`sidecarRegistryFor`）过滤 `act == nil || act.phase != domain.PhaseRunning || act.fenced`；
   - `newTaskRuntime:500` 改用 `act.assign.ProcessID`；
   - `EnqueueDecision(taskID, decision)` 委托 `OnCheckDecisionTarget`（供测试及嵌入式调用），删除冗余 `enqueueDecisionForRequest`。
2. `scripts/deadcode-allowlist.txt`：按字母序添加 1 行：
   `nib/worker/execute.go TaskWorker.EnqueueDecision # exported in-process decision enqueue helper used by worker tests and embedded callers`
3. 迁移 3 处旧 `w.completed` 白盒单测（`worker_test.go:428-455,802`、`human_handoff_test.go:139`）并在 `worker_test.go:167 newTestWorker` 补 `t.Cleanup(w.Stop)`；
4. 运行 `go test ./tests/arch -run TestNibDependencyGraphSnapshot -update`。

---

## 4. 绵密四维测试用例设计（`nib/worker/stage15_admission_fencing_test.go`，全部 15 条必写，统一 `t.Cleanup(w.Stop)`）

#### A. 主流程（Happy Path）
1. **`TestTaskWorker_TwoPhaseStartCommitSettleAndCompletedRetryDedup`**：HTTP `POST /start_task` 执行并快速完成 -> 重放相同 `POST /start_task` -> 断言第二次返回 `200 {Accepted: true, Duplicate: true}` 且 `Executor.Execute` **严格仅调用 1 次**；同时覆盖仅填 `Spec.TaskID`（空顶层 `req.TaskID`）兼容回退。
2. **`TestTaskWorker_SelfFenceRotatesProcessIDAndRestoresFullCapacity`**：满载运行阻塞任务 `t1` -> 触发 `HeartbeatResp{FenceRequired: true}` -> 断言 `ProcessID` 轮转、触发 `OnProcessIDChanged(oldID, newID)`、重调 `RegisterOnce`、清理 `sidecar`、旧 `t1` 的 `ctx` 取消、旧 proxy 被 revoke，新 `ProcessID` 立刻可接同 `LeaseID` 新任务。
3. **`TestTaskWorker_PingAbortEnqueueDecisionSingleLockHappyPath`**：经 HTTP 验证 `/ping`（精确 `ActiveTasks` 与 `ProcessID`）、`/enqueue_decision`（精确投递至运行态任务）、`/abort_task`（取消执行并释放槽位）。

#### B. 典型错误流程（Typical Error Flows）
4. **`TestTaskWorker_SecretResolutionFailureRollsBackWithoutPoisoningDedup`**：首次 `SecretResolver` 失败、第二次成功 -> 首次返回 `422/500`，`ActiveTasks() == 0`、`stateMachine.Snapshot().ActiveCount == 0` 且 `Completed` 无记录 -> 重试相同 `POST /start_task` 成功执行。
5. **`TestTaskWorker_LLMProxyStartFailureClearsSecretsAndRollsBackSlot`**：`SecretResolver` 追踪密钥 buffer 并让 `LLMProxy` 启动失败 -> 断言返回 `500`（消息含 `"llm proxy"`）、密钥内存已清零、槽位归还且未记入 `Completed`。
6. **`TestTaskWorker_CapacityUnsupportedAndEmptyTaskIDReturnExpectedHTTPStatus`**：满容返回 `409 CAPACITY_EXHAUSTED`、未注册执行器返回 `422 UNSUPPORTED_EXECUTOR`、顶层与 `Spec.TaskID` 均为空返回 `400 INVALID_INPUT`，零副作用。

#### C. 对抗性边缘情况（Adversarial Edge Cases）
7. **`TestTaskWorker_ConcurrentDuplicateStartDuringSecretResolutionResolvesOnlyOnce`（`-race`）**：`SecretResolver` 阻塞在 gate -> 并发 8 个同 `LeaseID` 的 `POST /start_task` -> 断言 `SecretResolver.Resolve` **仅调用 1 次**，其余 7 个立即返回 `200 Duplicate=true`，放行后 `Executor.Execute` **仅调用 1 次**！
8. **`TestTaskWorker_SelfFenceDuringSecretResolutionPreventsLaunchAndClearsSecrets`（`-race`）**：`POST /start_task(p1)` 阻塞在 `SecretResolver` -> 触发 `selfFence` 轮转到 `p2` -> 放行返回敏感密钥 -> 断言返回 `409 STALE_PROCESS`、**`Executor.Execute` 次数为 `0`**、密钥清零、proxy 关闭、`p2` 零污染！
9. **`TestTaskWorker_AbortDuringSecretResolutionPreventsLaunchAndDedupesRetry`（`-race`）**：`POST /start_task(p1, l1)` 阻塞在 `SecretResolver` -> 期间收到 `POST /abort_task(p1, l1)` -> 放行 -> 断言 **`Executor.Execute` 次数为 `0`**、槽位释放、密钥清零，且延迟重放 `POST /start_task(p1, l1)` 返回 `Duplicate=true` 绝不启动！
10. **`TestTaskWorker_PauseDuringSecretResolutionWakesImmediatelyOnRollbackOrFence`（`-race`）**：`POST /start_task(p1, l1)` 阻塞在 `SecretResolver` -> 并发发带 `5s` 请求超时的 `POST /pause_task(p1, l1)` -> 触发 `SecretResolver` 失败走 `RollbackReserve`（另建子用例覆盖期间 `selfFence`）-> 断言 `handle.closeDone()` 立即唤醒 `handlePauseTask`（耗时 `< 500ms`，远小于 `5s` deadline！）、`resp.Reason == "pause checkpoint handoff was not confirmed"`（非 `"did not complete before the request deadline"`）且零 double-close panic！
11. **`TestTaskWorker_LateP1ExitAndStopConcurrentSettleAreSafe`（`-race`）**：
    - 子用例 (a)：`p1` 任务延迟 50ms 退出 -> `selfFence` 轮转 `p2` 并启动同 `LeaseID` -> 旧 `p1` 退出后 `p2` 任务与 `ActiveCount == 1` 完好无损；
    - 子用例 (b)：`Stop()` 与在途 `SecretResolver` / `runTask` 收尾并发执行 -> 断言遇到 `turnrt.ErrClosed` 零 panic、零死锁、密钥/proxy 正确清理！
12. **`TestTaskWorker_SidecarAndSessionsIgnoreReservingAndFencedTasks`**：在 `PhaseReserving` 及 `selfFence` 后调 `SessionsForTask` 与 `sidecarRegistryFor`，断言均返回 `nil`/`false`。

#### D. 安全与隔离场景（Security & Isolation）
13. **`TestTaskWorker_HighContentionTOCTOUStormUnderRace`（`-race` 安全强压）**：持续 200ms 并发 12 个 goroutine 混打 `/start_task`、`/abort_task`、`/enqueue_decision`、`/ping`，同时每 10ms 触发 `selfFence` 并通过 `OnProcessIDChanged` 记录已退休 `oldID` 集合 -> 额外并发向**明知已退休的 `oldID`** 发送 `TaskID` 带 `"stale-"` 前缀的 `/start_task` -> 断言 `-race` 零竞态：
    - 所有 `"stale-"` 请求 **100% 返回 `409 STALE_PROCESS` 且 0 次进入 `Executor.Execute`**；
    - **同一 `ProcessID` 世代内**并发 `Executor.Execute` 数恒 `<= MaxConcurrency`；
    - 任意时刻 `w.ActiveTasks() <= MaxConcurrency`，全部任务结束后 `w.ActiveTasks() == 0` 且与 `stateMachine.Snapshot().ActiveCount == 0` 一致。
14. **`TestTaskWorker_MuxWithAppTokenRejectsUnauthorizedAcrossAllControlRoutes`**：启用 `MuxWithAppToken("secret-token")` 后对 5 个控制端点发送缺失或错误 `dapr-api-token` -> 全部返回 `401 Unauthorized` 且零触达 `stateMachine`。
15. **`TestTaskWorker_AmbiguousDecisionNeverRoutesAcrossConcurrentAttempts`**：`MaxConcurrency=2` 下同 `TaskID` 运行两个不同 attempt，发省略 `LeaseID`/`Generation`/`Attempt` 的 `POST /enqueue_decision` -> 断言返回 `Accepted: false, Found: false`，两 attempt 均未收到泄露的决策载荷。

---

## 5. 验收门禁清单（全部全绿方可提交本片）

1. `go test -race -count=1 ./nib/worker/...` 全绿（含既有全部单测 + 新增 15 条测试，零数据竞争）；
2. `go run ./cmd/hookspurity ./nib/...` 与 `go run ./cmd/nibboundary ./nib/...` 全绿；
3. `go test -count=1 ./tests/arch/...` 全绿（含已更新的 `nib_dependency_snapshot.json`）；
4. `./scripts/verify-tla.ps1`（默认 `--check-lock`，**不加 `-Force`**）全绿；
5. `go run ./scripts/check-go-quality.go` 全绿（验证 `deadcode` 含 allowlist 1 条零违规、`funlen <= 80`、`gocognit <= 30`）。
