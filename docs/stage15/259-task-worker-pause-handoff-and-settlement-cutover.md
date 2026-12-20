# 分片 259：`TaskWorker` 切流二（协作暂停握手、Checkpoint 记录与原子收口切至 `workerstate`，删除 `pause_handoff.go`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [task-dispatch-formal-hardening-design.md](./task-dispatch-formal-hardening-design.md)（尤其是 §3.3）。
> **所属阶段**：阶段 B（工具链小步扩展 & `TaskWorker` 接单/Fencing/去重纯状态机）
> **前置依赖**：`258`。
> **工作量预算**：`C=2, B=2, L=2 (nib/worker/{pause_handoff,handlers,execute,worker,types}.go 剩余暂停与收口段 ≈600 LOC), S=3, G=0 => SWU=9`（上限 `<=10`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  完成 `TaskWorker` 到 `nib/worker/gen/workerstate` 内存状态机的最后一块拼图——将协作暂停握手（`handlePauseTask`）、暂停 Checkpoint 记录（`recordPauseCheckpoint`）与任务退场结算（`finalizePauseHandoff` + `removeActive`）全部收敛为单次 `w.stateMachine` 原子转移，彻底删除手写 `nib/worker/pause_handoff.go` 与过渡态代码：
  1. **消除“退场删 `Active` 与写 `PauseHandoffs` 之间的竞态缝隙”**：
     - 旧实现在 `runTask` 里分两段 `defer`（先 `finalizePauseHandoff` 再 `removeActive`），且在 `handlePauseTask` 中先锁外读 `w.ProcessID()` 再查 `w.pauseHandoffs` 再调 `controlActive`；
     - 切流后，`handlePauseTask` 在单把 `w.mu` 内一次调用 `w.stateMachine.OnRequestPause` 完成 `process_id` 校验 + 活跃匹配 + 留存查询（**彻底清零 `nib/worker/handlers.go` 全部锁外读 `w.ProcessID()`**！）；
     - `runTask` 退场时将原先分离的 `finalizePauseHandoff` 与 `removeActive` 合并为单次原子 `w.settleActive(act)`（持 `w.mu` 调 `w.stateMachine.OnSettleActive` 同步删除 `Active`、结算 `PauseHandoffs` 并按条件写入 `Completed`，再删除 `w.active[act.key]`，最后才执行 `defer act.closeDone()` 唤醒等待的 `handlePauseTask`！）；
  2. **Checkpoint 失败原因前置严格脱敏（守住 `issue114_redaction_test.go` 安全红线）**：
     - 在 `recordPauseCheckpoint(act, epoch, err)` 中，调用 `w.stateMachine.OnRecordPauseCheckpoint` **之前**使用 `act.secrets.ScrubStrict(err.Error())` 对失败原因脱敏，并检测 `errors.Is(err, context.DeadlineExceeded)` 传入 `TimedOut`，确保纯域账本与 HTTP 响应绝不泄露明文密钥；
  3. **彻底清理手写账本与全部过渡期代码**：
     - 删除 `nib/worker/pause_handoff.go`、`TaskWorker.pauseHandoffs` 字段、`handlers.go` 中的 `controlActive`/`markPauseRequestedLocked`/`retainedPauseHandoff`/`pauseHandoffForAssign` 以及 `258` 中 `CommitAborted` 临时写 `w.pauseHandoffs` 的过渡代码；
     - 同步清理 `activeTask` 上不再需要的冗余字段（`pauseAccepted`、`pauseErr`），保留并发信号与运行时字段（`pauseCh`、`pauseOnce`、`paused`、`pauseEpoch`、`aborted`、`fenced`、`suppressCompletion`）；
     - 补齐 14 条高强度 `-race` 混沌与安全对抗测试，确认 `TaskWorker` 全量测试与 `deadcode` / `hookspurity` / `nibboundary` / `check-go-quality.go` 全绿。
- **严禁触碰的禁区**：
  - 严禁在 `runTask` 中把 `defer act.closeDone()` 放在 `defer w.settleActive(act)` 之后（Go `defer` 为 LIFO，**必须先注册 `defer act.closeDone()`、再注册 `defer w.settleActive(act)`**，保证 `settleActive` 写完 `PauseHandoffs` 之后才关闭 `act.done`！）；
  - 严禁把未脱敏的 `err.Error()` 直接写入 `OnRecordPauseCheckpoint`（必须先经 `act.secrets.ScrubStrict`）；
  - 严禁在持有 `w.mu` 期间调用 `waitForActiveDone`（必须解锁后再阻塞等待 `<-target.done`！）；
  - 严禁手改 `nib/worker/gen/workerstate/*.gen.go` 或改动 `worker_state_spec.go`；
  - 严禁破坏 `handlePauseTask` 既有 HTTP 状态码与 JSON 响应契约（`200` / `409` / `502` / `504` / `503`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Delete | `nib/worker/pause_handoff.go` | 删除手写 `pauseHandoffLedger`、`pauseHandoffKey`、`pauseHandoffResult`（全部由已验证的 `workerstate/domain` 承载） |
| Modify | `nib/worker/types.go` | 从 `TaskWorker` 删除 `pauseHandoffs *pauseHandoffLedger`；从 `activeTask` 删除已迁入状态机的冗余字段 `pauseAccepted`、`pauseErr` |
| Modify | `nib/worker/worker.go` | 删除 `NewTaskWorker` 与 `selfFence` 中的 `w.pauseHandoffs` 初始化/重置代码 |
| Modify | `nib/worker/handlers.go` | `handlePauseTask` 切至单锁原子 `w.stateMachine.OnRequestPause` + 锁外 `waitForActiveDone` + `w.lookupPauseHandoff(target.assign)`；移除 `258` 中 `commitStartLaunch` 临时读写 `w.pauseHandoffs` 代码；删除 `controlActive`、`markPauseRequestedLocked`、`retainedPauseHandoff`、`pauseHandoffForAssign`；将 `writePauseHandoffResponse` 改接 `domain.PauseHandoffResult` |
| Modify | `nib/worker/execute.go` | `runTask` 合并 `defer w.finalizePauseHandoff` + `defer w.removeActive` 为单次 `defer w.settleActive(act)`（位于 `defer act.closeDone()` 之后注册，即先于 `closeDone` 执行！）；`recordPauseCheckpoint` 切至先脱敏再调 `w.stateMachine.OnRecordPauseCheckpoint`；删除 `finalizePauseHandoff` 与旧 `removeActive` |
| Modify | `nib/worker/worker_test.go` | 将 `TestPauseHandoffLedgerMatchesExactFenceAndRemovesStaleResult`（L730–765）迁至通过 `TaskWorker` HTTP `/start_task`+`/pause_task` 或 `domain.State` 导出转移函数验证（**严禁把 `domain` 内部非导出 `recordPauseHandoff`/`removePauseHandoff` 改为导出**！） |
| Create | `nib/worker/stage15_pause_settlement_test.go` | 14 条覆盖协作暂停、Checkpoint 脱敏、退场原子结算、`-race` 多端点并发混沌与安全隔离的绵密测试 |

---

## 3. 保姆级实施步骤与精确契约

### 步骤 3.1：`handlePauseTask` 单锁原子改造（`nib/worker/handlers.go`）

1. **请求校验与单次状态机转移（持 `w.mu`）**：
   ```go
   func (w *TaskWorker) handlePauseTask(wr http.ResponseWriter, r *http.Request) {
       var req ControlTaskReq
       if !decodeJSON(wr, r, &req) {
           return
       }
       w.mu.Lock()
       resp, err := w.stateMachine.OnRequestPause(context.Background(), &domain.ControlReq{
           ProcessID:  req.ProcessID,
           LeaseID:    req.LeaseID,
           TaskID:     req.TaskID,
           Generation: req.Generation,
           Attempt:    req.Attempt,
       })
       if err != nil || resp == nil {
           w.mu.Unlock()
           writeStateMachineError(wr, err)
           return
       }
       switch resp.Outcome {
       case domain.ControlStaleProcess:
           w.mu.Unlock()
           writeError(wr, http.StatusConflict, "STALE_PROCESS", "process_id does not match")
           return
       case domain.ControlRetained:
           result := *resp.Retained
           pid := resp.ProcessID
           w.mu.Unlock()
           writePauseHandoffResponse(wr, result, pid)
           return
       case domain.ControlNotFound:
           pid := resp.ProcessID
           w.mu.Unlock()
           writeJSON(wr, http.StatusOK, ControlTaskResp{Accepted: true, Found: false, ProcessID: pid})
           return
       case domain.ControlMatched:
           target := w.active[resp.MatchedKey]
           pid := resp.ProcessID
           if target == nil {
               w.mu.Unlock()
               writeJSON(wr, http.StatusOK, ControlTaskResp{Accepted: true, Found: false, ProcessID: pid})
               return
           }
           target.paused = true
           target.pauseEpoch = resp.PauseEpoch
           target.pauseOnce.Do(func() { close(target.pauseCh) })
           assign := target.assign
           w.mu.Unlock()

           // Wait STRICTLY outside w.mu!
           if !waitForActiveDone(r.Context(), target) {
               writeJSON(wr, http.StatusGatewayTimeout, ControlTaskResp{
                   Accepted:  false,
                   Found:     true,
                   ProcessID: w.ProcessID(),
                   Reason:    "pause checkpoint handoff did not complete before the request deadline",
               })
               return
           }
           result, resultPID, ok := w.lookupPauseHandoff(assign)
           if !ok {
               writeJSON(wr, http.StatusGatewayTimeout, ControlTaskResp{
                   Accepted:  false,
                   Found:     true,
                   ProcessID: resultPID,
                   Reason:    "pause checkpoint handoff was not confirmed",
               })
               return
           }
           writePauseHandoffResponse(wr, result, resultPID)
       }
   }
   ```
   > **保姆级函数长度与错误辅助提醒**：
   > 1. 按上面直接写进 `handlePauseTask` 可能接近或超过 `funlen <= 80`！请把“锁内调用 `OnRequestPause` 并返回 `(outcome, pid, target, assign, retained, err)`”抽成 25 行辅助函数 `w.requestPauseState(req)`，使 `handlePauseTask` 与 `requestPauseState` 均稳居 `<= 45` 行、`gocognit <= 12`！
   > 2. **`writeStateMachineError(wr http.ResponseWriter, err error)` 精确实现**（若 `258` 已抽出则直接复用，否则在本片抽出并与 `258` 各控制端点共用，避免重复代码）：
   >    ```go
   >    func writeStateMachineError(wr http.ResponseWriter, err error) {
   >        if errors.Is(err, turnrt.ErrClosed) {
   >            writeError(wr, http.StatusServiceUnavailable, "WORKER_STOPPING", "worker is stopping")
   >            return
   >        }
   >        msg := "worker state machine unavailable"
   >        if err != nil {
   >            msg = err.Error()
   >        }
   >        writeError(wr, http.StatusInternalServerError, "INTERNAL", msg)
   >    }
   >    ```
2. **`lookupPauseHandoff(assign executor.AssignedTask) (domain.PauseHandoffResult, string, bool)`**：
   - 在 `w.mu` 内调用 `_, dom := w.stateMachine.Snapshot()`（容忍已关闭，直接读取快照）；
   - `pid := dom.ProcessID`；以 `domain.PauseHandoffKey{ProcessID: assign.ProcessID, LeaseID: assign.LeaseID, TaskID: assign.TaskID, Generation: assign.Generation, Attempt: assign.Attempt}` 调 `dom.PauseHandoffs.Lookup(key)` 返回 `(res, pid, ok)`！
   - 注意：若 `assign.ProcessID` 已被 `selfFence` 轮转，则 `dom.PauseHandoffs` 已清空，`Lookup` 返回 `ok = false` -> `handlePauseTask` 立即返回 `504 "pause checkpoint handoff was not confirmed"`（绝不把旧进程状态混给新进程！）。
3. **`writePauseHandoffResponse(wr http.ResponseWriter, result domain.PauseHandoffResult, processID string)`**：
   - 使用 `result.NormalizedStatus()` 作为 HTTP 状态码，返回 `ControlTaskResp{Accepted: result.Accepted, Found: true, ProcessID: processID, Reason: result.NormalizedReason()}`（`SettleActive` 构造 `Accepted=true` 时写入空 `Reason`，故 `NormalizedReason()` 返回 `""`，与原 `pauseHandoffResult.response` 100% 字节等价，切勿改动 `NormalizedReason()`）。

### 步骤 3.2：`recordPauseCheckpoint` 脱敏与 `settleActive` 原子收口（`nib/worker/execute.go`）

1. **`runTask` 的精确 `defer` 栈顺序（LIFO，严禁颠倒！）**：
   ```go
   func (w *TaskWorker) runTask(act *activeTask) {
       defer act.closeDone()           // 最后执行：唤醒等待 <-act.done 的 handlePauseTask
       defer w.settleActive(act)       // 在 closeDone 之前原子完成 PauseHandoffs + Completed + 删 w.active
       defer act.clearSecrets()        // 在事件刷尾与 Sidecar 清理之后清零内存密钥
       defer act.closeProxy()          // 关闭 LLM Proxy
       defer w.cleanupSidecarNode(act) // 在 rt.finalizeEvents / rt.closeHostHelper 之后、clearSecrets 之前清理 Sidecar
       rt := newTaskRuntime(w, act)
       defer rt.closeHostHelper()
       defer rt.finalizeEvents()       // 最先执行：刷尾事件与归档（此时 secrets 尚未清零，脱敏器完全可用）
       ...
   ```
   > **为什么 `clearSecrets()` 排在 `settleActive` 之前安全？**
   > 所有暂停 Checkpoint 失败原因都已在 `recordPauseCheckpoint` 中提前用 `act.secrets.ScrubStrict(...)` 脱敏并写入 `stateMachine`，`settleActive` 不需要再碰 `act.secrets`；且删除 `finalizePauseHandoff` 后请一并移除 `nib/worker/execute.go:12` 不再使用的 `"net/http"` import！
2. **`recordPauseCheckpoint(act *activeTask, epoch uint64, err error)`**：
   - 若 `act == nil || epoch == 0` 直接返回；
   - 在加锁前准备纯值参数：
     ```go
     accepted := err == nil
     timedOut := errors.Is(err, context.DeadlineExceeded)
     errReason := ""
     if err != nil {
         errReason = err.Error()
         if act.secrets != nil {
             errReason = act.secrets.ScrubStrict(errReason)
         }
     }
     ```
   - 持 `w.mu` 调用 `_, _ = w.stateMachine.OnRecordPauseCheckpoint(context.Background(), &domain.RecordPauseCheckpointReq{ProcessID: act.assign.ProcessID, Key: act.key, PauseEpoch: epoch, Accepted: accepted, ErrReason: errReason, TimedOut: timedOut})`（容忍 `turnrt.ErrClosed`）。
3. **`settleActive(act *activeTask)`**：
   - 持 `w.mu`：
     - 读取 `markFenced := act.fenced`、`suppress := act.suppressCompletion`；
     - 调用 `_, _ = w.stateMachine.OnSettleActive(context.Background(), &domain.SettleActiveReq{ProcessID: act.assign.ProcessID, Key: act.key, MarkFenced: markFenced, SuppressCompletion: suppress})`（容忍 `turnrt.ErrClosed`）；
     - 仅当 `w.active[act.key] == act` 时 `delete(w.active, act.key)`；
   - 解锁后调用 `act.cancel()`。
4. **验证 `pauseEpochFor` 与 `skipCompletion`**：
   - `pauseEpochFor(act)` 保持持 `w.mu` 检查 `if act.fenced || act.aborted { return 0 }; return act.pauseEpoch`；
   - `skipCompletion(act)` 保持持 `w.mu` 检查 `act.paused || act.aborted || act.fenced` 及 `act.ctx.Err() != nil`；
   - `handoffInterrupted(act)` 与 `suppressCompletion(act)` 保持与既有测试 100% 等价。

### 步骤 3.3：清理 `258` 临时代码与迁移 `worker_test.go:730`

1. 移除 `worker.go` 中 `NewTaskWorker` 与 `selfFence` 对 `w.pauseHandoffs` 的残留引用；
2. 移除 `handlers.go` 中 `commitStartLaunch` 对 `w.pauseHandoffs` 的临时 `record`/`remove`（`domain.CommitLaunch` 已在 `workerstate` 状态机内部原子完成 `409` 留存与旧留存清理！）；
3. 删除 `nib/worker/pause_handoff.go` 与 `handlers.go` 中的 `controlActive`/`markPauseRequestedLocked`/`retainedPauseHandoff`/`pauseHandoffForAssign`；
4. 迁移 `nib/worker/worker_test.go:730-765`（`TestPauseHandoffLedgerMatchesExactFenceAndRemovesStaleResult`）：**严禁把 `domain` 包的非导出 `recordPauseHandoff`/`removePauseHandoff` 改为导出（会破坏 `256` 契约并触发 `deadcode`）！** 改为以下二者之一：
   - (a) 经 `TaskWorker` HTTP `/start_task` + `/pause_task`（含重试 `/start_task` 清除旧留存）端到端验证；或
   - (b) 在 `worker_test.go` 中驱动 `domain.State` 的既有导出转移函数（`domain.Init` -> `BeginReserve` -> `CommitLaunch` -> `RequestPause` -> `RecordPauseCheckpoint` -> `SettleActive`，随后重放 `BeginReserve` -> `CommitLaunch` 清除旧留存）并对 `st.PauseHandoffs.Lookup(...)` 断言。

---

## 4. 绵密四维测试用例设计（`nib/worker/stage15_pause_settlement_test.go`，全部 14 条必写，统一 `t.Cleanup(w.Stop)`）

#### A. 主流程（Happy Path）
1. **`TestTaskWorker_PauseHandoffConfirmedAndRetainedReplayReturns200`**：运行中任务收到 `POST /pause_task` -> 执行器收到 `PauseRequested()`、保存 checkpoint（`TaskClient.Checkpoint` 接受）并退出 -> 断言 `POST /pause_task` 返回 `200 {Accepted: true, Found: true}`、`CompleteTask` 未调用、再次重放 `POST /pause_task`（覆盖省略 `Attempt: 0` 保留 `TaskID`/`Generation`/`LeaseID`，以及省略 `LeaseID: ""` 保留 `TaskID`/`Generation`/`Attempt` 两种模糊回退）均命中 `ControlRetained` 返回 `200`、随后重放 `POST /start_task` 命中 `Completed` 返回 `Duplicate=true`。
2. **`TestTaskWorker_PauseAfterReservingCommitImmediatelyTriggersHandoff`**：`POST /start_task` 阻塞在 `SecretResolver` -> 并发发 `POST /pause_task` 并用 `require.Eventually` 确认 `w.stateMachine.Snapshot()` 中该 `Active` 条目已置 `Paused == true` 后再放行 `SecretResolver` -> `CommitLaunch` 晋升并启动 `runTask` -> 执行器立刻看到已关闭的 `PauseRequested()`、保存 checkpoint 并退出 -> 断言 `POST /pause_task` 返回 `200 {Accepted: true}`（零丢失暂停信号、零竞态抖动！）。
3. **`TestTaskWorker_AtomicSettleEliminatesActiveToHandoffVisibilityGap`（`-race`）**：任务在收到 `POST /pause_task` 后瞬间完成暂停并退出，同时另一个 goroutine 紧密循环调用 `POST /pause_task` 100 次 -> 断言每次调用要么返回 `200 {Accepted: true}`（留存命中），绝不会在 `Active` 已删而 `PauseHandoffs` 未写的缝隙中错误返回 `Found: false`！

#### B. 典型错误流程（Typical Error Flows）
4. **`TestTaskWorker_PauseWithoutCheckpointReturns502AndAllowsRetry`**：执行器收到 `PauseRequested()` 后直接退出未保存 checkpoint -> 断言 `POST /pause_task` 返回 `502`、`Reason == "pause checkpoint was not accepted by the task actor"`、`Completed` 未记入该租约（`SuppressCompletion` 生效），随后重放 `POST /start_task` 允许重新执行且自动清除旧 `502` 留存！
5. **`TestTaskWorker_PauseCheckpointDeadlineExceededReturns504Retained`**：`TaskClient.Checkpoint` 返回 `context.DeadlineExceeded` -> 断言 `POST /pause_task` 返回 `504`（非 `502`），重放 `POST /pause_task` 仍返回留存 `504`。
6. **`TestTaskWorker_PauseRequestTimeoutReturnsDeadlineMessageWithoutReleasingTask`**：执行器忽略 `PauseRequested()` 持续阻塞，客户端用 `100ms` ctx 超时发 `POST /pause_task` -> 断言返回 `504` 且 `Reason == "pause checkpoint handoff did not complete before the request deadline"`，任务仍在运行；后续执行器完成 checkpoint 后再发 `POST /pause_task` 返回 `200`！
7. **`TestTaskWorker_PauseUnknownTaskReturnsFoundFalse`**：对不存在的 `TaskID`/`LeaseID` 发 `POST /pause_task` -> 返回 `200 {Accepted: true, Found: false}`，零状态污染。

#### C. 对抗性边缘情况（Adversarial Edge Cases）
8. **`TestTaskWorker_AbortInterruptsPausedTaskDuringReservingAndReturns409`（`-race`）**：`POST /start_task` 阻塞在 `SecretResolver` -> 并发发 `POST /pause_task`（阻塞等 `done`）并用 `require.Eventually` 确认 `w.stateMachine.Snapshot()` 中该 `Active` 条目已置 `Paused == true` 后再发 `POST /abort_task` -> 放行 `SecretResolver` 走 `CommitAborted` -> 断言 `Executor.Execute` 调用 `0` 次、`POST /pause_task` 立即醒来精确返回 **`409 Conflict`（`Reason == "pause checkpoint handoff was interrupted by abort"`）**，再次重放 `POST /pause_task` 仍返回留存 `409`！
9. **`TestTaskWorker_AbortInterruptsPausedRunningTaskReturns409`（`-race`）**：任务运行中先 `POST /pause_task`、在 checkpoint 尚未完成前发 `POST /abort_task` -> 断言 `POST /pause_task` 精确返回 `409` 且重放保持 `409`。
10. **`TestTaskWorker_IdempotentConcurrentPauseRequestsShareSinglePauseEpoch`（`-race`）**：对同一运行中任务并发发送 5 个 `POST /pause_task` -> 断言 `pauseEpoch` 仅递增一次（`= 1`）、执行器仅收到一次 `PauseRequested()`、全部 5 个 HTTP 请求均在 checkpoint 完成后返回 `200 {Accepted: true}`！
11. **`TestTaskWorker_PauseDuringSelfFenceWakesCleanlyAndClearsOldHandoffs`（`-race`）**：任务运行中发 `POST /pause_task` -> 期间触发 `selfFence` 轮转至 `p2` -> 断言旧 `POST /pause_task` 立即醒来返回 `504 "pause checkpoint handoff was not confirmed"`（绝不卡死），且在 `p2` 上重放旧 `p1` 暂停请求返回 `409 STALE_PROCESS`、`p2` 账本零残留。
12. **`TestTaskWorker_ChaosInterleavingStartPauseAbortFenceStopUnderRace`（`-race` 综合混沌）**：在 `MaxConcurrency=2` 下并行驱动 `start_task`、`pause_task`、`abort_task`、`enqueue_decision`、`selfFence` 随机交错 200ms 后调用 `Stop()` -> 先 `wg.Wait()` 再通过 `require.Eventually(t, func() bool { return w.ActiveTasks() == 0 }, ...)` 验证 `-race` 零数据竞争、零 panic、零 goroutine 泄漏、零 `w.active` 泄漏。

#### D. 安全与隔离场景（Security & Isolation）
13. **`TestTaskWorker_PauseCheckpointFailureReasonStrictlyScrubsSecrets`（安全防泄密）**：注入含敏感 secret（如 `"sk-live-super-secret-token-9999"`）的 `SecretResolver`，让 `TaskClient.Checkpoint` 返回包含该明文 secret 的错误 -> 断言 `POST /pause_task` 响应体与 `stateMachine.Snapshot()` 的 `dom.PauseHandoffs` 中**均彻底清除明文 secret**（不含任何子串泄露），与 `issue114_redaction_test.go` 安全标准一致！
14. **`TestTaskWorker_StaleProcessPauseNeverInterruptsOrLeaksNewProcessHandoff`**：`p1` 暂停并留存 `200` -> `selfFence` 轮转至 `p2` 并启动同 `LeaseID` 任务 -> 用旧 `p1` 发送 `POST /pause_task` -> 断言返回 `409 STALE_PROCESS`、`p2` 任务的 `PauseRequested()` 绝未被关闭、也不泄露任何旧 `p1` 留存结果！

---

## 5. 验收门禁清单（全部全绿方可提交本片）

1. `go test -race -count=1 ./nib/worker/...` 全绿（含既有 `issue114_redaction_test.go`、`worker_test.go`、`stage15_admission_fencing_test.go` + 新增 14 条测试，零竞态、零删文件编译错）；
2. 确认 `nib/worker/assignments.go` 与 `nib/worker/pause_handoff.go` 均已物理删除，且 `nib/worker/handlers.go` 中零锁外 `w.ProcessID()` TOCTOU 校验；
3. `go run ./cmd/hookspurity ./nib/...` 与 `go run ./cmd/nibboundary ./nib/...` 全绿；
4. `go test -count=1 ./tests/arch/...` 全绿；
5. `./scripts/verify-tla.ps1`（默认 `--check-lock`，**不加 `-Force`**）全绿；
6. `go run ./scripts/check-go-quality.go` 全绿（确认 `deadcode` 零违规、`funlen <= 80`、`gocognit <= 30`）。
