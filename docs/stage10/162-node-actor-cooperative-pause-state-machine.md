# 分片 162：`NodeActor` 协作式暂停状态机（`PausePending`、`Force`、`StatusPaused` 回报）

> **上位规范**：必须完整通读 [README.md](./README.md) Track B 章节与 [cooperative-pause-design.md](./cooperative-pause-design.md)（D6、D7、D8、§5 时序）。
> **前置依赖**：`161`（`WorkerDispatcher.PauseNode`、`runner.StatusPaused`、`daemon.PauseNodeRequest` 已存在）。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**（全部在 `internal/actor/node`，外加 `run_actor.go` 两处最小编译适配）：
  1. `PauseNodeReq` 删除 `Mode`，新增 `Force bool`；`PauseNodeResp` 新增 `PausePending bool`；
  2. `persistedNodeState` 新增 `PausePending bool`；
  3. 重写 `NodeActor.PauseNode`：`Force=true` 沿用旧 `immediate` 实现；`Force=false` 为新的协作式语义；
  4. `ReportNodeOutcome` 新增 `case runner.StatusPaused`；其余结果分支清除 `PausePending`；
  5. `OnWorkerDead`、`StartOrResume`、`ResetForRerun`、`AdvanceForRework` 清理或处理 `PausePending`。
- **严禁触碰的禁区**：
  - 严禁在 `NodeActor` 新增任何 reminder（设计 D9：重发由 `RunActor` reconcile 驱动）；
  - 严禁让 RUNNING 节点在 `PausePending` 阶段设置 `ManualPaused`（设计 D7）；
  - 严禁修改 `SlotManager` 的调用方式（仍只用 `releaseSlotClaim`）；
  - 除 §2 列出的两处编译适配外，严禁修改 `internal/actor/run/**` 生产代码（`163` 才重写 `PauseRun`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/actor/node/types.go` | `PauseNodeReq`（约 L559–563）与 `PauseNodeResp`（约 L566–573） |
| Modify | `internal/actor/node/actor.go` | `persistedNodeState`（约 L49–92）及其 `clone()`；`PauseNode`（约 L818–945）；`ReportNodeOutcome`（约 L1314–1465）；`OnWorkerDead`（约 L757–780）；`StartOrResume`（约 L620–692）；`ResetForRerun`（约 L1241 附近）；`AdvanceForRework`（约 L1028 附近） |
| Modify | `internal/actor/run/run_actor.go` | **仅** L5377 与 L6102 两处 `PauseNodeReq` 字面量（见 §3.6） |
| Modify | 既有测试 | `node_test.go`（L708、L1221、L2167、L2236、L4908）、`branch_local_fence_test.go`（L317）、`run/real_node_wakeup_test.go`（约 L325、L486）里所有 `Mode:` 字面量；**`run/run_test.go` 的 `fakeNodeController.PauseNode`（约 L267–286，直接读取 `req.Mode`：L272 `if req.Mode == "immediate"`、L284 `AbortedWorker: req.Mode == "immediate"`）**——改为读取 `req.Force`；非强制并 `rec.status == node.StatusRunning` 时返回 `Paused:false, PausePending:true`、状态保持 `RUNNING`，`QUEUED_SLOT`/`PENDING` 仍转 `PAUSED`。不改这个替身则 `go vet ./...` 编译失败 |
| Create | `internal/actor/node/pause_cooperative_test.go` | 全部新增 Tier 1 单测 |

---

## 3. 核心契约与保姆级步骤

### 3.1 类型（逐字）

```go
// PauseNodeReq asks the node to pause. Force aborts a running worker immediately (epoch bump,
// lease release); without Force a RUNNING node is asked to hand in its work cooperatively.
type PauseNodeReq struct {
    Reason string `json:"reason,omitempty"`
    Force  bool   `json:"force,omitempty"`
}
```

`PauseNodeResp` 保留全部既有字段，并追加：

```go
PausePending bool `json:"pause_pending,omitempty"`
```

`persistedNodeState` 在 `ManualPaused` 之后追加 `PausePending bool \`json:"pause_pending,omitempty"\``，并确认 `clone()` 会拷贝它（它是 bool，值拷贝即可，但要核对 `clone()` 是否逐字段手写；手写则必须加）。

### 3.2 `PauseNode` 新语义（按状态逐条实现）

函数开头不再解析 `Mode`。持锁加载状态后，按下列**优先级顺序**判断：

1. **终态**（`isTerminalStatus`）：与旧实现完全相同（置 `ManualPaused = true`、保存、返回 `Paused:true`）。
2. **`req.Force == true`**：**原样保留**旧 `immediate` 分支（旧 L867–898）的全部行为，并额外 `state.PausePending = false`。`Reason` 非空时写入 `LastError`。
3. **`req.Force == false`**：
   - `QUEUED_SLOT` / `PENDING`：与旧 `planned` 分支一致（`stopReminder`、取消待定 claim `releaseKey`、`Status = StatusPaused`），并置 `ManualPaused = true`；不发事件（与旧 planned 一致）。
   - `RUNNING`：**不**置 `ManualPaused`；置 `PausePending = true`；`Status` 保持 `RUNNING`；保存后若 `WorkerAppID != ""`，在解锁后调用 `dispatcher.PauseNode(ctx, appID, daemon.PauseNodeRequest{RunID, NodeAddr, Epoch: state.CurrentEpoch})`（错误忽略，与 `AbortNode` 的 best-effort 一致；`Epoch` 必须是**加锁时读到的** `CurrentEpoch` 副本）。重复调用幂等：每次都重发 RPC。响应 `Paused:false, PausePending:true, Status:StatusRunning`。
   - 其余状态（`WAITING_HUMAN`、`FAILED`、`ARMED`、`PAUSED` 等）：仅置 `ManualPaused = true`（与旧行为一致，防止其被自动唤醒），不改状态，响应 `Paused:true`。
4. 解锁后的副作用顺序保持旧实现：`UnregisterSlotRetryReminder`（若 `stopReminder`）→ `AbortNode`（若 `needAbort`）→ `releaseSlotClaim` → `deliverPendingNodeEvents`（若 `notifyEvent != nil`）→ **新增** `dispatcher.PauseNode`（若需要）。把「是否需要发 `PauseNode`」「`appID`」「请求体」作为局部变量在锁内确定。

### 3.3 `ReportNodeOutcome` 改动

1. **在 `switch` 之前、`Aborted` 早退分支之后**新增一个提前返回守卫：当 `req.Outcome.Status == runner.StatusPaused && state.Status != StatusRunning` 时，保存状态、释放租约（与 `Aborted` 早退分支的释放写法一致），返回 `&ReportNodeOutcomeResp{Accepted: false, ...}`（其余字段取该函数现有“陈旧/忽略”返回体的写法），**不改状态、不发事件**。这样迟到的交卷报告绝不会落入 `default`（`default` 会把节点判为 `FAILED`）。
   然后在 `switch req.Outcome.Status`（约 L1385）新增（此时已确保 `state.Status == StatusRunning`）：
   ```go
   case runner.StatusPaused:
       state.Status = StatusPaused
       state.ManualPaused = true
       state.PausePending = false
       state.LastError = ""
   ```
   switch 之后的公共逻辑（构造 `NodeEventNotification`、`upsertPendingEventAck`、清租约并释放槽位）原样执行，产生 `PAUSED` 事件。必须用测试 `TestReportNodeOutcome_PausedWhenNotRunningIsIgnored` 固定该行为。
2. 其余所有分支（`StatusSucceeded`、`StatusWaitingHuman`、`StatusFallbackTriggered`、`default`）在各自赋值处追加 `state.PausePending = false`。
3. `Aborted` 早退分支（约 L1362–1380）**不动**（强制终止路径已 `CurrentEpoch++`，节点早已 `PAUSED`）。

### 3.4 其他方法

| 方法 | 改动 |
| :--- | :--- |
| `OnWorkerDead`（约 L757） | 守卫条件保持 `Status != Running \|\| ManualPaused \|\| !matchesLease` 时返回 `Handled:false`。在守卫之后、重排队逻辑之前新增：若 `state.PausePending` 则**不重排队**，改为：`CurrentEpoch++`、`clearLeaseLocked`、`Status = StatusPaused`、`ManualPaused = true`、`PausePending = false`、构造 `NodeEventNotification{…Status: StatusPaused…}` 并 `upsertPendingEventAck`，释放租约（`releaseSlotClaim`），返回 `Handled:true`。 |
| `StartOrResume`（约 L620–692） | 在 resume 路径把 `ManualPaused = false` 的同一处追加 `state.PausePending = false`。 |
| `ResetForRerun`、`AdvanceForRework` | 在它们清 `ManualPaused` 的同一处追加 `state.PausePending = false`。 |
| `SubmitDecision`（约 L1736）、`prepareHumanWakeLocked`（约 L2507） | 这两处也会置 `ManualPaused = false`，同样追加 `state.PausePending = false`。仓库里一共有 8 处 `ManualPaused = false`（L670、L770、L1028、L1241、L1388、L1414、L1736、L2507），**逐处核对**，不得遗漏。 |

### 3.4b 派发竞态守卫（`PausePending` 不得被 `QUEUED_SLOT` 回退吞掉）

背景（已核实）：`dispatchCurrentEpoch`（约 L2774–2940）在约 L2901–2917 落盘 `RUNNING`，约 L2922 解锁后才调 `dispatcher.StartNode`（约 L2931）。此窗口内若收到非强制 `PauseNode`，节点只置 `PausePending = true`（`ManualPaused` 仍为 `false`），此时 daemon 还没有任务，`pause_node` 返回 `Accepted:false`；若随后 `StartNode` 失败（约 L2932–2939），节点会经 `enterQueuedSlot`（约 L2959–2976）回到 `QUEUED_SLOT`，而 `enterQueuedSlot` 只检查 `ManualPaused`、不检查 `PausePending`，于是节点带着已丢失的暂停意图继续抢槽、重新拉起容器。

必须修改：

1. 新增私有函数 `a.pauseNodeFromPendingLocked(state *persistedNodeState) NodeEventNotification`（持锁调用）：`state.Status = StatusPaused`、`state.ManualPaused = true`、`state.PausePending = false`、`clearLeaseLocked(state)`、构造 `NodeEventNotification{RunID, NodeAddr, Epoch: state.CurrentEpoch, Status: StatusPaused, ErrorMessage: state.LastError, OccurredAt: a.clock()}` 并 `upsertPendingEventAck(state, ev)`、返回该事件。不要自增 epoch。
2. `enterQueuedSlot` 约 L2976 的守卫条件 `state.CurrentEpoch != expectedEpoch || state.ManualPaused || isTerminalStatus(state.Status) || state.Status == StatusPaused` 之前，先判断 `state.CurrentEpoch == expectedEpoch && state.PausePending && !isTerminalStatus(state.Status)`：若成立，调用 `pauseNodeFromPendingLocked`、保存、解锁后释放 claim（沿用该守卫既有的释放写法）、`deliverPendingNodeEvents`、返回 `Accepted:false` 响应（字段取既有守卫返回体的写法）。
3. `dispatchCurrentEpoch` 的重新加锁点（约 L2890，`ManualPaused` 守卫处）与入口守卫（约 L2781）同理：`PausePending` 为真且 epoch 匹配时，同样转 `PAUSED`、释放已拿到的 claim 并上报事件。
4. 该转换发生时节点还没有成功启动任何 daemon 任务，所以**不需要**也**不得**调用 `AbortNode`。

### 3.3b 仲裁指令（Track A）清理

`ReportNodeOutcome` 约 L1435–1439 的清理条件 `state.Status == StatusWaitingHuman || state.Status == StatusFailed || isTerminalStatus(state.Status)` 追加 `|| state.Status == StatusPaused`，使交卷暂停与 `WAITING_HUMAN` 暂停一致地清空 `PendingArbitrationDirective`（runner 在消费指令时已先持久化 `ArbitrationExecuted` / `PendingFreshQC`，见 `worker_runner.go` 约 L495–499）。否则 Resume 会重放陈旧指令：`qcRound` 被倒拨回 `TriggerRound`、重复触发 `SupersedeAllOpenIssues` 抹掉暂停前新开的问题。`PauseNode{Force:true}` 路径**不清**该指令（与 `OnWorkerDead` 一致）。已知限制见设计文档 §7。

### 3.5 `GetNodeState` 投影

`GetNodeStateResp`（约 types.go L667 附近有 `ManualPaused`）**不新增字段**（本分片不暴露 `PausePending` 给 API）。

### 3.6 `run_actor.go` 最小编译适配（仅这两行，保持旧行为）

- 约 L5377：`&node.PauseNodeReq{Mode: mode, Reason: req.Reason}` → `&node.PauseNodeReq{Force: mode == "immediate", Reason: req.Reason}`
- 约 L6102（`DeleteRun`）：`Mode:"immediate", Reason:"delete_run"` → `Force: true, Reason: "delete_run"`

> 这样 `RunActor` 在 `163` 之前行为不变：旧 `planned` 暂停下 RUNNING 节点会被置 `PausePending`（而不是原样放行）——这是**已接受的过渡行为**，`PauseRunReq` 的 `planned` 测试 `TestRunActor_PausePlannedImmediateResumeAndDeferredDeleteCleanup` 等需在本分片内按「RUNNING 节点现在收到协作式暂停请求，但测试替身的 worker 永远不会交卷」调整；若某些 run 包测试因此无法稳定通过，**在测试里把 `PauseRunReq{Mode:"planned"}` 保持不变，但把对节点状态的断言改为 `PausePending` 语义**，并在提交说明中列出被调整的测试；`163` 会重写这些测试。

### 3.7 TDD 测试清单（`internal/actor/node/pause_cooperative_test.go`，`package node_test`，复用 `newTestRig`、`baseStartReq`、`fakeWorkerDispatcher`、`fakeSlotManager`、`fakeRunNotifier`）

先让文件**编译失败/断言失败**（Red），再实现（Green）。

| 测试名 | 断言 |
| :--- | :--- |
| `TestPauseNode_RunningSetsPausePendingAndSendsRequest` | 启动节点到 RUNNING；`PauseNode(&PauseNodeReq{Reason:"x"})` → 响应 `Status==StatusRunning`、`PausePending==true`、`Paused==false`；`rig.workers.pauseCalls` 恰 1 条且 `Epoch`=当前 epoch、`appID` 为该节点 `WorkerAppID`；`rig.workers.abortCalls` 为空；`GetNodeState().ManualPaused == false` |
| `TestPauseNode_RunningIsIdempotentAndResends` | 连续调用两次 → `pauseCalls` 长度 2，状态仍 RUNNING |
| `TestPauseNode_RunningStillAllowsCheckpointAndBlobURL` | `PausePending` 期间 `MintScopedBlobURL`（参照 `presignDispatchReq` 用法）不返回 stale-epoch（证明没设 `ManualPaused`） |
| `TestPauseNode_ForceKeepsImmediateBehavior` | `Force:true`：`AbortedWorker==true`、epoch+1、状态 `PAUSED`、`abortCalls` 1 条、`slots.releaseCalls` 含该租约、`runNotify.events` 末条为 `PAUSED` |
| `TestPauseNode_QueuedSlotGoesPausedAndCancelsClaim` | 无 worker 可用使节点停在 `QUEUED_SLOT`；非 Force 暂停 → `PAUSED`，待定 claim 被取消（`releaseCalls` 含其 `LeaseKey`），`ManualPaused==true` |
| `TestPauseNode_WaitingHumanOnlySetsManualPaused` | `WAITING_HUMAN` 节点非 Force 暂停 → 状态不变、`ManualPaused==true` |
| `TestReportNodeOutcome_PausedHandsInAndReleasesLease` | RUNNING + `PausePending` 后 `ReportNodeOutcome{Epoch,LeaseID,Outcome:{Status: runner.StatusPaused}}` → `Accepted`、状态 `PAUSED`、`ManualPaused==true`、`PausePending` 已清、`releaseCalls` 含该租约、`runNotify.events` 末条 `Status==StatusPaused` 且 `Epoch` 未变 |
| `TestReportNodeOutcome_PausedWhenNotRunningIsIgnored` | 节点已被 Force 暂停（epoch 已变）后，迟到的 `StatusPaused` 报告（旧 epoch）→ `StaleEpoch`；节点已 `WAITING_HUMAN`（同 epoch）收到 `StatusPaused` → 状态不变、不新增事件 |
| `TestReportNodeOutcome_SucceededClearsPausePending` | `PausePending` 期间收到 `StatusSucceeded` → `SUCCEEDED`，`PausePending==false` |
| `TestReportNodeOutcome_WaitingHumanClearsPausePending` | 同上，`WAITING_HUMAN` 且 `ManualPaused` 仍为 `false`（交由 `RunActor` 的 `RunPaused` 控制，行为同旧版） |
| `TestOnWorkerDead_PausePendingBecomesPausedNotRequeued` | `PausePending` 时 `OnWorkerDead` 命中租约 → 响应 `Handled:true`；节点 `PAUSED`、epoch+1、**没有**新的 `startCalls`；事件为 `PAUSED` |
| `TestStartOrResume_ClearsPausePending` | 构造 `PausePending` 后 `StartOrResume{ForceResume:true}` → `PausePending==false` |
| `TestPausePending_StartNodeFailureDoesNotFallBackToQueuedSlot` | 派发到 `RUNNING` 且 `fakeWorkerDispatcher.StartNode` 返回失败，同时在 `StartNode` 返回前注入一次非强制 `PauseNode`（用 `slowWorkerDispatcher` 一类的阻塞替身控制时序）→ 节点最终 `PAUSED`（不是 `QUEUED_SLOT`）、`ManualPaused==true`、`PausePending==false`、没有注册 slot 重试 reminder、claim 已释放、事件为 `PAUSED` |
| `TestPausePending_DispatchRelockGuardPausesNode` | `dispatchCurrentEpoch` 重新加锁点遇到 `PausePending` → 节点 `PAUSED`、`startCalls` 为空 |
| `TestReportNodeOutcome_PausedClearsArbitrationDirective` | 先经 `SubmitDecision` 使 `PendingArbitrationDirective` 非空并重新派发到 `RUNNING`，再 `PauseNode` + `ReportNodeOutcome{StatusPaused}` → `PendingArbitrationDirective == nil`，`ArbitrationCompleted` 保持 `true` |
| `TestPauseNode_ForceKeepsArbitrationDirective` | `Force:true` 暂停后 `PendingArbitrationDirective` 仍在 |
| `TestSubmitDecisionAndHumanWakeClearPausePending` | 构造 `PausePending` 后走 `SubmitDecision` 自动恢复与 `prepareHumanWakeLocked` 两条路径 → `PausePending==false` |
| 既有测试迁移 | 把 §2 列出的 `Mode:` 字面量全部迁移：`"immediate"` → `Force:true`；`"planned"` → 去掉字段，并按 §3.2 新语义调整断言（例如旧「planned 暂停 RUNNING 节点仅 `ManualPaused`」的断言改为 `PausePending`） |

### 3.8 验证与提交

```powershell
gofmt -w internal/actor
go vet ./...
go test ./internal/actor/node/... ./internal/actor/run/... -count=1
go test ./... -count=1
git diff --name-only HEAD | Select-String -Pattern 'contracts/actors|internal/actor/gen/(merge|registry)|verification/tla|wontonsched'
```

最后一条默认预期无输出；若有输出，按 [设计文档 §6.1](./cooperative-pause-design.md) 评估处理（允许修改，但须重跑 TLC 并单独成片）。全绿后原子 `git commit` & `git push`，再进入 `163`。
