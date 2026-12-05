# 分片 108b：`NodeActor` 本地零 RPC 分支栅栏、单调账本随事件同步与 `DeleteRun` 无死角回收

## 1. 目标与边界

本分片彻底拔除全仓**最后一条自底向上的同步跨 Actor RPC**——`NodeActor.RegisterCheckpointBranch / RegisterWorkBranch -> RunActor.RegisterManagedBranch`（审查漏洞 P0-1），同时**100% 完整保留 `RunActor` 的 `st.Ledger` 权威账本契约**（兼容 `checkpoint.Manager.Recover` 跨 Epoch 恢复 `FinalSHA`、兼容 `sofa diverge` 种子账本继承、零空 Epoch 污染、零中途 `DeleteRun` 孤儿分支）：

1. **`RunActor` 下发只读 `ProtectedSources`，不做 `ckpt_branch` 投机预注册**：
   - 在 `node.StartOrResumeReq` 与 `node.DispatchSpec` 中新增 `ProtectedSources []git.SourceRef`（由 `RunActor.prepareWorkerDispatchLocked` 从 `st.Ledger.ProtectedSources` 填充）；
   - **绝不在 `RunActor` 侧用初始 `rec.BaseSHA` 预注册 `ckpt_branch`**，从而完美兼容 `checkpoint.Manager.Recover` 在恢复 Epoch `e2` 时使用上一轮 Checkpoint `rec.FinalSHA` 注册分支的真实行为，且避免被中断的空 Epoch 污染 `st.Ledger`。
2. **`NodeActor` 本地 `< 2ms` 零 RPC 分支裁决 + 异步发件箱补账**：
   - 当 `NodeActor` 处于异步/Dapr 模式（`a.relayPublisher != nil || a.clientProvider != nil`）时，`registerManagedBranch` **不再同步调用 `RunActor.RegisterManagedBranch`**：
     1. 在本地完成四重硬校验：① `reqEpoch == state.CurrentEpoch`；② 分支名精确归属（`KindWorkBranch` 必须精确等于 `git.WorkBranchName(state.RunID, state.NodeAddr)`，`KindCheckpointBranch` 必须精确等于 `git.CheckpointBranchName(state.RunID, state.NodeAddr, reqEpoch)`）；③ 保护源分支拦截（通过 `git.NewLedger(state.Dispatch.ProtectedSources...).Register(...)` 本地零 I/O 校验）；④ 同 Epoch `BaseSHA` 一致性校验；
     2. 本地落盘至 `state.RegisteredWorkBranches` / `state.RegisteredCheckpointBranches`，并将 `RegisterManagedBranchReq` 记入持久化 `state.PendingBranchRegs` 发件箱，当 `a.relayPublisher != nil` 时经 `RelayBus` 异步投递 `RunActor.RegisterManagedBranch` + `AckOutbox` 消账，`< 2ms` 立即向 Worker 返回 `OK: true`！
3. **双保险消除“双通道乱序窗口”与“`DeleteRun` 停机竞态窗口”**：
   - **消除 `OnNodeEvent(SUCCEEDED)` 早于分支 Outbox 到达的乱序窗**：在 `NodeEventNotification`、`PauseNodeResp` 与 `GetNodeStateResp` 中均附带当前节点已注册的 `RegisteredBranches []git.BranchEntry` 快照（单节点仅寥寥几条记录，`< 500B`）；`RunActor.OnNodeEvent` 归约时调用单调幂等合并函数 `mergeBranchEntriesIntoLedgerLocked(&st, notice.RegisteredBranches)` 同事务写入 `st.Ledger`——确保**节点一旦在 `RunActor` 变为 `SUCCEEDED` / `FAILED` / `PAUSED`，其全部真实分支账本 100% 原子就位**！
   - **修复 `RunActor.DeleteRun` 顺序倒置与非活跃节点漏收盲区**：重排 `DeleteRun`，**先**执行 `PauseNode("immediate")`（收集活跃节点的 `RegisteredBranches`）并对 `CurrentEpoch > 0` 的曾运行节点补收 `GetNodeState.RegisteredBranches` 并入 `ledger`，**然后**再执行 `cleanupTargets = ledger.PlanCleanup(sources, preserves)` 清理远端分支！

**前置依赖**：`106`, `108`。

---

## 2. 涉及包与文件清单（严格限定 5 个文件）

- `internal/actor/node/types.go`（`StartOrResumeReq` / `DispatchSpec` 新增 `ProtectedSources`，`NodeEventNotification` / `PauseNodeResp` / `GetNodeStateResp` 新增 `RegisteredBranches []git.BranchEntry`，`persistedNodeState` 新增 `PendingBranchRegs`）
- `internal/actor/node/actor.go`（本地零 RPC 分支校验、`PendingBranchRegs` 发件箱发布与 `AckOutbox` 合并处理、导出 `collectRegisteredBranchesLocked`）
- `internal/actor/run/run_actor.go`（`prepareWorkerDispatchLocked` 传递 `ProtectedSources`、`OnNodeEvent` 单调幂等合入 `RegisteredBranches`、重排 `DeleteRun` 先收齐分支再 `PlanCleanup`）
- `internal/actor/node/branch_local_fence_test.go`（新增：本地拒绝保护分支与跨节点伪造分支名、异步零上行 RPC 注册、`AckOutbox` 消账单测）
- `internal/actor/run/branch_sync_test.go`（新增：恢复 Epoch 不同 `BaseSHA` 无冲突合入、`OnNodeEvent` 原子捎带账本、`DeleteRun` 回收尚未送达 Outbox 的 `RUNNING`/`FAILED` 节点分支单测）

> **严禁越界修改**：本分片严格限定上述 5 个文件，严禁修改其他包！

---

## 3. 保姆级实现细则与防坑约束

### 3.1 双模兼容红线

- 当 `a.relayPublisher == nil && a.clientProvider == nil`（历史纯内存单测桩，如注入了 `fakeRunNotifier` 验证同步 `RegisterManagedBranch` 调用次数的老单测）时，`registerManagedBranch` 保留原有的同步 `notifier.RegisterManagedBranch` 调用，确保全仓既有单测零改动通过；
- 当 `a.relayPublisher != nil || a.clientProvider != nil` 时，`registerManagedBranch` **100% 走本地校验 + Outbox 异步登记，绝不在 `NodeActor` Turn 内调用 `notifier.RegisterManagedBranch`**！

### 3.2 `NodeActor` 本地四重校验与统一 `AckOutbox`（`internal/actor/node/actor.go`）

1. **本地分支合法性与精确归属校验（`validateLocalManagedBranch`）**：
   ```go
   var expectedBranch string
   switch kind {
   case git.KindWorkBranch:
       expectedBranch = git.WorkBranchName(state.RunID, state.NodeAddr)
   case git.KindCheckpointBranch:
       expectedBranch = git.CheckpointBranchName(state.RunID, state.NodeAddr, reqEpoch)
   default:
       return errorResp(errCodeInvalidInput, fmt.Sprintf("unsupported branch kind %q", kind))
   }
   if cleanBranch != expectedBranch {
       return errorResp(errCodeBranchOwnershipConflict,
           fmt.Sprintf("branch %q does not match expected node branch %q", cleanBranch, expectedBranch))
   }
   var protected []git.SourceRef
   if state.Dispatch != nil {
       protected = state.Dispatch.ProtectedSources
   }
   probeLedger := git.NewLedger(protected...)
   if err := probeLedger.Register(repoURL, cleanBranch, baseSHA, kind, state.NodeAddr, reqEpoch); err != nil {
       return mapDomainErrToResp(err)
   }
   ```
   > **防坑提示**：`git.WorkBranchName` 与 `git.CheckpointBranchName` 会对超长节点名做确定性截断 + 8 位哈希后缀，因此必须直接调用这两个函数做 `cleanBranch == expectedBranch` 精确比对，**严禁手写字符串拼接前缀**！

2. **`collectRegisteredBranchesLocked(state *persistedNodeState) []git.BranchEntry`**：
   - 将 `state.RegisteredCheckpointBranches` 与 `state.RegisteredWorkBranches` 中所有记录收集为 `[]git.BranchEntry`（按 `(RepoURL, Branch, Epoch)` 稳定排序返回），统一填入：
     - 每条新构造的 `NodeEventNotification.RegisteredBranches`；
     - `PauseNodeResp.RegisteredBranches`；
     - `GetNodeStateResp.RegisteredBranches`。

3. **`PendingBranchRegs` 发件箱与 `AckOutbox` 协同**：
   - 确定性 `MessageID`：`BranchOutboxMessageID(req) = fmt.Sprintf("BRANCH|%s|%s|%d|%s|%s", req.RunID, req.NodeAddr, req.Epoch, req.Kind, req.Branch)`（前缀 `"BRANCH|"` 与 `108` 的状态事件消息 ID 完全正交无冲突！）；
   - `OutboxEnvelope` 目标：`Boundary: protocol.BoundaryNodeToRun`, `TargetActorType: "RunActor"`, `TargetActorID: req.RunID`, `TargetMethod: "RegisterManagedBranch"`；
   - 在 `NodeActor` 的发布辅助与 `ReminderCall(DefaultEventAckReminderName)` 中：优先投递 `PendingBranchRegs[0]`，当 `PendingBranchRegs` 为空时再投递 `PendingEventAcks[0]`（保证正常路径下分支注册严格先于节点事件送达！），并在 `AckOutbox` 中同时支持按 `MessageID` 清除 `PendingBranchRegs` 或 `PendingEventAcks`，仅当**两个切片均为空**时才注销 `DefaultEventAckReminderName`！

### 3.3 `RunActor` 单调幂等合入账本与 `DeleteRun` 重排（`internal/actor/run/run_actor.go`）

1. **单调幂等账本合并函数 `mergeBranchEntriesIntoLedgerLocked(st *persistedRunState, entries []git.BranchEntry) bool`**：
   - 若 `len(entries) == 0` 返回 `false`；
   - `ledger, err := restoreLedger(st.Ledger)`；遍历 `entries`：
     - 先查 `existing, ok := ledger.Lookup(e.RepoURL, e.Branch)`：
       - 若 `ok && (e.Epoch < existing.Epoch || (e.Epoch == existing.Epoch && e.BaseSHA == existing.BaseSHA))`：**直接 `continue` 静默跳过**（防止迟到旧 Epoch 快照触发 `stale epoch` 错误，也避免无变更脏写！）；
     - 调用 `if regErr := ledger.Register(e.RepoURL, e.Branch, e.BaseSHA, e.Kind, e.OwnerNode, e.Epoch); regErr == nil { changed = true }`；
   - 若 `changed` 则更新 `st.Ledger = ledger.Snapshot()` 并返回 `true`。
   - 在 `RunActor.OnNodeEvent` 归约锁内第一时间调用 `mergeBranchEntriesIntoLedgerLocked(&st, notice.RegisteredBranches)`！
   - 在 `RunActor.RegisterManagedBranch` 中同样对 `existing.Epoch > req.Epoch` 或完全相同的重放请求幂等返回 `&RegisterManagedBranchResp{OK: true}, nil`（使 `RelayBus` 顺利消账！）。

2. **重排 `RunActor.DeleteRun`（修复原 L4941-L4962 顺序倒置与非活跃节点漏收）**：
   - 第一阶段（锁内快照）：收集 `toPause`（`rec.Kind == "worker" && isNodeSlotActive(rec.Status)`）以及 `toSyncState`（`rec.Kind == "worker" && !isNodeSlotActive(rec.Status) && rec.CurrentEpoch > 0`），释放 `a.mu.Unlock()`；
   - 第二阶段（锁外停机与收集分支）：
     - 对 `toPause` 调用 `PauseNode(ctx, runID, canon, &node.PauseNodeReq{Mode: "immediate", Reason: "delete_run"})`，收集返回的 `pResp.RegisteredBranches`；
     - 对 `toSyncState`（若 `a.opts.NodeController != nil`）调用 `GetNodeState(ctx, runID, canon)`，收集返回的 `ns.RegisteredBranches`；
     - 对 `toCancel` 调用 `MergeController.CancelByRun`；
   - 第三阶段（二次加锁合并账本再规划清理目标）：
     - 重新加 `a.mu.Lock()` 加载最新 `st`，调用 `mergeBranchEntriesIntoLedgerLocked(&st, collectedBranches)`（若有新增则 `saveStateLocked`），**此时再调用 `ledger.PlanCleanup(sources, preserves)` 生成完整无遗漏的 `cleanupTargets`**，释放锁后执行 `DeleteRemoteBranch`！

---

## 4. 必测 TDD Red → Green 用例清单

1. **`TestNodeActor_AsyncRegisterBranchEnforcesProtectedSourcesAndPrefixWithoutUpwardRPC`**：
   - 注入 `RelayPublisher` 与 `ProtectedSources: [{URL: repo, Branch: "main"}]`（并将 `RunNotifier` 设为“若被同步调用则 `t.Fatal`”的炸弹桩）；
   - 验证：① 尝试注册 `"main"` 被本地立即拦截返回 `PROTECTED_SOURCE_BRANCH`；② 尝试注册其他节点的 `work_branch` 被本地拦截返回 `BRANCH_OWNERSHIP_CONFLICT`；③ 注册合法 `e1` checkpoint 分支与自身 `work_branch` 在 `< 5ms` 内返回 `OK: true`，随后经 `InMemoryBus` 异步写入 `RunActor` 账本并清空 `PendingBranchRegs`。
2. **`TestRunActor_RecoveredEpochCheckpointWithDifferentBaseSHAMergesCleanly`**：
   - 模拟节点在 `e1` 以初始 `shaBase` 注册 `ckpt/e1`，中断恢复至 `e2` 后 `checkpoint.Manager.Recover` 以 `shaCkpt1`（`!= shaBase`）注册 `ckpt/e2`，验证合入 `RunActor` `st.Ledger` 零冲突，且未打 Checkpoint 的空 Epoch `e3` 绝不出现在 `st.Ledger` 中。
3. **`TestRunActor_DeleteRunCollectsUnsyncedBranchesFromRunningAndFailedNodes`**：
   - 构造节点 A（`RUNNING`，刚在 `NodeActor` 本地注册了 `ckpt/e1` 但 `RelayBus` 暂停投递尚未到达 `RunActor`）与节点 B（`FAILED`，本地注册了 `ckpt/e1` 同样未送达 `RunActor`）；直接调用 `RunActor.DeleteRun`，断言 A 的 `PauseNodeResp` 与 B 的 `GetNodeStateResp` 分支均被收齐并由 `GitAdapter.DeleteRemoteBranch` 干净删除，零孤儿分支残留！
