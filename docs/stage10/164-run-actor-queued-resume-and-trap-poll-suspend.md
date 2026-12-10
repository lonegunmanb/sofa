# 分片 164：`PAUSING` 期间 `ResumeRun` 排队（`ResumeQueued`）、恢复归约函数与 `trap` 轮询暂停/恢复

> **上位规范**：必须完整通读 [README.md](./README.md) Track B 章节与 [cooperative-pause-design.md](./cooperative-pause-design.md)（D11、D12、D14、D15、§4 状态图）。
> **前置依赖**：`163`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. `persistedRunState.ResumeQueued bool`、`ResumeRunResp.Queued bool`；
  2. 把 `ResumeRun` 的「纯状态变更」抽成 `applyResumeReducerLocked`（`ResumeRun` 与排队恢复共用），并在其中完成：清 `ManualPaused/ErrorMessage/ResumeQueued/PauseGraceDeadline/PausedAt`、重置节点与 after 步骤（**不重置仍在途的 `RUNNING` after 步骤**）、`trap` 轮询补轮询与 `ArmedAt` 顺延；
  3. `ResumeRun` 在 run 为 `PAUSING` 时只排队；
  4. run 到达 `PAUSED` 后，由 **Reconcile turn** 内的归约自动应用排队恢复（**绝不**在 `OnNodeEvent` / `OnAfterStepResult` 回调里同步调用 `ResumeRun`）；
  5. `PauseRun` 清除 `ResumeQueued`；
  6. `trap` 轮询 reminder 在暂停期间触发时跳过且不注销（终态/`DELETING` 仍须注销）。
- **严禁触碰的禁区**：
  - 严禁用 `defer a.maybeApplyQueuedResume(...)` 或任何方式在 `OnNodeEvent`、`OnAfterStepResult`、`ReminderCall` 回调栈内同步调 `ResumeRun` / `Reconcile` / Node RPC：Dapr 模式下 `NodeActor.ReminderCall` 持 `NodeActor` turn lock 同步调 `RunActor.OnNodeEvent`，回调里再打回同一 `NodeActor` 会死锁（见 `run_actor.go` 约 L4688–4699「Async reducers never run Node/Merge/Reconcile RPCs on this turn」约定与 `after_chain.go` 约 L883–888）；只允许 `wakeReconcileAsync`；
  - 严禁改 `hasInFlightExecution` 与三处 `PAUSING→PAUSED` 收敛点的判定条件；
  - 严禁修改 timer 型 trap（`isTrapTimerReminderName`）的行为，只处理 `probe` / `github_pr` 轮询 reminder；
  - 严禁修改 `internal/actor/{node,merge,registry}/**`（超出本分片范围；若确需修改 `contracts/actors/**` 等，按设计文档 §6.1 处理）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/actor/run/types.go` | `ResumeRunResp` 新增 `Queued bool \`json:"queued,omitempty"\`` |
| Modify | `internal/actor/run/run_actor.go` | `persistedRunState.ResumeQueued`；`ResumeRun`（约 L5426–5540）拆出 `applyResumeReducerLocked` 与 `wakeAnsweredWaitingWorkers`；`PauseRun` 清 `ResumeQueued`；`Reconcile` 循环顶部的排队恢复归约；`OnNodeEvent` 的 `shouldReconcile`（约 L4448）；`ReminderCall`（约 L379–418） |
| Modify | `internal/actor/run/after_chain.go` | 约 L857–861 / L883–888：确认暂停收敛后在 `ResumeQueued` 时唤醒 reconcile |
| Modify | `internal/actor/run/after_chain_poll.go` | 仅在需要时：新增 `isTrapPollStep` 之类的判定辅助 |
| Create | `internal/actor/run/pause_resume_queue_test.go` | 全部新增 Tier 1 单测 |

---

## 3. 核心契约与保姆级步骤

### 3.1 类型

```go
// ResumeRunResp 追加：
Queued bool `json:"queued,omitempty"` // true: the run was still PAUSING; the resume applies automatically once it is PAUSED

// persistedRunState 在 PausedAt 之后追加：
ResumeQueued bool `json:"resume_queued,omitempty"`
```

### 3.2 `applyResumeReducerLocked`（纯函数式状态变更，持锁调用，**不得发 RPC**）

签名：`func (a *RunActor) applyResumeReducerLocked(st *persistedRunState) (waitingWorkers []string)`。把现有 `ResumeRun` 里 `st.ManualPaused = false` 起到 `sort.Strings(waitingWorkers)` 之间的**状态变更**原样搬进来（旧 L5447–5467），并做下列增补：

1. 开头：`st.ManualPaused = false; st.Status = RunStatusRunning; st.ErrorMessage = ""`，并清零：`st.ResumeQueued = false`（**与 `Status = RUNNING` 在同一次保存里原子完成**，不得先落盘清标志再恢复）、`st.PauseGraceDeadline = time.Time{}`。`st.PausedAt` 在循环结束后清零（循环里要用它）。
2. after 步骤重置循环（旧 L5452–5456，把 `RUNNING`/`QUEUED_SLOT` 步骤置 `PENDING`）改为：
   - `QUEUED_SLOT` → `PENDING`（排队租约已在暂停时释放）；
   - `RUNNING` → **仅当 `!a.afterDispatchStillInFlight(step, a.opts.Clock())` 才置 `PENDING`**；仍在途的 `RUNNING` 步骤保持 `RUNNING`，等其原回调结算。否则强制暂停（`Immediate` / grace 到期，`action` 不可中止）后 Resume 会并发启动同一 `action` 的第二个实例，且第一次的迟到结果会被当成第二次的结果接受（after 结果只按 epoch + 步骤状态做 fencing，没有 attempt token）。
3. `trap` 轮询步骤（`ARMED` 且为 `probe` / `github_pr` 轮询型；判定方式照 `after_chain_poll.go` 约 L407–441 `rearmTrapPollReminderLocked` / `after_chain.go` 约 L992–1003 对轮询步骤的识别）：
   - `step.PollLastAt = time.Time{}`（resume 后立即补一次轮询）；
   - `delete(st.TrapPollReminders, canon)`（`after_chain_poll.go` 约 L429 在 `existing.Equal(want)` 时会跳过注册；零值 `PollLastAt` 对应 `due = 0`，若时钟没动则 `want == existing` 导致不重新登记）；
   - 若 `!st.PausedAt.IsZero()`：`shift := a.opts.Clock().Sub(st.PausedAt)`，`shift > 0` 时必须**同时**顺延 `ArmedAt` 与 `DeadlineAt`：
     ```go
     step.ArmedAt = step.ArmedAt.Add(shift)
     if step.DeadlineAt != nil {
         shifted := step.DeadlineAt.Add(shift)
         step.DeadlineAt = &shifted
     }
     ```
     原因：`trapPollTimeout(step)`（`after_chain_poll.go` 约 L95–101）计算 `step.DeadlineAt.Sub(step.ArmedAt)`，而 `PollExpired` 判断 `!now.Before(armedAt.Add(*timeout))`——只改 `ArmedAt` 不改 `DeadlineAt` 会代数抵消，不仅照样在 Resume 后首次 reconcile 判超时，还会算出负数 `timeout`。
4. 其余（`PAUSED|FAILED` 节点 → `PENDING`、`WAITING_HUMAN` worker 收集、动态/串行聚合刷新）原样保留。

`ResumeRun` 本体改为：加锁 → 既有拒绝检查 →（§3.3 排队分支）→ `waitingWorkers := a.applyResumeReducerLocked(&st)` → `sort.Strings(waitingWorkers)` → 保存、解锁 → `a.wakeAnsweredWaitingWorkers(ctx, st.RunID, waitingWorkers)`（把旧 L5474–5525 的 `GetNodeState` 判断「已答复的 `WAITING_HUMAN` worker 是否唤醒」整块搬成该私有方法，该方法**会发 RPC**，只能在解锁后、且只在允许 RPC 的 turn 里调用）→ 原有 `EnsureReconcileReminder` 与 `a.Reconcile(Reason:"resume")`。

### 3.3 `ResumeRun` 的排队分支

在既有「拒绝 `Deleted/Deleting/Succeeded`」之后、调用归约函数之前插入：

```go
if st.Status == RunStatusPausing {
    st.ResumeQueued = true
    if err := a.saveStateLocked(ctx, st); err != nil { a.mu.Unlock(); return nil, err }
    a.mu.Unlock()
    a.syncOperatorAndEvents(ctx, st)
    return &ResumeRunResp{RunID: st.RunID, Status: st.Status, Queued: true}, nil
}
```

（加解锁与返回字段写法以该函数既有早退分支为准；**这个分支不得清 `PauseGraceDeadline`**——超时强杀必须在 `PAUSING` 期间继续有效。）

### 3.4 自动应用排队恢复（只在 Reconcile turn 内做）

1. **`Reconcile` 循环顶部**（约 L1916 `loadStateLocked` 之后、对 `PAUSED` 的早返回 L1926/L1977 **之前**）插入：
   ```go
   if st.Status == RunStatusPaused && st.ResumeQueued {
       // 重新加锁加载最新状态并再次核对 st.Status == RunStatusPaused && st.ResumeQueued，然后：
       waitingWorkers := a.applyResumeReducerLocked(&st)
       // saveStateLocked → a.mu.Unlock()
       a.wakeAnsweredWaitingWorkers(ctx, st.RunID, waitingWorkers)
       // 若 wakeAnsweredWaitingWorkers 更新了节点状态，重新加锁 loadStateLocked 取最新 st（解锁后）再广播：
       a.syncOperatorAndEvents(ctx, st)
       if a.opts.ReminderScheduler != nil && a.ID() != "" {
           _ = a.opts.ReminderScheduler.EnsureReconcileReminder(ctx, RunActorType, a.ID(), a.opts.ReconcileReminder, a.opts.ReconcileInterval, a.opts.ReconcileInterval)
       }
       // 继续循环：下一轮从 RUNNING 状态正常规划调度
   }
   ```
   **必须补齐 `syncOperatorAndEvents` 与 `EnsureReconcileReminder`**（与 `ResumeRun` 约 L5527–5530 一致）：否则后续 L1972 重读时 `prevStatus` 已是 `RUNNING`，L2018 不会触发状态广播导致 `/api/v1/runs` 永久停在 `PAUSED`；且若瞬态窗口内 `ReminderCall` 注销了 reconcile reminder，恢复后也会永久丢失周期性 reminder。
2. **paused 分支末尾统一兜底 `a.reconcileWake`**（约 L2594 `return res, nil` **之前**，而不是只放在 L2589 的 `!hasInFlightExecution` 块内部）：
   ```go
   if st.Status == RunStatusPaused && st.ResumeQueued {
       a.reconcileWake = true
   }
   ```
   这样无论是本分片 L2589 的自然收敛，还是 `165` 在其后追加的 `pausingTickActionsLocked` 强制超时收敛，只要把状态置为 `PAUSED` 且 `ResumeQueued` 为真，都会在 L2406 触发下一轮循环并由顶部归约完成恢复。
3. **节点事件收敛点**（`OnNodeEvent` 的 `case node.StatusPaused`，约 L4443–4448）：现有 `shouldReconcile = !st.ManualPaused` 不会唤醒已暂停的 run。改为 `shouldReconcile = !st.ManualPaused || (st.Status == RunStatusPaused && st.ResumeQueued)`。异步模式下它只会 `wakeReconcileAsync`（既有约定，不要改成同步 Reconcile）。此外，约 L4672 的 `if statusChanged { a.syncOperatorAndEvents(ctx, st) }` 改为 `if statusChanged && !(st.Status == RunStatusPaused && st.ResumeQueued)`，避免对外先闪断广播一次过渡态 `PAUSED`，统一由紧随其后的 `Reconcile` 归约直接广播 `RUNNING`。
4. **after 链收敛点**（`after_chain.go` 约 L857–861，最后一个在途步骤结算使 run 进入 `PAUSED`）：确认其后的唤醒（约 L883–888 `wakeReconcileAsync(ctx,"after_step")` 或同步尾部 Reconcile）在 `ResumeQueued` 为真时**一定会触发**；若该唤醒有「`ManualPaused` 时不触发」的条件分支，补上 `|| st.ResumeQueued`。同理，约 L876 的 `if statusChanged { a.syncOperatorAndEvents(ctx, st) }` 在 `st.Status == RunStatusPaused && st.ResumeQueued` 时跳过过渡态 `PAUSED` 广播。
5. **`PauseRun` 第 13 步收敛点并发兜底**：`163` §3.2 第 13 步在解锁调完 `PauseNode` 后重新加锁收敛 `cur.Status = RunStatusPaused` 时，若解锁窗口内并发进来了 `cur.ResumeQueued == true`，同样跳过 `PAUSED` 广播并补一次 `wakeReconcileAsync`（同步模式则调 `Reconcile`）。
6. 另外 `ReminderCall` 在 run 已 `PAUSED` 时会注销 reconcile reminder（约 L408），这没问题：排队恢复靠上面 3、4、5 的唤醒，且第 1 点恢复后会重新 `EnsureReconcileReminder`。

### 3.5 `PauseRun` 清除排队恢复

在 `163` §3.2 第 4 步 `st.ManualPaused = true` 之后追加 `st.ResumeQueued = false`（用户重新点了暂停，取消之前排队的恢复）。

### 3.6 `trap` 轮询 reminder 的暂停跳过（`ReminderCall` 约 L379–418）

现有结构：L408 `if isTerminalRunStatus(st.Status) || st.Status == RunStatusPaused || st.Status == RunStatusDeleting { a.unregisterReminder(...); return }`，L412 之后才处理轮询。改为**两步，顺序固定**：

```go
// 1) 终态 / 删除态一律注销（ManualPaused 在这些状态下可能仍为 true，绝不能让它挡住注销）；
//    PAUSED 时只注销非轮询 reminder（reconcile reminder 等），保持旧行为。
if isTerminalRunStatus(st.Status) || st.Status == RunStatusDeleting || (st.Status == RunStatusPaused && !pollReminder) {
    a.unregisterReminder(ctx, reminderName, pollReminder)
    return
}
// 2) 轮询 reminder 在暂停期间触发：跳过，不注销（resume 后补轮询）。
if pollReminder && (st.ManualPaused || st.Status == RunStatusPausing || st.Status == RunStatusPaused) {
    return
}
```

（变量名 `pollReminder`、`st`、`unregisterReminder` 以该方法实际为准；`isTrapPollReminderName`/`isTrapTimerReminderName` 等判定函数先 `Select-String` 找现成的，没有就按 `prepareTrapPollReminder`（约 L476–498）识别轮询 reminder 名字的方式写一个。timer 型 trap reminder 行为不变。）

### 3.7 TDD 测试清单（`internal/actor/run/pause_resume_queue_test.go`）

| 测试名 | 断言 |
| :--- | :--- |
| `TestResumeRun_DuringPausingIsQueued` | RUNNING worker → `PauseRun{}` → `PAUSING`；`ResumeRun` → `Queued==true`、`Status==PAUSING`；无新派发；持久化状态 `ResumeQueued==true`；**`PauseGraceDeadline` 未被清除**（先用 `GraceSeconds:30` 暂停） |
| `TestResumeRun_QueuedResumeAppliesInReconcileAfterNodeHandIn` | 接上例：向 run 投递该节点 `node.StatusPaused` 事件（同步模式）→ 随后（事件处理内的 reconcile 或显式 `Reconcile`）run 为 `RUNNING`、`ResumeQueued==false`、`PauseGraceDeadline` 与 `PausedAt` 为零值、节点重置为 `PENDING` 并被重新调度；`syncOperatorAndEvents` 收到 `RUNNING`（且期间从未出现 `PAUSED` 对外事件）；`EnsureReconcileReminder` 被调用 |
| `TestResumeRun_QueuedResumeNotAppliedInsideNodeEventCallback`（异步模式，`RelayPublisher`/`ClientProvider` 非空的 harness） | `OnNodeEvent(PAUSED)` 返回时 fake `NodeController` **零** `StartOrResume`/`PauseNode` 调用，且 fake wake 记录到一次 `wakeReconcileAsync`；随后显式 `Reconcile` 才完成恢复并出现 `StartOrResume` |
| `TestResumeRun_QueuedResumeAppliesViaReconcileSettle` | 在途 worker 以 `SUCCEEDED` 结束使 reconcile paused 分支收敛 → 同一次 `Reconcile` 内再循环并恢复 |
| `TestResumeRun_QueuedResumeAppliesViaAfterChainSettle` | 最后一个 `after` action 步骤结算（`after_chain.go` 收敛点）→ 触发唤醒，恢复发生在随后的 Reconcile |
| `TestPauseRun_ClearsQueuedResume` | `PAUSING` 中先 `ResumeRun` 排队，再 `PauseRun{}` → `ResumeQueued==false`；节点 `PAUSED` 后 run 为 `PAUSED`（不自动恢复） |
| `TestResumeRun_WhenPausedStillResumesImmediately` | `PAUSED` 时 `ResumeRun` → `Queued==false`、`RUNNING` |
| `TestResumeRun_ClearsDeadlineAndPausedAt` | `GraceSeconds:30` 暂停 → 节点交卷 → `PAUSED` → `ResumeRun` → `PauseGraceDeadline`/`PausedAt` 为零；再 `PauseRun{}`（无 grace）后推进 `Clock` 一小时再 `Reconcile` → **没有** `Force==true` 的 `PauseNode`（回归：过期截止时间不得误杀下一轮暂停） |
| `TestResumeRun_DoesNotRestartInFlightAfterAction` | 有 `RUNNING` 且 `DispatchInFlight==true` 的 after action 步骤，`PauseRun{Immediate:true}` 后 `ResumeRun` → 该步骤仍为 `RUNNING`，fake after 派发器**没有**第二次派发；该步骤的回调到达后正常结算 |
| `TestResumeRun_QueuedSlotAfterStepIsResetToPending` | `QUEUED_SLOT` 的 after 步骤在 Resume 后为 `PENDING`（回归） |
| `TestTrapPoll_ReminderSkippedWhilePausedAndNotUnregistered` | `ARMED` 轮询 trap 的 reminder 在 run `PAUSING`、`PAUSED`、`ManualPaused` 三种情况下触发：不产生轮询调用，fake `ReminderScheduler` 无 `Unregister` 记录 |
| `TestTrapPoll_ReminderUnregisteredWhenRunTerminalOrDeleting` | run 为 `SUCCEEDED`/`FAILED`/`DELETING` 且 `ManualPaused==true` 时轮询 reminder 触发 → 被注销（回归：暂停跳过不得挡住注销） |
| `TestTrapPoll_ReconcileReminderStillUnregisteredWhenPaused` | `PAUSED` 时 reconcile reminder 仍被注销（旧行为不变） |
| `TestTrapPoll_ResumePollsImmediately` | `Clock` 冻结时：暂停前已登记过 reminder（`TrapPollReminders[canon]` 非空），`ResumeRun` 后该标记被删除并重新登记，登记的到期时间 ≤ 当前时钟 |
| `TestTrapPoll_PausedDurationNotCountedTowardsTimeout` | trap `timeout=10m`，`ArmedAt=t0`、`DeadlineAt=t0+10m`；`t0+5m` 暂停、`t0+30m` Resume → Resume 后第一次 `Reconcile` 不判 `FAILED(timeout)`；`ArmedAt` 与 `DeadlineAt` 均被顺延 25 分钟（`ArmedAt=t0+25m`、`DeadlineAt=t0+35m`） |

### 3.8 验证与提交

```powershell
gofmt -w internal/actor/run
go vet ./...
go test ./internal/actor/run/... -count=1
go test ./... -count=1
git diff --name-only HEAD | Select-String -Pattern 'contracts/actors|internal/actor/gen/(merge|registry)|verification/tla|wontonsched'
```

最后一条默认预期无输出；若有输出，按 [设计文档 §6.1](./cooperative-pause-design.md) 评估处理（允许修改，但须重跑 TLC 并单独成片）。全绿后原子 `git commit` & `git push`，再进入 `165`。
