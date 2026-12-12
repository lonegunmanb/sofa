# 分片 194：纯函数领域核心 `internal/actor/gen/node/domain`（`hookspurity` 零告警）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [node-actor-formal-verification-design.md](./node-actor-formal-verification-design.md)。
> **参考样例**：直接对照 [internal/actor/gen/merge/domain](file:///d:/project/sofa/internal/actor/gen/merge/domain) 与 [internal/actor/gen/registry/domain](file:///d:/project/sofa/internal/actor/gen/registry/domain) 的纯函数写法。
> **前置依赖**：`193`（`contracts/actors/node_spec.go` 已定稿）。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 新建纯函数包 `internal/actor/gen/node/domain`（`package domain`），承载原 `internal/actor/node/actor.go` 中 `persistedNodeState` 的全部持久化领域数据（`NodeDomain` + 深拷贝 `Clone() NodeDomain`）以及全部无 I/O 状态转移纯函数；
  2. 为 `domain` 包编写高覆盖率纯单元测试（`logic_test.go`），覆盖全部 13 类核心业务转移与辅助域转移（Rework 基线裁剪、Checkpoints 截断、DecisionCard 创建/失效/回答、Arbitration 决策流转、Conversation 时间线单调递增、Interjection 入队与按角色排空、MigrationStart 首写胜出、本地分支登记）；
  3. 确保 `go run ./cmd/hookspurity ./internal/actor/...` **0 告警通过**。
- **严禁触碰的禁区**：
  - **严禁**在 `internal/actor/gen/node/domain` 中导入 `sync`、`net`、`net/http`、`os`、`io`、`context`、`github.com/dapr/...` 或调用 `time.Now()` / `uuid.New()`（时间 `now time.Time` 与新 ID `newID string` 必须全部作为函数参数从外层传入！）；
  - **严禁**定义持有 `map`/指针/函数字段的“服务结构体”接收者（触发 `HP005`）——统一使用包级纯函数或值接收者 `NodeDomain` 方法；
  - **严禁修改**老包 `internal/actor/node/**`、`contracts/actors/node_spec.go` 或 `verification/tla/**`。

---

## 2. 保姆级文件与数据结构设计

### 2.1 `internal/actor/gen/node/domain/state.go`

- 定义 `RegisteredBranchEntry`（与老包 `registeredBranchEntry` JSON 字段 1:1 对齐）。
- 定义 `NodeDomain`（承载所有不属于 `NodeCtrl` 的持久化字段；**字段 JSON tag 与语义严格对齐 `internal/actor/node/actor.go:53-110`**）：
  - `RunID`, `NodeAddr`
  - `LeaseID`, `LeaseKey`, `WorkerProcessID`, `WorkerAppID`, `AllocatedDevices []string`
  - `Dispatch *nodetypes.DispatchSpec`
  - `MigrationStartSHA string`, `MigrationStartEpoch uint64`
  - `NextCheckpointSeq uint64`, `Checkpoints []checkpoint.CheckpointRecord`, `PreviousBaselineCheckpoints []checkpoint.CheckpointRecord`
  - `RegisteredCheckpointBranches map[string]RegisteredBranchEntry`, `RegisteredWorkBranches map[string]RegisteredBranchEntry`
  - `PendingInterjections []session.HumanInterjection`, `InterjectionLog []nodetypes.InterjectionRecord`
  - `QCLedgerSnapshot []byte`
  - `DecisionCards []nodetypes.DecisionCard`
  - `Outcome *runner.NodeOutcome`, `LastError string`
  - `PendingEventPayloads map[string]nodetypes.NodeEventNotification`（按 `correlationID` 索引，供外层 `TransformOutgoing` 序列化出 `OnNodeEvent` 载荷并在投递确认后清理）
  - `PendingBranchPayloads map[string]nodetypes.RegisterManagedBranchReq`（按 `correlationID` 索引，供外层 `TransformOutgoing` 序列化出 `RegisterManagedBranch` 载荷）
  - `AfterSteps []nodetypes.AfterStepRecord`
  - `NextTimelineSeq uint64`, `Conversation []session.ConversationEntry`, `PendingUnrepliedHumanCount int`
  - `ReusedFrom *nodetypes.ReusedNodeOrigin`
  - `PendingArbitrationDirective *runner.ArbitrationResumeDirective`, `ArbitrationCompleted bool`
- 实现 `NewNodeDomain(runID, nodeAddr string) NodeDomain` 与完整深拷贝 **`(d NodeDomain) Clone() NodeDomain`**（所有 slice、map、指针字段全部独立克隆，避免 `actorrt.CloneDomain` 回退到低效 JSON 往返）。

### 2.2 `internal/actor/gen/node/domain/logic.go`（核心协议纯转移函数）

从老包 `internal/actor/node/actor.go` 逐段搬运并剥离 `a.clock()` / `uuid.NewString()` 为显式纯值参数：
1. `ApplyStartOrResume(dom *NodeDomain, epoch uint64, req *nodetypes.StartOrResumeReq) (changed bool)`：合并 `DispatchSpec`，清理 `LastError` 与旧租约信息。
2. `ApplyClaimed(dom *NodeDomain, claim *registry.ClaimSlotResp)`：写入 `LeaseID`/`LeaseKey`/`WorkerProcessID`/`WorkerAppID`/`AllocatedDevices`、`LastError = ""`。
3. `ApplyRunning(dom *NodeDomain, epoch uint64, correlationID string, notifyRun bool, now time.Time)`：按需写入 `PendingEventPayloads[correlationID]`。
4. `ApplyPrepFault(dom *NodeDomain, epoch uint64, correlationID, reason string, now time.Time)`：清空租约、写入 `LastError` 与 `StatusFailed` 事件载荷。
5. `ApplySettlePauseFromPending(dom *NodeDomain, epoch uint64, correlationID, reason string, now time.Time)`：清空租约、写入 `StatusPaused` 事件载荷。
6. `ApplyFallbackToQueued(dom *NodeDomain, epoch uint64, reason string)`：清空租约、更新 `LastError`。
7. `ApplyWorkerDead(dom *NodeDomain, epoch uint64, pausePending bool, correlationID, reason string, now time.Time)`：
   - 保留 `PendingArbitrationDirective`（崩溃重试必须重放人类仲裁决定！）；
   - 清空租约，按 `pausePending` 写入 `StatusPaused` 或 `StatusQueuedSlot` 事件载荷。
8. `ApplyPauseNode(dom *NodeDomain, epoch uint64, force bool, reason, correlationID string, now time.Time)`：记录 `LastError`、按需清空租约并写入 `StatusPaused` 事件载荷。
9. `ApplyReportOutcome(dom *NodeDomain, epoch uint64, req *daemon.NodeOutcomeReport, widget *nodetypes.DecisionWidgetRef, cardID, correlationID string, now time.Time) (*nodetypes.DecisionCard, error)`：
   - 完整实现 `SUCCEEDED`、`PAUSED`（协作暂停交卷）、`WAITING_HUMAN`（创建 `DecisionCard` + 记录时间线 `ConversationKindDecisionRequest` + 处理 `duo_review` 仲裁卡标记）、`FALLBACK_TRIGGERED`、`FAILED`、`Aborted` 分支；
   - 清理 `PendingArbitrationDirective`（终态/新暂停时）；写入 `PendingEventPayloads[correlationID]`。
10. `ApplyAdvanceForRework(dom *NodeDomain, epoch uint64, req *nodetypes.AdvanceForReworkReq, interjectionID string, now time.Time)`：
    - 完整实现 `applyReworkBaseline`（相同 `BaseSHA` 仅重置 QC 仲裁标志；`BaseSHA` 变化时归档至 `PreviousBaselineCheckpoints` 并截断至最多 `5` 条；`ClearCheckpoints` 清空）；
    - 清空 `MigrationStartSHA`/`MigrationStartEpoch`、租约、`Outcome`、`LastError`、`PendingArbitrationDirective`、`ArbitrationCompleted`，失效 pending 决策卡，追加 rework 插话与时间线条目。
11. `ApplyResetForRerun(dom *NodeDomain, epoch uint64, req *nodetypes.ResetForRerunReq, now time.Time)`：
    - 清空 checkpoints、QC ledger、`Outcome`、`LastError`、`ReusedFrom`、仲裁指令，按 `ClearConversation` 归档对话或追加 rerun divider，追加 operator reason。
12. `ApplySeedReused(dom *NodeDomain, actorRunID, actorNodeAddr string, req *nodetypes.SeedReusedNodeReq, resultJSON json.RawMessage)`：填充 `Outcome` 与 `ReusedFrom`。
13. `ApplyRaiseTrapDecision` & `ApplySubmitDecision` & `ApplyEnqueueInterjection`：完整对齐老包第 1674–2023 行与第 2772–2898 行语义（含 `approve_e2` 快速成功路径、`adopt_expert1`/`adopt_expert2`/`clarify_and_rework` 仲裁指令构造、以及 `WAITING_HUMAN`/`FAILED` 智能唤醒判断）。

### 2.3 `internal/actor/gen/node/domain/aux_logic.go`（非协议辅助纯函数）
1. 对话板与插话：`ApplyPostBoardMessage`、`ProjectConversation`、`ApplyBootstrapSessionContext`、`ApplyDrainInterjections`、`HasPendingInterjectionForRole`；
2. 检查点与迁移基线：`ApplyBeginCheckpoint`、`ApplyAppendFinalSHA`、`ApplyCompleteCheckpoint`、`ProjectCheckpoints`、`ApplyBindMigrationStart`；
3. 本地托管分支与账本：`ValidateLocalManagedBranch`、`RecordRegisteredBranch`、`CollectRegisteredBranches`、`ApplyRecordAfterSteps`、`ApplySaveQCLedgerSnapshot`。

---

## 3. 精确修改文件清单

| 操作 | 相对路径 | 职责说明 |
| :---: | :--- | :--- |
| Create | `internal/actor/gen/node/domain/state.go` | `NodeDomain` 结构体、`NewNodeDomain` 与深拷贝 `Clone()` |
| Create | `internal/actor/gen/node/domain/logic.go` | 核心协议 13 类纯状态转移函数 |
| Create | `internal/actor/gen/node/domain/aux_logic.go` | 检查点、对话板、插话排空、分支登记、账本纯函数 |
| Create | `internal/actor/gen/node/domain/logic_test.go` | 全覆盖纯单元测试（含 `Clone()` 深度隔离断言） |

---

## 4. 逐条验收命令（全部绿灯方可提交）

```powershell
# 1. 领域纯净性门禁（必须 0 告警！）
go run ./cmd/hookspurity ./internal/actor/...

# 2. 纯领域单测 + 竞态检测
go test -race -count=1 ./internal/actor/gen/node/domain/...

# 3. 全仓静态质量检查
go run scripts/check-go-quality.go
```
