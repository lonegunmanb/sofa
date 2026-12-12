# 分片 196：核心协议 Dapr RPC 外观层 `actor.go` 与 9 处泄漏专项回归

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [node-actor-formal-verification-design.md](./node-actor-formal-verification-design.md)。
> **参考样例**：直接对照 [internal/actor/gen/merge/actor.go](file:///d:/project/sofa/internal/actor/gen/merge/actor.go) 的构造器、`SetStateManager`、`ReminderCall` 与 RPC 外观写法。
> **前置依赖**：`195`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 新建 `internal/actor/gen/node/actor.go`，实现 1:1 对齐老包 `internal/actor/node.Options` 的 `Options` 与 `NewNodeActor(opts Options) *NodeActor`、`SetStateManager`、`ReminderCall`；
  2. 实现全部 **13 个核心协议 Dapr RPC 外观方法**（将富结构体请求做参数校验、通过 `nodeStaging` 交接并调用生成的确定性状态机动作，最后在锁外执行 best-effort `AbortNode`/`PauseNode` 尾钩子）；
  3. 新建 `internal/actor/gen/node/lease_leak_and_pause_test.go`，逐一验证设计文档中列出的 **L1–L9 全部 9 处历史 `ReleaseSlot` 吞错泄漏路径**，以及 **协作暂停 `PausePending` × `OnWorkerDead` × `ReportNodeOutcome` 竞态**、**多实例延迟 `SetID`**、**Outbox 连续消费无 MessageID 碰撞**。
- **严禁触碰的禁区**：
  - **严禁**把 17 个非协议辅助 RPC 塞进本分片（留给 `197`）；
  - **严禁修改**老包 `internal/actor/node/**` 或切换 `server_cmd.go`（留给 `199`）；
  - **严禁**在 `Options` 中删减或改名老包已有的任意字段（确保 `199` 切换宿主时只需改 import 别名）。

---

## 2. 保姆级实现规格

### 2.1 `Options` 与 `NewNodeActor(opts Options)`（1:1 匹配老包）
- 完整镜像 `internal/actor/node.Options` 字段：`ClientProvider`、`ConfigResolver`、`SlotManager`、`WorkerDispatcher`、`RunNotifier`、`ReminderScheduler`、`BlobStore`、`Clock`、`SlotRetryInterval`、`ReminderName`、`RelayPublisher`、`BaseContext`。
- 配置 `actorrt.Config`：
  - `ActorType: nodetypes.ActorType`
  - `Boundary: protocol.BoundaryNodeToRun`
  - `AckReminderName: nodetypes.DefaultEventAckReminderName`
  - `AckRetryPeriod: protocol.DefaultOutboxRetryPeriod`
  - `ActorIDFunc: a.ID`（**绝不能传静态字符串**，避免多实例延迟 `SetID` 串号！）
  - `RelayPublisher: deps.relayPublisher`
  - `HasDaprClient: deps.clientProvider != nil`
  - `TransformOutgoing: deps.transformOutgoing`
  - `Fallback: actorrt.FallbackHandler{DeliverOutbox: deps.deliverOutbox}`

### 2.2 `SetStateManager` 与 `ReminderCall` 必须补齐的 3 项细节
1. `SetStateManager(sm actor.StateManagerContext)`：当 `clientProvider != nil` 且 `c := clientProvider(); c != nil` 时绑定 `daprhost.NewActorStateManager(a.Type(), a.ID(), c)`，否则直接传入 `sm`（供单测使用）。
2. `ReminderCall(reminderName string, raw []byte, dueTime string, period string)`：
   - `reminderName == nodetypes.DefaultEventAckReminderName` → `a.flushOutbox(ctx, a.GetStateManager())`；
   - `reminderName == nodetypes.DefaultClaimReleaseRetryReminderName` → 若 `len(ctrl.PendingReleases) == 0` 注销该 Reminder，否则调用 `a.SweepReleases(ctx, SweepReleasesRequest{})`；
   - `reminderName == "" || reminderName == deps.slotReminderName` → 依次调用 `a.DispatchReminder(ctx, reminderName, raw)` 与 `_, _ = a.LaunchClaimed(ctx, LaunchClaimedRequest{})`（崩溃重启停在 `"CLAIMED"` 态时自动续跑阶段 2，非 `"CLAIMED"` 态首行 `s.Require` 微秒级无副作用早退！）。

### 2.3 13 个核心协议 Dapr RPC 外观清单（签名与老包 100% 字节一致）
1. `StartOrResume(ctx, *nodetypes.StartOrResumeReq) (*nodetypes.StartOrResumeResp, error)`（同步模式下无 `RelayPublisher` 时顺带同步推进 `TryDispatch`→`LaunchClaimed` 返回最终状态，异步模式下立即返回 `QUEUED_SLOT`）
2. `TryDispatch(ctx, *nodetypes.TryDispatchReq) (*nodetypes.TryDispatchResp, error)`（或直接由生成方法暴露相同签名的 Dapr RPC）
3. `OnWorkerDead(ctx, *registry.WorkerDeadNotification) (*nodetypes.OnWorkerDeadResp, error)`
4. `PauseNode(ctx, *nodetypes.PauseNodeReq) (*nodetypes.PauseNodeResp, error)`（出锁后 best-effort 执行 `AbortNode` 或 `PauseNode` daemon RPC，绝不因 daemon RPC 错误回滚已落盘状态）
5. `AdvanceForRework(ctx, *nodetypes.AdvanceForReworkReq) (*nodetypes.AdvanceForReworkResp, error)`（出锁后 best-effort `AbortNode`）
6. `ResetForRerun(ctx, *nodetypes.ResetForRerunReq) (*nodetypes.ResetForRerunResp, error)`（出锁后 best-effort `AbortNode`）
7. `SeedReusedNode(ctx, *nodetypes.SeedReusedNodeReq) (*nodetypes.SeedReusedNodeResp, error)`
8. `ReportNodeOutcome(ctx, *daemon.NodeOutcomeReport) (*nodetypes.ReportNodeOutcomeResp, error)`（**先在锁外执行 `prepareDecisionWidget` 卸载大组件，若被 epoch/lease 围栏拒绝则在锁外 `discardDecisionWidget` 清理**）
9. `RaiseTrapDecision(ctx, *nodetypes.RaiseTrapDecisionReq) (*nodetypes.RaiseTrapDecisionResp, error)`
10. `SubmitDecision(ctx, *nodetypes.SubmitDecisionReq) (*nodetypes.SubmitDecisionResp, error)`
11. `EnqueueInterjection(ctx, *nodetypes.EnqueueInterjectionReq) (*nodetypes.EnqueueInterjectionResp, error)`
12. `GetState(ctx, *nodetypes.GetNodeStateReq) (*nodetypes.GetNodeStateResp, error)`（允许 `req == nil`）
13. `AckOutbox(ctx, *protocol.AckOutboxReq) (*protocol.AckOutboxResp, error)`（由生成代码直接提供！）

### 2.4 `lease_leak_and_pause_test.go` 必测矩阵（缺一不可）
- **9 处泄漏路径专项测试**（注入第 1 次 `ReleaseSlot` 返回 transient error、第 2 次成功的 mock `SlotManager`）：
  - L1–L5：`ClaimSlot` 成功后并发 `PauseNode(Force=true)` / `PausePending` / `ResetForRerun` / `AdvanceForRework`，验证 `claimKey` 进入 `PendingReleases` 并在 `SweepReleases` 重试后最终释放；
  - L6：`workerDispatcher == nil` 路径，验证 `claimKey` 进入 `PendingReleases` 并最终释放；
  - L7：`StartNode` 返回拒绝与 RPC 超时两条路径，验证 `claimKey` 进入 `PendingReleases` 并最终释放（且超时路径 `Epoch++`）；
  - L8–L9：`ReportNodeOutcome` 的 `Aborted=true` 与非 `RUNNING` 态收到 `runner.StatusPaused` 路径，验证 `claimKey` 进入 `PendingReleases` 并最终释放。
- **协作暂停竞态测试**：`RUNNING` → `PauseNode(Force=false)`（`PausePending=true, ManualPaused=false`）分别与 ① `ReportNodeOutcome(Paused)`、② `OnWorkerDead`、③ `PauseNode(Force=true)` 交错，验证全部收敛至 `PAUSED` 且无租约残留。
- **多实例延迟 `SetID` 测试** & **Outbox 连续发射/确认无 MessageID 碰撞测试**。

---

## 3. 精确修改文件清单

| 操作 | 相对路径 | 职责说明 |
| :---: | :--- | :--- |
| Create | `internal/actor/gen/node/actor.go` | `Options`、`NewNodeActor`、`SetStateManager`、`ReminderCall` 与 13 个核心协议 RPC 外观 |
| Create | `internal/actor/gen/node/lease_leak_and_pause_test.go` | L1–L9 泄漏回归、协作暂停竞态、延迟 `SetID` 与 Outbox 连续消费测试 |

---

## 4. 逐条验收命令（全部绿灯方可提交）

```powershell
go run ./cmd/hookspurity ./internal/actor/...
go test -race -count=1 ./internal/actor/gen/node/...
go run scripts/check-go-quality.go
```
