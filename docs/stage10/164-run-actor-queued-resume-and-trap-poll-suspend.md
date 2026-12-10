# 分片 164：`PAUSING` 期间 `ResumeRun` 排队（`ResumeQueued`）与 `trap` 轮询暂停/恢复补轮询

> **上位规范**：必须完整通读 [README.md](./README.md) Track B 章节与 [cooperative-pause-design.md](./cooperative-pause-design.md)（D11、D12、§4 状态图）。
> **前置依赖**：`163`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. `persistedRunState.ResumeQueued bool`、`ResumeRunResp.Queued bool`；
  2. `ResumeRun` 在 run 为 `PAUSING` 时只排队，不立即恢复；
  3. run 到达 `PAUSED` 的瞬间自动执行排队的恢复（复用 `ResumeRun` 本体，不复制其逻辑）；
  4. `PauseRun` 清除 `ResumeQueued`；
  5. `trap` 轮询 reminder 在暂停期间触发时跳过且**不注销**，resume 后立即补一次轮询。
- **严禁触碰的禁区**：
  - 严禁在 `ResumeRun` 之外复制其节点重置逻辑；
  - 严禁改 `hasInFlightExecution` 与三处 `PAUSING→PAUSED` 收敛点的判定条件；
  - 严禁修改 timer 型 trap（`isTrapTimerReminderName`）的行为，只处理 `probe` / `github_pr` 轮询 reminder；
  - 严禁修改 `internal/actor/{node,merge,registry}/**`（超出本分片范围；若确需修改 `contracts/actors/**` 等，按设计文档 §6.1 处理）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/actor/run/types.go` | `ResumeRunResp`（约 L756 附近，紧邻 `ResumeRunReq`）新增 `Queued bool \`json:"queued,omitempty"\`` |
| Modify | `internal/actor/run/run_actor.go` | `persistedRunState.ResumeQueued`；`ResumeRun`（约 L5426）；`PauseRun`；新增 `maybeApplyQueuedResume`；`ReminderCall`（约 L379–418）；包含三处收敛点的公开方法加 `defer` |
| Modify | `internal/actor/run/after_chain_poll.go` | 如需要：resume 时把 ARMED 轮询步骤的 `PollLastAt` 置零（§3.4） |
| Create | `internal/actor/run/pause_resume_queue_test.go` | 全部新增 Tier 1 单测 |

---

## 3. 核心契约与保姆级步骤

### 3.1 类型

```go
// ResumeRunResp 追加：
Queued bool `json:"queued,omitempty"` // true: the run was still PAUSING, resume was queued and applies once it is PAUSED

// persistedRunState 在 PauseGraceDeadline 之后追加：
ResumeQueued bool `json:"resume_queued,omitempty"`
```

### 3.2 `ResumeRun` 的排队分支

在既有「拒绝 `Deleted/Deleting/Succeeded`」判断之后、`st.ManualPaused = false` 之前插入：

```go
if st.Status == RunStatusPausing {
    st.ResumeQueued = true
    if err := a.saveStateLocked(ctx, st); err != nil { a.mu.Unlock(); return nil, err }
    a.mu.Unlock()
    a.syncOperatorAndEvents(ctx, st)
    return &ResumeRunResp{RunID: st.RunID, Status: st.Status, Queued: true}, nil
}
```

（加解锁与返回字段写法以该函数既有早退分支为准。）`ResumeRunResp` 现有字段名以 `types.go` 为准（`RunID`、`Status`、`ErrorCode`、`ErrorMessage`）。

### 3.3 自动执行排队恢复：`maybeApplyQueuedResume`

不要在三处收敛点里内联恢复逻辑（它们都持有 `a.mu` 且会触发 RPC）。统一用「**方法返回后补偿**」：

```go
// maybeApplyQueuedResume turns a queued resume into a real one once the run settled into PAUSED.
// It must be called without a.mu held.
func (a *RunActor) maybeApplyQueuedResume(ctx context.Context) {
    a.mu.Lock()
    st, exists, err := a.loadStateLocked(ctx)
    if err != nil || !exists || !st.ResumeQueued || st.Status != RunStatusPaused {
        a.mu.Unlock()
        return
    }
    st.ResumeQueued = false
    if err := a.saveStateLocked(ctx, st); err != nil {
        a.mu.Unlock()
        return
    }
    a.mu.Unlock()
    _, _ = a.ResumeRun(ctx, &ResumeRunReq{})
}
```

接线：执行 `Select-String -Path internal/actor/run/run_actor.go,internal/actor/run/after_chain.go -Pattern 'RunStatusPaused'`，找出三处 `PAUSING→PAUSED` 收敛点所在的**公开方法**：
- reconcile paused 分支（约 L2559–2595）所在的 `Reconcile`；
- 节点事件 `case node.StatusPaused`（约 L4443–4448）所在的 `OnNodeEvent`（以真实方法名为准）；
- `after_chain.go` 约 L857–861 所在的 `OnAfterStepResult`（以真实方法名为准）。

在这三个方法**函数体第一行**加：`defer a.maybeApplyQueuedResume(ctx)`。因为这些方法内部以 `a.mu.Lock()` + 显式 `Unlock()`（或 `defer Unlock`，注册在我们的 defer 之后，LIFO 先执行）收尾，`maybeApplyQueuedResume` 总在锁释放后运行；**实现者必须读这三个方法确认**这一点，若某方法用 `defer a.mu.Unlock()` 且注册**早于**我们的 defer，则把我们的 defer 提前到它之前。另外：`ReminderCall` 里收敛后也会调 `Reconcile`，无需单独加。

### 3.4 `PauseRun` 清除排队恢复

在 `163` §3.2 第 4 步 `st.ManualPaused = true` 之后追加 `st.ResumeQueued = false`（用户重新点了暂停，取消之前排队的恢复）。

### 3.5 `trap` 轮询暂停与恢复补轮询

1. 先执行 `Select-String -Path internal/actor/run/*.go -Pattern 'func isTrap.*ReminderName|isTrapTimerReminderName|trapPollReminder'` 找到判断「这是 trap 轮询 reminder」的现成函数（调研报告确认存在 `isTrapTimerReminderName`，轮询 reminder 的识别函数以代码为准；**找不到就按 `prepareTrapPollReminder`（约 L476–498）里识别轮询 reminder 名字的方式写一个 `isTrapPollReminderName`**）。
2. `ReminderCall`（约 L379–418）：在「`PAUSED` 时注销 reminder」逻辑（约 L408）**之前**插入：
   ```go
   if isTrapPollReminder && (st.ManualPaused || st.Status == RunStatusPausing || st.Status == RunStatusPaused) {
       return // suspended while the run is paused; keep the reminder registered
   }
   ```
   （`st` 为该方法已加载的运行状态变量名，以实际为准；该方法已有的返回约定——例如是否需要先 `a.mu.Unlock()`——必须照抄相邻分支。）并确认约 L408 的注销逻辑对**轮询 reminder 已不再生效**（上面提前返回即可保证），对 reconcile reminder 与 timer trap reminder **保持原行为**。
3. 恢复补轮询：在 `ResumeRun` 现有对 `rec.AfterSteps` 的循环里（约 L5452–5456，把 `RUNNING/QUEUED_SLOT` 步骤置 `PENDING` 的地方），对处于 `ARMED` 且为 `probe` / `github_pr` 轮询型的步骤把 `step.PollLastAt = time.Time{}`（具体字段名以 `rearmTrapPollReminderLocked`，`after_chain_poll.go` 约 L407–441 读取的为准）。`ResumeRun` 末尾已调 `a.Reconcile(Reason:"resume")`，其会经 `after_chain.go` 约 L1002 的 `rearmTrapPollReminderLocked` 重新登记 reminder；由于 `PollLastAt` 为零值，到期时间应 ≤ 当前时钟，即立刻轮询。

### 3.6 TDD 测试清单（`internal/actor/run/pause_resume_queue_test.go`）

| 测试名 | 断言 |
| :--- | :--- |
| `TestResumeRun_DuringPausingIsQueued` | RUNNING worker → `PauseRun{}` → `PAUSING`；`ResumeRun` → 响应 `Queued==true`、`Status==PAUSING`；节点与 run 状态均无变化（无新派发）；`GetRun`/状态投影里 `ResumeQueued` 为真（直接读持久化状态） |
| `TestResumeRun_QueuedResumeAppliesWhenRunSettlesPaused` | 接上例：向 run 投递该节点 `node.StatusPaused` 事件 → 事件处理返回后 run 为 `RUNNING`（不是 `PAUSED`）、`ResumeQueued==false`、该节点重置为 `PENDING` 并被重新调度（fake `NodeController.StartOrResume`/等价调用被记录） |
| `TestResumeRun_QueuedResumeAppliesViaReconcileSettle` | 在途 worker 以 `SUCCEEDED` 结束使 reconcile paused 分支收敛 → 同样自动恢复 |
| `TestResumeRun_QueuedResumeAppliesViaAfterChainSettle` | 最后一个 `after` action 步骤结算（`after_chain.go` 收敛点）→ 自动恢复 |
| `TestPauseRun_ClearsQueuedResume` | `PAUSING` 中先 `ResumeRun` 排队，再 `PauseRun{}` → `ResumeQueued==false`；节点 `PAUSED` 后 run 为 `PAUSED`（不自动恢复） |
| `TestResumeRun_WhenPausedStillResumesImmediately` | `PAUSED` 时 `ResumeRun` → `Queued==false`、`RUNNING`（回归） |
| `TestTrapPoll_ReminderSkippedWhilePausedAndNotUnregistered` | ARMED 轮询 trap 的 reminder 在 run `PAUSING`、`PAUSED`、`ManualPaused` 三种情况下触发：不产生轮询调用，fake `ReminderScheduler` 无 `Unregister` 记录 |
| `TestTrapPoll_ReconcileReminderStillUnregisteredWhenPaused` | `PAUSED` 时 reconcile reminder 仍被注销（旧行为不变） |
| `TestTrapPoll_ResumePollsImmediately` | 暂停期间推进 `Clock`；`ResumeRun` 后轮询 reminder 的到期时间 ≤ 当前时钟（用 fake `ReminderScheduler` 记录的 `due`） |

### 3.7 验证与提交

```powershell
gofmt -w internal/actor/run
go vet ./...
go test ./internal/actor/run/... -count=1
go test ./... -count=1
git diff --name-only HEAD | Select-String -Pattern 'contracts/actors|internal/actor/gen/(merge|registry)|verification/tla|wontonsched'
```

最后一条默认预期无输出；若有输出，按 [设计文档 §6.1](./cooperative-pause-design.md) 评估处理（允许修改，但须重跑 TLC 并单独成片）。全绿后原子 `git commit` & `git push`，再进入 `165`。
