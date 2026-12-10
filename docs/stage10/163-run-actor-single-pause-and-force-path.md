# 分片 163：`RunActor.PauseRun` 单一语义（删除 `Mode`、新增 `GraceSeconds` / `Immediate`，Pause Immediate 强制路径）

> **上位规范**：必须完整通读 [README.md](./README.md) Track B 章节与 [cooperative-pause-design.md](./cooperative-pause-design.md)（D1、D8、D9、D10、§4）。
> **前置依赖**：`162`（`node.PauseNodeReq{Force}`、`NodeActor` 协作式暂停已就绪）。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. `run.PauseRunReq` 删除 `Mode`，新增 `GraceSeconds *int` 与 `Immediate bool`（对外名称：**Pause** / **Pause Immediate**，见设计 D13）；
  2. `RunActor.PauseRun` 改为单一语义：协作式暂停；`Immediate == true` 时走**强制路径**（旧 `immediate` 的完整行为）；
  3. `persistedRunState` 新增 `PauseGraceDeadline time.Time` 与 `PausedAt time.Time`（本分片只写入：`PauseGraceDeadline` 的读取在 `165`，`PausedAt` 的读取在 `164`）；
  4. 迁移所有引用 `PauseRunReq.Mode` 的 `internal/actor/run` 生产代码与测试。
- **严禁触碰的禁区**：
  - 严禁实现 `ResumeQueued`（`164`）、reconcile 内的重发与到期强制（`165`）；
  - 严禁修改 `internal/server`、`internal/mcpserver`、`internal/cli`、`web/**`（`166`/`167`）——但它们引用 `run.PauseRunReq{Mode: ...}` 会因此编译失败，所以本分片必须**同时**做最小编译适配（§3.7），仅保持其编译通过且行为等价于「单一暂停」，不改接口形状；
  - 严禁取消排队中的 merge 票据（设计 D10）；仅强制路径调用 `CancelByRun`；
  - 严禁修改 `MergeController` / `merge` 包。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/actor/run/types.go` | `PauseRunReq`（约 L741–745）及其注释 |
| Modify | `internal/actor/run/run_actor.go` | `persistedRunState`（约 L220 附近 `ManualPaused` 旁）；`PauseRun`（约 L5302–5422）整体重写；新增私有辅助 `forcePauseNodesAndMerges` |
| Modify | `internal/server/handlers.go`、`internal/server/mcp_write_port.go`、`internal/mcpserver/*`、`internal/cli/ops_cmd.go`、`internal/cli/apply_cmd.go`、`internal/uidemo/backend.go` | **仅**让其编译通过的最小改动（§3.7） |
| Modify | `internal/actor/run/*_test.go` | 迁移全部 `Mode:` 用法（§3.6） |
| Create | `internal/actor/run/pause_single_test.go` | 新增 Tier 1 单测 |

---

## 3. 核心契约与保姆级步骤

### 3.1 类型（逐字）

```go
// PauseRunReq transitions a Run into PAUSING (running sessions are asked to hand in their work)
// or PAUSED (nothing in flight). GraceSeconds is optional and must be positive: nil means no forced
// termination, a positive value forces termination of stragglers after that many seconds.
// Immediate skips the cooperative hand-in and force-terminates right away; it is mutually exclusive
// with GraceSeconds.
type PauseRunReq struct {
    Reason       string `json:"reason,omitempty"`
    GraceSeconds *int   `json:"grace_seconds,omitempty"`
    Immediate    bool   `json:"immediate,omitempty"`
}
```

`persistedRunState` 在 `ManualPaused` 之后追加：

```go
PauseGraceDeadline time.Time `json:"pause_grace_deadline,omitempty"`
PausedAt           time.Time `json:"paused_at,omitempty"`
```

### 3.2 `PauseRun` 新流程（逐步，保持与旧代码相同的加锁/解锁节奏）

沿用旧函数的骨架，按下面顺序改写：

1. `req == nil` → `&PauseRunReq{}`。
2. 校验（返回 `&PauseRunResp{ErrorCode: ErrCodeInvalidInput, ErrorMessage: ...}, nil`，文案逐字）：
   - `req.Immediate && req.GraceSeconds != nil` → `immediate and grace_seconds are mutually exclusive`；
   - `req.GraceSeconds != nil && *req.GraceSeconds <= 0` → `fmt.Sprintf("invalid grace_seconds %d (must be > 0)", *req.GraceSeconds)`。
3. 加锁、`loadStateLocked`、`!exists` / `Deleting` / 终态的拒绝逻辑**原样保留**。
4. `st.ManualPaused = true`。
5. `force := req.Immediate`。
6. 截止时间与「暂停会话」（设计 D14）。在加载状态后立即记录 `prev := st.Status`，然后：
   - `force`：`st.PauseGraceDeadline = time.Time{}`；
   - `*req.GraceSeconds > 0`：`st.PauseGraceDeadline = a.opts.Clock().Add(time.Duration(*req.GraceSeconds) * time.Second)`（重复调用以**最新一次**为准）；
   - `req.GraceSeconds == nil`：`if prev != RunStatusPausing { st.PauseGraceDeadline = time.Time{} }`——新一轮暂停必须清掉任何残留截止时间；已处于 `PAUSING` 的重入调用保持原截止时间不变。
   - `if prev != RunStatusPausing && prev != RunStatusPaused { st.PausedAt = a.opts.Clock() }`（新一轮暂停会话的开始时间，`164` 用它把暂停时长从 trap `timeout` 中扣除）。
7. 收集 `toPause`：与旧代码相同——`rec.Kind == "worker" && isNodeSlotActive(rec.Status)` 的规范地址，排序；**并追加 `&& !hasIncompleteAfterChain(rec)`**（与 `hasInFlightExecution` 约 L7354 对齐）。自身已 `SUCCEEDED`、仅因 after 链未完而在 run 记录里投影为 `RUNNING` 的宿主节点不需要暂停，对它发 `PauseNode` 只会给已结束节点写一次无意义的 `ManualPaused`。
8. **merge 节点只在 `force` 时收集** `toCancel`（旧代码 `mode == "immediate"` 条件改成 `force`；`Reason` 改为 `"pause:force"`）。
9. 状态决定：
   ```go
   if force || !hasInFlightExecution(&st) {
       st.Status = RunStatusPaused
   } else {
       st.Status = RunStatusPausing
   }
   ```
10. 保存、解锁。
11. 对 `toPause` 逐个调用 `a.opts.NodeController.PauseNode(ctx, st.RunID, canon, &node.PauseNodeReq{Force: force, Reason: req.Reason})`，成功后 `a.updateNodeEpochFromRPC(ctx, canon, resp.Epoch, resp.Status)`（与旧代码一致，错误忽略）。
12. `force` 时对 `toCancel` 执行旧代码的 `CancelByRun` + 清理非 `MERGED` 的 `EnqueuedSources` / `MergeCandidates` 逻辑（**整体平移**成私有函数 `forcePauseMerges(ctx, toCancel)` 供 `165` 复用，函数内不得改变旧行为）。
13. 重新加锁读取最新状态 `cur`：
    - `force`：把 `cur.Status` 置 `RunStatusPaused`、`cur.PauseGraceDeadline = time.Time{}` 并保存（旧代码 `immediate` 末尾行为）；
    - 非强制：`if cur.Status == RunStatusPausing && !hasInFlightExecution(&cur) { cur.Status = RunStatusPaused; cur.PauseGraceDeadline = time.Time{}; save }`。原因：`NodeActor.PauseNode` 对 `QUEUED_SLOT`/`PENDING` 同步转 `PAUSED` 但**不发事件**，`updateNodeEpochFromRPC` 只改节点记录不改 run 状态；不在此处收敛，run 要等下一个 5 秒 reconcile tick 才会 `PAUSED`。
14. `a.syncOperatorAndEvents(ctx, st)`；返回 `&PauseRunResp{Paused: st.Status == RunStatusPaused || st.Status == RunStatusPausing, RunID: st.RunID, Status: st.Status}`。

> **幂等要求**：run 已是 `PAUSING` / `PAUSED` 时再次调用不得报错；仍会执行第 4–14 步（这使得「再次 Pause 并带 `grace_seconds`」可更新截止时间，「再次 Pause Immediate」可把协作式暂停升级为强制）。`PAUSED` 状态再调用时 `toPause` 为空，等价空操作。

### 3.3 不改动的东西（实现者不得顺手改）

- `hasInFlightExecution`、`isNodeSlotActive`；
- reconcile 的 paused 分支（约 L2559–2595）与节点事件 `case node.StatusPaused`（约 L4443–4448）、after_chain 的 PAUSING→PAUSED 收敛（约 L857–861）——它们已经能在节点交卷（`PAUSED` 事件）或在途执行结束后把 `PAUSING` 收敛为 `PAUSED`；
- `DeleteRun`（它已在 `162` 改为 `Force:true`）。

### 3.4 排队中的 merge 票据（再次强调）

非强制暂停**不取消**任何 merge 票据；`hasInFlightExecution` 会把它们计为在途，所以 run 会停在 `PAUSING` 直到它们合并完成（`ExecuteMergeCandidate` 是确定性 git 集成，时间有界）。这一取舍写在设计 D10，**不得**为了「更快暂停」去改它。

### 3.5 `action` 与 `trap`

本分片不改 `after` 链：运行中的 `action` 跑完；`PAUSING` / `ManualPaused` 时 `planAfterStepDispatchesLocked` 已不会派发新步骤（约 `after_chain.go` L958–960）。`trap` 轮询处理在 `164`。

### 3.6 既有测试迁移（逐个，不得删除测试）

所有 `PauseRunReq{Mode: "planned"}` → `PauseRunReq{}`；所有 `PauseRunReq{Mode: "immediate"}` → `PauseRunReq{Immediate: true}`。测试里需要正数 grace 时用 `func intPtr(v int) *int`（若包内已有同名 helper 就复用，没有就在 `pause_single_test.go` 定义**一次**）。

| 测试 | 位置 | 迁移说明 |
| :--- | :--- | :--- |
| `TestRunActor_PausePlannedImmediateResumeAndDeferredDeleteCleanup` | `run_test.go` 约 L2282 | 改名 `TestRunActor_PauseAndPauseImmediateResumeAndDeferredDeleteCleanup`。原 planned 段：由于现在 RUNNING 节点会被协作式暂停（测试替身 worker 不会交卷），断言改为：`PauseRun{}` 后状态 `PAUSING`；对 `w1` 模拟 `node.StatusPaused` 事件（参照该测试现有模拟节点事件的方式）后仍 `PAUSING`（`w2` 在途）；`w2` 也发 `PAUSED` 事件后 `PAUSED`。原 immediate 段：`Immediate: true` |
| `TestRunActor_CascadeResetClearsBothBaseSHAAndBasedSource` | `run_test.go` 约 L4172 | planned 附带使用，去掉 `Mode` |
| `TestRunActor_ResumeRunDispatchesAnsweredWaitingHumanWorker` | `run_test.go` 约 L7220 | immediate → `Immediate: true` |
| `TestRunActor_PauseAndResumeResumeAtNextPendingAfterStep` | `run_actor_test.go` 约 L1039 | planned → `{}`，仍期望 `PAUSING`（有在途 after 步骤） |
| `TestRunActor_AfterStepResultDropsStaleEpoch` | `run_actor_test.go` 约 L1104 | immediate → `Immediate: true` |
| `TestRunActor_AfterActionQueuedLeaseIsReleasedOnImmediatePause` | `after_taints_test.go` 约 L255 | 保留名字；immediate → `Immediate: true` |
| `TestRunActor_SerializedWorkerPlannedPauseSettlesBetweenSlices` | `serialized_worker_repair_test.go` 约 L219 | planned → `{}`；其余断言不变 |
| `TestRunActor_DeletingRunRejectsRestartPaths` | `async_delete_test.go` 约 L220 | planned → `{}` |
| `TestRunActor_WakeFailedNodeHonoursManualPause` | `real_node_wakeup_test.go` 约 L281 | planned → `{}`；该用例经真实 `NodeActor` rig（约 L325、L486）调用 `PauseNode`：把其中 `node.PauseNodeReq{Mode:"planned"}` 去掉 `Mode`，并按 `162` 的新语义调整断言 |
| `TestIntegration_AfterChain_PauseResume`（`integration` 构建标签） | `run_integration_test.go` 约 L1408 | planned → `{}`，保持期望 `PAUSING` |

迁移后先 `go vet ./internal/actor/run/...` 确认编译，再逐个跑 `go test ./internal/actor/run -run <TestName> -count=1`。

### 3.7 其他包的最小编译适配（只让编译通过，语义留给 `166`）

先执行 `Select-String -Path internal,cmd -Recurse -Include *.go -Pattern 'PauseRunReq|\.Mode\b'` 找全部构造点**与字段读写点**（字段读写比字面量更容易漏）。调研确认的清单：

- `internal/server/handlers.go` `handlePauseRun`（约 L989–1020）：它目前 `var req run.PauseRunReq` 后读写 `req.Mode`（L1000–1010）。`run.PauseRunReq.Mode` 删除后必须改成：声明局部结构 `var body struct{ Mode string `json:"mode"`; Reason string `json:"reason"` }` 解码请求体与 `?mode=` 查询参数，保持原有 mode 默认值与校验文案不变，最后构造 `run.PauseRunReq{Reason: body.Reason, Immediate: mode == "immediate"}`（**过渡适配**，`166` 会重写整个处理器）；
- `internal/server/mcp_write_port.go` 约 L198：`&run.PauseRunReq{Mode: mode}` → `&run.PauseRunReq{Immediate: mode == "immediate"}`；
- `internal/server/server_test.go` `memBackend.PauseRun`（约 L215–237，L223–224 读 `req.Mode`、L228 `if mode == "immediate"`）：改为 `mode := "planned"; if req != nil && req.Immediate { mode = "immediate" }`，其余记录格式 `runID+":"+mode` 不变，使 L1112–1127 的既有断言（`run-sens:immediate`、`run-sens:planned`）继续成立；
- `internal/uidemo/backend.go`（约 L205，`_ *run.PauseRunReq`，不读字段）、`internal/server/state_cache*.go`（只透传）无需改；
- `internal/actor/run/run_actor.go` 约 L5305–5312 的 `req.Mode` 读取由 §3.2 重写覆盖。

测试里依赖 `Mode` 的断言保持字符串比较不变（它们比较的是 REST/MCP 层收到的 `mode` 文本，那一层本分片不动）。

### 3.8 TDD 测试清单（`internal/actor/run/pause_single_test.go`；harness 复用 `run_test.go` / `real_node_wakeup_test.go` 的 `newHarness`/`runClient`/fake `NodeController`、`MergeController`）

| 测试名 | 断言 |
| :--- | :--- |
| `TestPauseRun_NoInFlightGoesStraightToPaused` | 仅 `PENDING` 节点 → `PauseRun{}` → `PAUSED`，`NodeController.PauseNode` 零调用 |
| `TestPauseRun_RunningWorkerGetsCooperativeRequestAndRunGoesPausing` | 一个 RUNNING worker → `PAUSING`；fake `NodeController` 收到 1 次 `PauseNode`，`Force==false` |
| `TestPauseRun_QueuedSlotWorkerPausedImmediately` | `QUEUED_SLOT` worker 的 `PauseNode` 响应 `PAUSED` → run 记录该节点为 `PAUSED`，run 直接 `PAUSED` |
| `TestPauseRun_ImmediateForcesEverything` | `Immediate:true`：RUNNING worker 收到 `Force==true`；有 `EnqueuedSources` 的 merge 节点触发 `CancelByRun`（`Reason=="pause:force"`）；run 为 `PAUSED` |
| `TestPauseRun_ImmediateUpgradesPausing` | 先 `PauseRun{}` 进入 `PAUSING`，再 `PauseRun{Immediate:true}` → 节点收到 `Force==true`，run 为 `PAUSED` |
| `TestPauseRun_NonForceDoesNotCancelMergeTickets` | 有 `Enqueued` 候选的 merge 节点 + `PauseRun{}` → `CancelByRun` 零调用，run 为 `PAUSING` |
| `TestPauseRun_PositiveGraceStoresDeadline` | `GraceSeconds=30` + 注入 `Clock` → `PauseGraceDeadline == now+30s`；再次 `PauseRun{}`（无参数）不清除；再次 `GraceSeconds=60` 覆盖为 `now'+60s` |
| `TestPauseRun_InvalidGraceAndImmediateRejected` | `GraceSeconds=-1` 与 `GraceSeconds=0` → `ErrCodeInvalidInput`，文案 `invalid grace_seconds %d (must be > 0)`；`Immediate:true` 且 `GraceSeconds=30` → `ErrCodeInvalidInput`，文案 `immediate and grace_seconds are mutually exclusive`；状态均不变 |
| `TestPauseRun_FreshPauseClearsStaleDeadline` | 构造 `PauseGraceDeadline` 为过去时间且 run 为 `RUNNING`（模拟上一轮暂停残留）→ `PauseRun{}`（无 grace）后 `PauseGraceDeadline` 为零值 |
| `TestPauseRun_ReenteringPausingKeepsDeadline` | `PauseRun{GraceSeconds: 30}` 后（run 为 `PAUSING`）再 `PauseRun{}` → 截止时间不变 |
| `TestPauseRun_SkipsHostsWithIncompleteAfterChain` | 自身已 `SUCCEEDED` 但 after 链未完、在 run 记录里仍为 `RUNNING` 的 worker 宿主 → `NodeController.PauseNode` 零调用 |
| `TestPauseRun_NonForceSettlesWhenOnlyQueuedNodesRemain` | 仅有 `QUEUED_SLOT` worker 的 run，`PauseRun{}` 返回体与持久化状态均为 `PAUSED`（不依赖后续 reconcile tick） |
| `TestPauseRun_IsIdempotent` | 连续两次 `PauseRun{}`：状态相同、无错误 |
| `TestPauseRun_NodeHandInSettlesRunPaused` | `PauseRun{}` 后向 run 投递该节点的 `node.StatusPaused` 事件 → `PAUSED`（验证既有收敛点仍工作） |
| `TestPauseRun_RejectsDeletingAndTerminal` | 保留旧拒绝行为（`ErrCodeConflict`） |

### 3.9 验证与提交

```powershell
gofmt -w internal
go vet ./...
go test ./internal/actor/run/... ./internal/server/... ./internal/mcpserver/... ./internal/cli/... -count=1
go test ./... -count=1
git diff --name-only HEAD | Select-String -Pattern 'contracts/actors|internal/actor/gen/(merge|registry)|verification/tla|wontonsched'
```

最后一条默认预期无输出；若有输出，按 [设计文档 §6.1](./cooperative-pause-design.md) 评估处理（允许修改，但须重跑 TLC 并单独成片）。全绿后原子 `git commit` & `git push`，再进入 `164`。
