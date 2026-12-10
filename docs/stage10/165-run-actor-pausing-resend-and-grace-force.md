# 分片 165：`PAUSING` 期间 reconcile 重发暂停请求与 `pause_grace` 到期强制终止

> **上位规范**：必须完整通读 [README.md](./README.md) Track B 章节与 [cooperative-pause-design.md](./cooperative-pause-design.md)（D8、D9、§4）。
> **前置依赖**：`163`（`PauseGraceDeadline`、`forcePauseMerges` 已存在）、`164`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：在 `RunActor` reconcile 的 paused 分支（约 `run_actor.go` L2559–2595）内，仅当 `st.Status == RunStatusPausing` 时：
  1. 若 `PauseGraceDeadline` 非零且已到期（`!now.Before(deadline)`）：**强制终止**——对仍在途的 worker 节点调用 `PauseNode{Force:true, Reason:"pause_grace_expired"}`，对 merge 节点执行 `forcePauseMerges`（`CancelByRun` `Reason:"pause:grace_expired"`），随后把 run 置 `PAUSED` 并清空 `PauseGraceDeadline`；
  2. 否则：对每个 `Kind=="worker"` 且 `isNodeSlotActive(rec.Status) && !hasIncompleteAfterChain(rec)`（即 `QUEUED_SLOT` 或 `RUNNING`，且自身不是「已成功、仅 after 链未完」的宿主）的节点**重发**暂停请求（`PauseNode{Reason:"pause_resend"}`，非强制，幂等），以覆盖 daemon 重启、网络丢包、首次 RPC 失败（`PauseRun` 忽略 RPC 错误）。
- **严禁触碰的禁区**：
  - 严禁在 `NodeActor` 新增 reminder 或在 `RunActor` 新增独立定时器；仅复用既有 reconcile reminder（`DefaultReconcileInterval = 5s`，超时精度即一个周期，已写入设计 D9）；
  - 严禁在持有 `a.mu` 时发起 `NodeController` / `MergeController` RPC；
  - 严禁修改 `hasInFlightExecution`；严禁取消运行中的 `action`（不可暂停；强制路径也不终止它，其结果到达后按既有逻辑结算）；
  - 严禁修改 `internal/actor/{node,merge,registry}/**`（超出本分片范围；若确需修改 `contracts/actors/**` 等，按设计文档 §6.1 处理）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/actor/run/run_actor.go` | reconcile paused 分支；新增私有函数 `pausingTickActionsLocked`、`executePausingTickActions` |
| Create | `internal/actor/run/pause_grace_test.go` | 全部新增 Tier 1 单测 |

---

## 3. 核心契约与保姆级步骤

### 3.1 先读再改（必做）

实现者必须先通读 `Reconcile` 函数里 paused 分支（约 L2559–2595）以及该函数如何**把需要在解锁后执行的 RPC 收集起来再执行**（调研发现 `cancelMergeAction` 与 `act`/`act.reconcile` 一类的承载结构）。本分片**照抄这套承载机制**，不发明新的并发模式。

### 3.2 数据结构

```go
// pausingTickActions are the RPCs one PAUSING reconcile tick wants to perform after a.mu is released.
type pausingTickActions struct {
    force       bool                // grace expired: force-terminate stragglers
    resendNodes []string            // canonical addresses of in-flight workers (QUEUED_SLOT or RUNNING, no incomplete after chain) to re-ask (non-force)
    forceNodes  []string            // canonical addresses of in-flight workers to force
    forceMerges []cancelMergeAction // merge nodes whose tickets must be cancelled
}
```

### 3.3 `pausingTickActionsLocked(st *persistedRunState) pausingTickActions`（持锁调用，纯计算）

```text
if st.Status != RunStatusPausing            -> 返回零值
now := a.opts.Clock()
if !st.PauseGraceDeadline.IsZero() && !now.Before(st.PauseGraceDeadline):
    force = true
    forceNodes = 排序后的所有 (Kind=="worker" && isNodeSlotActive(rec.Status) && !hasIncompleteAfterChain(rec)) 规范地址
    forceMerges = 与 163 PauseRun 强制路径完全相同的 merge 收集逻辑（RepoURL/TargetBranch 非空；
                  req.Reason = "pause:grace_expired"）
    st.PauseGraceDeadline = time.Time{}      // 只强制一次
    st.Status = RunStatusPaused              // 强制路径下立即收敛；与 163 的 force 行为一致
else:
    resendNodes = 排序后的所有 (Kind=="worker" && isNodeSlotActive(rec.Status) && !hasIncompleteAfterChain(rec)) 规范地址   # 含 QUEUED_SLOT：首次 PauseNode RPC 失败的排队节点必须能被补发
```

**落盘与位置（必须）**：
- 计算必须放在 paused 分支里 `allDAGNodesSucceeded`（→`SUCCEEDED`）判断与 `if !hasInFlightExecution(st) && st.Status != RunStatusPaused { st.Status = RunStatusPaused }` **之后**，且仅当 `st.Status` 仍为 `RunStatusPausing` 时才执行；
- 强制路径把 `st.Status` 置 `RunStatusPaused`、清 `PauseGraceDeadline` 时必须同步 `res.mutated = true; res.statusChanged = true`（照抄约 L2590–2592 既有写法）：`Reconcile`（约 L1993–2002）只在 `planResult.mutated || planResult.statusChanged || ...` 为真时才 `saveStateLocked`，漏置会让改动随本地快照丢失；
- `pausingTickActions` 存进 `reconcilePlanResult` 的新字段（如 `res.pausingTick`），在保存、解锁之后执行（紧邻 `releaseAfterSlotLeases`，约 L2007），**不得**在规划函数里（持 `a.mu`）发 RPC。

### 3.4 `executePausingTickActions`（解锁后调用）

```go
for _, canon := range a.forceNodes {
    resp, err := a.opts.NodeController.PauseNode(ctx, runID, canon, &node.PauseNodeReq{Force: true, Reason: "pause_grace_expired"})
    if err == nil && resp != nil { a.updateNodeEpochFromRPC(ctx, canon, resp.Epoch, resp.Status) }
}
if len(a.forceMerges) > 0 { a.forcePauseMerges(ctx, a.forceMerges) }   // 163 抽出的私有函数，勿改其行为
for _, canon := range a.resendNodes {
    resp, err := a.opts.NodeController.PauseNode(ctx, runID, canon, &node.PauseNodeReq{Reason: "pause_resend"})
    if err == nil && resp != nil { a.updateNodeEpochFromRPC(ctx, canon, resp.Epoch, resp.Status) }
}
```

（变量名按实现调整；`runID` 取自状态。）执行完强制路径后**必须重新持锁 `loadStateLocked` 取最新状态 `cur` 再 `a.syncOperatorAndEvents(ctx, cur)`**：`Reconcile`（约 L2018）已用规划后的内存快照 `st`（`Status=PAUSED`，但节点记录仍是强杀前的 `RUNNING`）发布过一次；`updateNodeEpochFromRPC` 只改存储、不改那份本地快照，所以不重新加载就会让前端投影与持久化状态不一致。

### 3.5 与 `164` 的衔接

强制路径把 run 置为 `PAUSED` 后，若 `ResumeQueued` 为真，则由 `164` §3.4 第 2 点（paused 分支最末尾 `return res, nil` 之前统一检查 `st.Status == RunStatusPaused && st.ResumeQueued` 并置 `a.reconcileWake = true`，从而让本次 `Reconcile` 再循环一次并由顶部归约完成恢复）自动恢复；本分片**不新增**恢复代码，但必须用 `TestPausingTick_ForcedPauseAppliesQueuedResume` 固定该衔接（**不得**在本分片里调用 `ResumeRun`，也不得使用 `defer`）。

### 3.6 TDD 测试清单（`internal/actor/run/pause_grace_test.go`；用可注入的 `Clock` 与 fake `NodeController`/`MergeController`，harness 同 `163`）

| 测试名 | 断言 |
| :--- | :--- |
| `TestPausingTick_ResendsToRunningWorkersEveryReconcile` | RUNNING worker → `PauseRun{}`；连续 3 次 `Reconcile` → fake `PauseNode` 累计 `1(初次) + 3` 次且全部 `Force==false`、末 3 次 `Reason=="pause_resend"`；run 仍 `PAUSING` |
| `TestPausingTick_DoesNotResendToSettledNodes` | `PAUSED` / `WAITING_HUMAN` / `SUCCEEDED` 节点不被重发；**`QUEUED_SLOT` 与 `RUNNING` 会被重发** |
| `TestPausingTick_ResendsToQueuedSlotNodeAfterFailedFirstRpc` | `PauseRun{}` 时 fake `NodeController.PauseNode` 对 `QUEUED_SLOT` 节点返回错误（被忽略）→ run 为 `PAUSING`；下一次 `Reconcile` 重发成功（节点转 `PAUSED`）→ 再下一次 `Reconcile` run 收敛为 `PAUSED`（回归：不得永久卡在 `PAUSING`） |
| `TestPausingTick_SkipsHostsWithIncompleteAfterChain` | 自身 `SUCCEEDED`、after 链未完（run 记录仍为 `RUNNING`）的宿主节点：不重发，强制到期时也不对其发 `Force` |
| `TestPausingTick_ForcePublishesReloadedState` | 强制到期的 `Reconcile` 结束后，最后一次 `syncOperatorAndEvents` 收到的状态里节点记录已反映 `PAUSED`/新 epoch（用 fake operator/事件记录断言，而不是规划前的旧快照） |
| `TestPausingTick_StaleDeadlineDoesNotForceNextPause` | 见 `164` 同名回归测试，这里再从 `Reconcile` 侧断言一次：上一轮暂停的过期截止时间不会让新一轮无 grace 的 `PauseRun{}` 被强杀 |
| `TestPausingTick_NoDeadlineNeverForces` | `PauseRun{}`（无 grace）后把 `Clock` 推进 24 小时再 `Reconcile` → 从未出现 `Force==true`，run 仍 `PAUSING` |
| `TestPausingTick_GraceNotExpiredDoesNotForce` | `GraceSeconds=30`，推进 29 秒 → 仅重发，无 `Force` |
| `TestPausingTick_GraceExpiredForcesWorkersAndCancelsMerges` | `GraceSeconds=30`，推进 30 秒后 `Reconcile` → RUNNING worker 收到 `Force==true`、`Reason=="pause_grace_expired"`；有 `Enqueued` 候选的 merge 节点触发 `CancelByRun`（`Reason=="pause:grace_expired"`）；非 `MERGED` 的 `EnqueuedSources`/`MergeCandidates` 被清理；run 为 `PAUSED`；`PauseGraceDeadline` 已清零 |
| `TestPausingTick_GraceExpiryOnlyForcesOnce` | 到期强制后再次 `Reconcile`（run 已 `PAUSED`，早退）→ `PauseNode` 调用数不再增加 |
| `TestPausingTick_SecondPauseImmediateForces` | `PAUSING` 中再次 `PauseRun{Immediate: true}` → 立即 `PAUSED`（沿用 `163` 路径，回归测试） |
| `TestPausingTick_ForcePathLeavesRunningActionUntouched` | 有 RUNNING 的 `after` action 步骤时强制到期：不对其发任何终止调用；其结果稍后到达时按既有逻辑结算且不 panic |
| `TestPausingTick_ForcedPauseAppliesQueuedResume` | 先 `ResumeRun`（排队）再到期强制 → run 最终 `RUNNING`（`164` 的补偿生效） |
| `TestPausingTick_NodeRPCRunsOutsideActorLock` | fake `NodeController.PauseNode` 的实现里尝试调用 `runActor.GetRunState`（会取 `a.mu`）并断言**不死锁**（用 `select` + 2 秒超时） |

### 3.7 验证与提交

```powershell
gofmt -w internal/actor/run
go vet ./...
go test ./internal/actor/run/... -count=1
go test ./... -count=1
git diff --name-only HEAD | Select-String -Pattern 'contracts/actors|internal/actor/gen/(merge|registry)|verification/tla|wontonsched'
```

最后一条默认预期无输出；若有输出，按 [设计文档 §6.1](./cooperative-pause-design.md) 评估处理（允许修改，但须重跑 TLC 并单独成片）。全绿后原子 `git commit` & `git push`，再进入 `166`。
