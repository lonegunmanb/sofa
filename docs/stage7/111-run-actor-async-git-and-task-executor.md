# 分片 111：`RunActor` 锁外异步任务执行器（Git / After / Trap）、无明文挂起与防倒退并发派发

## 1. 目标与边界

本分片改造 `internal/actor/run` 的 `Reconcile` 与慢外部副作用执行路径，彻底根除隐患 **H5** 及审查漏洞 **P0-4、P0-5（`after` 链部分）、P1-3**：

1. **引入进程级锁外异步任务派发器 `TaskDispatcher` + 零裸协程准则**：
   - 统一将四类慢速外部 I/O 移出 `RunActor` Turn Lock：**① 远端分支 SHA 解析（`git ls-remote`）**、**② 防 GC 基线锚点推送（`git push sofa/base/...`）**、**③ `after` 链 `action` 执行**、**④ `trap` 周期轮询**；
   - 彻底消灭 `RunActor` 中所有直接调用 `*RunActor` 方法的裸 Goroutine（移除 `go func() { a.Reconcile(...) }()`，将 `go a.dispatchAfterStep` 与 `go a.dispatchTrapPoll` 改为经 `RunCallbackInvoker` 调用导出的 `OnAfterStepResult` / `OnTrapPollResult`）。
2. **修复 `OnAfterStepResult` 持锁跨 Actor RPC 与 `OnTrapPollResult` 同步级联**：
   - 将 `after_chain.go` 中 `OnAfterStepResult` 在 `a.mu.Unlock()` **之前**调用的 `a.mirrorAfterSteps` 移至解锁**之后**（包裹 `5s` 超时），并在异步模式下将结尾同步 `a.Reconcile` 改为 `a.wakeReconcileAsync`；
   - `OnTrapPollResult` 在异步模式下同样只做状态落盘（含 `FallbackAdvancing`）+ `wakeReconcileAsync` 立即返回。
3. **无明文凭据落盘的异步 `PendingGitOp` 状态机（兼容 `worker` / `dynamic_worker` / `serialized_worker` / `merge`）**：
   - `PendingGitOpRecord` **严禁存储解密后的明文 Token/SSH 私钥**，仅持久化 `TokenRef` / `SSHKeyRef` 键名指针，解密严格在锁外 `DefaultTaskDispatcher` 内存中即时执行；
   - `prepareWorkerDispatchLocked` 改为返回 `(ready bool, err error)`：挂起 `PendingGitOp` 时返回 `(false, nil)`，外层**保持 `rec.Status = node.StatusPending` 且不占用模块/动态并发预算**（绝不提前置 `StatusQueuedSlot` 导致永久僵死！）；`reconcileMergeNodeLocked` 在 `BaseSHA == ""` 挂起或 `!rec.BaseAnchorPublished` 时**直接提前 `return nil`**（绝不提前把 0-candidate merge 置为 `SUCCEEDED`！）；支持 `serialized_worker` 协调器异步解析写回 `rec.InitialBaseSHA`！
4. **`Reconcile` 下游派发 `errgroup` 防连坐并发与状态单调写回守卫**：
   - 在异步模式下以 `5s` 短超时、`errgroup`（`SetLimit(8)`）并发调用 `StartOrResume`，协程内吞错写入结果数组防连坐取消；汇总写回时加 Epoch/Status 单调守卫，绝不把已推进至 `RUNNING`/`SUCCEEDED` 的节点倒退覆盖回 `QUEUED_SLOT`！

**前置依赖**：`107`, `108`, `110`（及可选 `108b`）。

---

## 2. 涉及包与文件清单（严格限定 5 个文件）

- `internal/actor/run/task_dispatcher.go`（新增：`TaskDispatcher` 接口、`DefaultTaskDispatcher`、`PendingGitOpRecord`、`OnGitTaskResult`、`OnTrapPollResult` 导出入口）
- `internal/actor/run/types.go`（扩展 `RunOptions.TaskDispatcher`、`GitTaskResultReq/Resp`、`TrapPollResultReq/Resp`、`RunClientStub` 绑定）
- `internal/actor/run/run_actor.go`（`prepareWorkerDispatchLocked` 返回 `(bool, error)`、`serialized_worker` 与 `merge` 异步 Git 挂起、移除 `go a.Reconcile`、并发防倒退 `dispatches`）
- `internal/actor/run/after_chain.go` & `internal/actor/run/after_chain_poll.go`（修复 `OnAfterStepResult` 持锁 `mirrorAfterSteps`、委托 `TaskDispatcher`、异步 `OnTrapPollResult` 收口）
- `internal/actor/run/task_dispatcher_test.go`（新增：慢锚点/慢 `ls-remote` 不卡 `GetRunState` 且不把未派发节点误置 `QUEUED_SLOT`、0-candidate merge 等待锚点发布、`serialized_worker` 异步 `InitialBaseSHA`、持久化状态零明文密钥、并发派发防倒退单测）

> **严禁越界修改**：本分片只修改/新增 `internal/actor/run/` 下的上述文件，严禁修改其他包！

---

## 3. 保姆级实现细则与防坑约束

### 3.1 双模无损兼容红线

- **开关条件**：仅当 `a.opts.TaskDispatcher != nil` 时，启用异步 `PendingGitOp` 挂起以及 `after`/`trap` 经 `TaskDispatcher` 投递；
- 当 `a.opts.TaskDispatcher == nil`（全仓既有的数千行同步 `run_test.go` / `run_actor_test.go` 单测）时，保留原有的同步 `resolveBranchBaseSHA`、`publishBaseAnchors` 与进程内回调路径，**注意 `OnAfterStepResult` 将 `mirrorAfterSteps` 移出 `a.mu` 锁外对双模均安全生效**！

### 3.2 `PendingGitOpRecord` 零明文设计与四类节点挂起契约（核心防坑点！）

1. **数据结构（`task_dispatcher.go` / `run_actor.go`）**：
   ```go
   type GitOpKind string

   const (
       GitOpResolveRef        GitOpKind = "RESOLVE_REF"         // 写回 rec.BaseSHA
       GitOpResolveInitialRef GitOpKind = "RESOLVE_INITIAL_REF" // 写回 serialized_worker 的 rec.InitialBaseSHA
       GitOpPublishAnchor     GitOpKind = "PUBLISH_ANCHOR"      // 置 rec.BaseAnchorPublished = true

       gitOpInFlightGrace = 35 * time.Second
   )

   // PendingGitOpRecord MUST NEVER store resolved plaintext tokens or SSH private keys!
   type PendingGitOpRecord struct {
       Kind           GitOpKind `json:"kind"`
       Token          string    `json:"token"` // uuid.NewString() 一次性栅栏
       NodeEpoch      uint64    `json:"node_epoch"`
       RepoURL        string    `json:"repo_url"`
       Ref            string    `json:"ref"`
       BaseSHA        string    `json:"base_sha,omitempty"`
       ExpectedOldSHA string    `json:"expected_old_sha,omitempty"`
       TokenRef       *string   `json:"token_ref,omitempty"`   // 仅存 ConfigActor 键名！
       SSHKeyRef      *string   `json:"ssh_key_ref,omitempty"` // 仅存 ConfigActor 键名！
       StartedAt      time.Time `json:"started_at"`
   }
   ```
   - **安全铁律**：当 `a.opts.TaskDispatcher != nil` 时，`ensureBaseAnchorLocked` **严禁调用 `resolvePubAuth()` 解密凭据**！只把引用键名 `tokenRef` / `sshKeyRef` 填入 `PendingGitOpRecord`；锁外 `DefaultTaskDispatcher` 执行时在内存中调用 `ConfigActor.ResolveForNode` 拿到明文传给 `GitAdapter`，用完立即随栈帧释放，SQLite 状态库 **100% 零明文落盘**！
   - 在 `resetWorkerRecordForCascade`、`resetMergeRecordForCascade`、`resetSerializedParentForCascade` 中同步加上 `rec.PendingGitOp = nil`，确保节点重置时立即作废旧在途 Git 令牌。

2. **四处调用点的精确挂起行为（严防 `QUEUED_SLOT` 僵死与 0-candidate 抢跑！）**：
   - **辅助函数 `tryResolveBranchBaseSHALocked`** -> 返回 `(sha string, pending bool, err error)`：
     - 情况 1 & 2（命中内存 `st.Sources` 或已完成上游节点 `rec.WorkBranch == branch && rec.CommitSHA != ""`）：立即返回 `(sha, false, nil)`（零网络开销！）；
     - 情况 3（外部远端分支）：当 `a.opts.TaskDispatcher == nil` 时走原同步 `resolveBranchBaseSHA`；当 `a.opts.TaskDispatcher != nil` 时，若 `rec.PendingGitOp` 尚未在有效租约（`35s`）内，则生成新 `Token` 写入 `rec.PendingGitOp` 并追加到 `res.gitTasks`（置 `res.mutated = true`），返回 `("", true, nil)`！
   - **调用点 ① `serialized_worker` 协调器初始化（`run_actor.go` 约 L2243）**：
     - 调用 `tryResolveBranchBaseSHALocked(..., GitOpResolveInitialRef)`：若 `pending == true`，**保持 `rec.DynamicExpanded = false` 直接 `continue` 跳过本轮该节点**（绝不报空 SHA 错误！）；待 `OnGitTaskResult` 写回 **`rec.InitialBaseSHA = req.ResolvedSHA`** 后唤醒下一轮自动展开！
   - **调用点 ② `prepareWorkerDispatchLocked`（供 `worker` / `dynamic_worker` 实例 / `serialized_worker` 切片共用）**：
     - 签名改为 `prepareWorkerDispatchLocked(...) (ready bool, err error)`；
     - 若远端 `BaseSHA` 解析返回 `pending == true`：返回 **`(false, nil)`**；
     - 调用 `ensureBaseAnchorLocked` 后，当 `a.opts.TaskDispatcher != nil && !rec.BaseAnchorPublished` 时：创建/续检 `GitOpPublishAnchor` 挂起任务，**不向 `*out` 追加 `dispatchNodeAction`，直接返回 `(false, nil)`**！
     - 外层三处调用方（`worker` L2068、`dynamic_worker` L2200、`serialized_worker` L2387）：**仅当 `ready == true` 时才执行 `rec.Status = node.StatusQueuedSlot` 与 `activeInModule++` / `activeInDyn++`！当 `ready == false` 时保持 `rec.Status = node.StatusPending` 直接 `continue`！**
   - **调用点 ③ `reconcileMergeNodeLocked`（约 L2523–L2567）**：
     - 若 `rec.BaseSHA == ""` 且 `tryResolveBranchBaseSHALocked(..., GitOpResolveRef)` 返回 `pending == true`：**直接 `return nil`**（此时 `rec.Status` 保持 `StatusPending`）；
     - 调用 `ensureBaseAnchorLocked` 后，当 `a.opts.TaskDispatcher != nil && !rec.BaseAnchorPublished` 时：创建/续检 `GitOpPublishAnchor` 挂起任务并**立即提前 `return nil`**（必须在 L2559 0-candidate merge 判据**之前**返回，确保锚点未推到远端前 0-candidate merge 绝不会提前变成 `SUCCEEDED`！）。

3. **导出回调 `OnGitTaskResult(ctx, req *GitTaskResultReq) (*GitTaskResultResp, error)`**：
   - 核对 `rec != nil && rec.PendingGitOp != nil && rec.PendingGitOp.Token == req.Token`（不匹配直接返回 `IgnoredStale: true`）；
   - 取出 `op := *rec.PendingGitOp; rec.PendingGitOp = nil`；
   - 若 `req.ErrorMessage != ""`：置节点与 Run 为 `FAILED`，落盘解锁后调 `syncOperatorAndEvents` 并注销 Reminder；
   - 若成功：
     - `GitOpResolveRef`：写 `rec.BaseSHA = req.ResolvedSHA`；
     - `GitOpResolveInitialRef`：写 `rec.InitialBaseSHA = req.ResolvedSHA`；
     - `GitOpPublishAnchor`：核对 `rec.BaseAnchorRef == op.Ref && rec.BaseAnchorSHA == op.BaseSHA` 后置 `rec.BaseAnchorPublished = true`、`rec.BaseAnchorExpectedOldSHA = ""`；
   - `saveStateLocked` 解锁后调 `a.publishRunProjectionEvent(ctx, st)` 与 `a.wakeReconcileAsync(ctx, "git_task_done")`！

### 3.3 修复 `OnAfterStepResult` / `OnTrapPollResult` 与并发防倒退 `dispatches`

1. **`OnAfterStepResult`（`after_chain.go` L784-L819）**：
   - 先落盘 `saveStateLocked(ctx, st)`，拷贝镜像快照所需字段后**先执行 `a.mu.Unlock()`**，**在锁外**再调用 `a.mirrorAfterSteps`（内部已包裹 `stepCtx` 改为 `DefaultFastActorRPCTimeout = 5s`）；
   - 在 `a.isAsyncMode()` 下，结尾不直接调 `a.Reconcile`，改为调用 `a.publishRunProjectionEvent` + `a.wakeReconcileAsync(ctx, "after_step")` 返回！
   - 当 `a.opts.TaskDispatcher != nil` 时，`Reconcile` 中的 `afterDispatches` 和 `trapPolls` 全部调用 `a.opts.TaskDispatcher.DispatchAfterStep(...)` / `DispatchTrapPoll(...)`（不再 `go a.dispatch...`），执行器完成后经 `RunCallbackInvoker` 调导出方法 `OnAfterStepResult` / `OnTrapPollResult`；`OnTrapPollResult` 在 `a.isAsyncMode()` 下同样落盘后走 `wakeReconcileAsync` 收口（并补齐 `routeTrapReworkLocked` 已持久化的 `FallbackAdvancing`）。
   - 将 `run_actor.go:1404` 的 `defer` 尾部补跑在 `a.isAsyncMode()` 下改为 `a.wakeReconcileAsync(context.Background(), "reconcile_wake")`（消灭裸 `go func() { a.Reconcile(...) }()`）。
2. **`Reconcile` 并发 `dispatches` 防连坐与单调写回守卫（`run_actor.go` L1538-L1581）**：
   - 当 `a.isAsyncMode() && len(planResult.dispatches) > 1` 时：
     - 预分配 `results := make([]dispatchCallOutcome, len(planResult.dispatches))`，使用 `var g errgroup.Group; g.SetLimit(8)`（注意：**用无取消派生的 `errgroup.Group` 而非 `errgroup.WithContext`**！每个协程内部用独立的 `protocol.NewStepContext(ctx, protocol.DefaultFastActorRPCTimeout)` 调 `StartOrResume`，把 `(resp, dErr)` 存入 `results[i]` 后**固定 `return nil`**，绝不连坐取消同批其他节点！）；
   - 写回状态时的**防倒退单调守卫**（单发与并发共用）：
     - 当 `StartOrResume` 成功返回 `resp` 时：
       - 若 `resp.Epoch > rec.CurrentEpoch`：`rec.CurrentEpoch = resp.Epoch`；当 `resp.Status != ""` 时更新 `rec.Status = resp.Status`；
       - 若 `resp.Epoch == rec.CurrentEpoch`：**仅当当前 `rec.Status == node.StatusPending || rec.Status == node.StatusQueuedSlot` 时**才允许将 `rec.Status` 更新为 `resp.Status`！（若并发等待期间 `OnNodeEvent` 已经把该极速节点推进到了 `StatusRunning` / `StatusSucceeded` / `StatusWaitingHuman` / `StatusFailed`，**绝对禁止用 `StartOrResumeResp` 的 `StatusQueuedSlot` 倒退覆盖它**！）

---

## 4. 必测 TDD Red → Green 用例清单

1. **`TestRunActor_AsyncPendingGitOpKeepsNodePendingAndNeverPersistsPlaintextSecrets`**：
   - 配置带 `TokenRef: "GH_PAT"`（明文 `"ghp_super_secret_123"`）的源与慢速 `AnchorBranchAtCommit`（阻塞 `200ms`）；
   - 触发首轮 `Reconcile`：断言 ① 慢锚点节点仍为 `StatusPending`（绝非 `StatusQueuedSlot`！），并行兄弟节点已先行派发；② 序列化读取 `StateManager` 中的原始持久化 JSON 字符串，断言 **`!strings.Contains(rawJSON, "ghp_super_secret_123")`**（零明文凭据落盘！）；③ 待慢锚点完成回调 `OnGitTaskResult` 后，节点自动唤醒派发成功。
2. **`TestRunActor_ZeroCandidateMergeWaitsForAsyncAnchorBeforeSucceeding`** & **`TestRunActor_SerializedWorkerResolvesInitialBaseSHAAsync`**：
   - 验证 0-candidate merge 在异步锚点未完成前保持 `PENDING`，完成后才推进 `SUCCEEDED`；验证 `serialized_worker` 外部远端分支异步写回 `InitialBaseSHA` 后正常展开第 0 片。
3. **`TestRunActor_ConcurrentDispatchesIsolateErrorsAndNeverRegressFastCompletedNode`**：
   - 同批派发 4 个节点：节点 1 返回瞬时 RPC 错误（断言其余 3 个节点未受连坐取消）；节点 2 在 `StartOrResume` 返回途中已先送达 `OnNodeEvent(SUCCEEDED)`，断言汇总写回后节点 2 仍保持 `SUCCEEDED` 不倒退为 `QUEUED_SLOT`。
4. **`TestRunActor_OnAfterStepResultUnlocksBeforeMirroringToNodeActor`**：
   - 在 `NodeController.RecordAfterSteps` 桩中反向调用 `RunActor.GetRunState`（或检查 `a.mu.TryLock()`），验证 `OnAfterStepResult` 已先释放 `a.mu` 绝不死锁。
