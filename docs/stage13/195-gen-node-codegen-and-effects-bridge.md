# 分片 195：生成 `internal/actor/gen/node` Go 状态机与外层 `effects.go` / `logic.go` 桥接

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md)、[node-actor-formal-verification-design.md](./node-actor-formal-verification-design.md) 以及 [129c-gen-merge-actor-cutover-and-lease-leak-fix.md](../stage9/129c-gen-merge-actor-cutover-and-lease-leak-fix.md)。
> **参考样例**：直接对照 [internal/actor/gen/merge/effects.go](file:///d:/project/sofa/internal/actor/gen/merge/effects.go) 与 [internal/actor/gen/merge/logic.go](file:///d:/project/sofa/internal/actor/gen/merge/logic.go)。
> **前置依赖**：`193`、`194`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 运行 `sofa-spec-gen` 将 `contracts/actors/node_spec.go` 编译生成 `internal/actor/gen/node/domain_iface.gen.go` 与 `internal/actor/gen/node/node_actor.gen.go`；
  2. 新建 `internal/actor/gen/node/types.go`（与老包共享的默认常量，如 `ActorType`、`DefaultSlotRetryReminderName`、`DefaultEventAckReminderName`、`DefaultClaimReleaseRetryReminderName` 及 `coalesced*Resp` 辅助函数）；
  3. 新建 `internal/actor/gen/node/effects.go`：实现外层并发安全瞬态交接表 `nodeStaging`、`nodeEffects`（实现 `NodeEffects` 的 4 个锁外副作用方法）、Dapr 默认客户端适配器（`daprConfigResolver`、`daprSlotManager`、`daprWorkerDispatcher`、`daprRunNotifier`、`daprReminderScheduler`）、`TransformOutgoing` 与 `Fallback.DeliverOutbox` 同步回退；
  4. 新建 `internal/actor/gen/node/logic.go`：实现 `nodeLogicAdapter`（实现生成的 `NodeDomainLogic` 接口），将外层 `nodeStaging` 中的瞬态数据作为纯值参数喂给 `internal/actor/gen/node/domain` 纯函数；
  5. 编写针对 `TryDispatch` / `LaunchClaimed` / `SweepReleases` 三阶段状态机流转的基础单元测试 `dispatch_test.go`。
- **严禁触碰的禁区**：
  - **严禁手改** `domain_iface.gen.go` 与 `node_actor.gen.go`；
  - **严禁**把 `sync.Mutex` 或 `nodeStaging` 放进 `internal/actor/gen/node/domain`（必须留在外层 `package node`）；
  - **本分片暂不编写** 30 个 Dapr 业务外观方法（留给 `196` 和 `197`），也**不切换** `server_cmd.go`。

---

## 2. 保姆级实现细节（逐项对照，零猜测）

### 2.1 运行代码生成命令

```powershell
go run ./cmd/sofa-spec-gen `
  --spec contracts/actors/node_spec.go `
  --go-out internal/actor/gen/node `
  --tla-out verification/tla/generated
```

生成后确认 `internal/actor/gen/node/domain_iface.gen.go` 与 `internal/actor/gen/node/node_actor.gen.go` 存在，且 `verification/tla/generated/Node.{tla,cfg}` 无意外 diff。

### 2.2 外层瞬态交接表 `nodeStaging`（`internal/actor/gen/node/effects.go`）

`nodeStaging` 必须用 `sync.Mutex` 保护，存放 4 类**绝不落盘到 Dapr 状态库**的瞬态上下文：
1. **锁外解析的明文凭据**（`credsByClaim map[string]stagedCreds`）：
   - `ClaimSlot(claimKey)` 锁外执行 `ConfigResolver.ResolveForNode` 后写入；
   - `LaunchWorker(claimKey)` 执行 `LoadAndDelete(claimKey)` 消费；
   - **崩溃自愈兜底**：若进程重启后处于 `CLAIMED` 态被 Reminder 唤醒、`credsByClaim` 中没有缓存，则 `LaunchWorker` 自动按当前 `NodeDomain.Dispatch` 重新调用一次 `ConfigResolver.ResolveForNode`，确保重启不丢凭据！
2. **获批槽位租约详情**（`claimRespByKey map[string]*registry.ClaimSlotResp`）：
   - `ClaimSlot(claimKey)` 成功后存入；
   - `nodeLogicAdapter.CommitClaimed(claimKey)` 在 `a.turnMu` 锁内 `LoadAndDelete` 取出并传给 `domain.ApplyClaimed` 持久化；
   - `prepFaultByKey map[string]string`：记录配置解析失败/缺失密钥错误原因。
3. **单次业务入参暂存**（`pendingReq` / `pendingResp`）：
   - 供 `196` 中 `StartOrResume` / `PauseNode` / `ReportNodeOutcome` / `AdvanceForRework` / `ResetForRerun` / `SubmitDecision` 等外观层把富结构体参数（及预卸载的 `DecisionWidgetRef`）安全传递给 `nodeLogicAdapter`，并在同一回合内取回富结构体响应与待出锁执行的 best-effort `AbortNode`/`PauseNode` 参数。
4. **注意锁外映射真实 `LeaseKey`**：
   - `ctrl.NextClaim` / `ctrl.ActiveClaim` 在生产运行时直接写入真实确定性 `leaseKey = fmt.Sprintf("%s/%s/e%d", runID, nodeAddr, epoch)`（或同 epoch 重试时附带尝试号 `:aN` 避免复用已进入 `PendingReleases` 的 key），`TLA+` 模型中才抽象为 `{c1, c2}`。

### 2.3 `nodeEffects` 四个副作用算子的精确行为

1. **`ClaimSlot(claimKey string) (NodeClaimOutcome, error)`**：
   - 快照读取 `dom.Dispatch`、`ctrl.CurrentEpoch`、`dom.RunID`、`dom.NodeAddr`；
   - 若需要受管密钥：调用 `configResolver.ResolveForNode`，失败/缺键存入 `prepFaultByKey[claimKey]` 并返回 `(NodeClaimPrepFault, nil)`；
   - 若 `slotManager == nil`：存入 `prepFaultByKey[claimKey]` 并返回 `(NodeClaimPrepFault, nil)`；
   - 调用 `slotManager.ClaimSlot`（严格透传 `RequiredArch`、`RequireHostSandbox`、`MilliCPU`、`MemoryBytes`、`RequestedDevices`、`Constraints`、`Affinities`、`Tolerations`、`TaskKind: registry.TaskKindWorker`，1:1 对齐老包 `L3243-L3268`）；
   - 未获批或报错返回 `(NodeClaimSaturated, nil)`；获批存入 `claimRespByKey[claimKey]` 返回 `(NodeClaimGranted, nil)`。
2. **`LaunchWorker(claimKey string) (NodeLaunchOutcome, error)`**：
   - 若 `workerDispatcher == nil` 返回 `(NodeLaunchNoDispatcher, nil)`；
   - 从 `nodeStaging` 取出明文凭据（缺失则自动重调 `ConfigResolver`）与 `presignedGetURLs`，构造 `daemon.StartNodeRequest`；
   - 调用 `workerDispatcher.StartNode(stepCtx, appID, startReq)`；
   - 成功返回 `(NodeLaunchAccepted, nil)`；
   - 明确拒绝（`startErr == nil && !startResp.Accepted`）：顺带 best-effort 调用 `ReportSuspect`，返回 `(NodeLaunchRejected, nil)`；
   - RPC 错误（`startErr != nil`，Daemon 可能已启动）：顺带 best-effort 调用 `ReportSuspect` + `AbortNode`，返回 `(NodeLaunchUnknownRPC, nil)`。
3. **`ReleaseClaim(claimKey string) (NodeReleaseOutcome, error)`**：
   - 调用 `slotManager.ReleaseSlot(stepCtx, &registry.ReleaseSlotReq{LeaseKey: claimKey})`；
   - `err == nil` 返回 `(NodeReleaseFreed, nil)`；
   - 瞬态错误返回 `(NodeReleaseRetained, nil)`（**严禁返回非 nil `error` 导致生成代码跳过状态机补偿分支**）。
4. **`ReportSuspect(claimKey string) (SuspectOutcome, error)`**：调用 `slotManager.ReportSuspect`。

### 2.4 `TransformOutgoing` 与 `Fallback.DeliverOutbox`（兼容异步 Relay 与同步单测）

- **`TransformOutgoing`**：
  - 当 `env.TargetMethod == "OnNodeEvent"`：从 `dom.PendingEventPayloads[env.CorrelationID]` 取出 `nodetypes.NodeEventNotification` 序列化至 `env.Payload`；
  - 当 `env.TargetMethod == "RegisterManagedBranch"`：从 `dom.PendingBranchPayloads[env.CorrelationID]` 取出 `nodetypes.RegisterManagedBranchReq` 序列化至 `env.Payload`。
- **`Fallback.DeliverOutbox`**（无 `RelayPublisher` 时自动接管）：
  - 当 `env.TargetMethod == "RegisterManagedBranch"`：反序列化后调 `runNotifier.RegisterManagedBranch(stepCtx, req)`，成功返回 `protocol.AckAccepted`，失败返回 `protocol.AckRetryableError`；
  - 当 `env.TargetMethod == "OnNodeEvent"`：反序列化后调 `runNotifier.NotifyNodeEvent(stepCtx, ev)`，直接返回其 `protocol.AckVerdict`。

---

## 3. 精确修改文件清单

| 操作 | 相对路径 | 职责说明 |
| :---: | :--- | :--- |
| Generate | `internal/actor/gen/node/domain_iface.gen.go`<br/>`internal/actor/gen/node/node_actor.gen.go` | `sofa-spec-gen` 生成的领域/副作用接口与状态机主体 |
| Create | `internal/actor/gen/node/types.go` | 常量、配置辅助与 `coalesced*Resp` |
| Create | `internal/actor/gen/node/effects.go` | `nodeStaging`、`nodeEffects`、Dapr 适配器、`TransformOutgoing`、`Fallback.DeliverOutbox` |
| Create | `internal/actor/gen/node/logic.go` | `nodeLogicAdapter`（桥接 `nodeStaging` 与 `domain` 纯函数） |
| Create | `internal/actor/gen/node/dispatch_test.go` | 三阶段 `TryDispatch`→`LaunchClaimed`→`SweepReleases` 闭环单测（含崩溃重启 `CLAIMED` 凭据自愈测试） |

---

## 4. 逐条验收命令（全部绿灯方可提交）

```powershell
# 1. hookspurity 仍为 0 告警
go run ./cmd/hookspurity ./internal/actor/...

# 2. 新生成包编译与基础派发单测（含 -race）
go test -race -count=1 ./internal/actor/gen/node/...

# 3. 校验 TLA+ 产物与 lock 文件未被破坏
go run ./cmd/sofa-spec-gen --spec contracts/actors/node_spec.go --tla-out verification/tla/generated --check-lock

# 4. 全仓质量检查
go run scripts/check-go-quality.go
```
