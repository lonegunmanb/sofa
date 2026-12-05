# sofa 控制面 Actor 异步消息解耦、短回合状态机与无锁读取投影架构设计规范

> **文档状态**：经三轮全仓源码交叉审计与二次纠偏定稿（Stage 7 控制面可靠性与低延迟专项）
> **覆盖范围**：`internal/protocol/`、`internal/actor/relay/`、`internal/actor/{merge,node,registry,run}/`、`internal/server/`、`internal/cli/`
> **微切片范围**：`106`–`112`（含 `108b`，共 **8 个**独立可测的保姆级微切片，每个切片严格限制在 3～6 个核心文件）

---

## 1. 背景与全仓 Actor 通信问题深度审计

### 1.1 核心误区：`a.mu.Unlock()` 幻觉 vs. Dapr 外层 Turn-Based Lock

在 Dapr Actor 运行时中，**每个 `(ActorType, ActorID)` 实例默认是严格单线程非重入（Turn-Based Concurrency）的**。这把锁由 `daprd` Sidecar 在调用 `sofa` 内部 HTTP 回调端口（`/actors/{type}/{id}/method/{method}` 或 `/method/remind/{name}`）**之前**加锁，直到整个 Go 方法返回 HTTP 响应后才释放。

现有代码普遍误以为只要在 Go 方法内部调用 `a.mu.Unlock()` 再发起跨 Actor RPC、Git 网络操作或 Worker 守护进程调用，就不会阻塞当前 Actor。**事实上，只要外层 Go 函数尚未 `return`，Dapr Sidecar 就会一直持有该 Actor 实例的 Turn Lock**：

1. **读请求饥饿（Head-of-Line Blocking）**：即便 `076a` 在 `RunActor.GetRunState` 中引入了无锁原子指针 `lastSnapshot`，外部 `sofa runs get` 或 Web UI `GET /api/v1/runs/{id}` 请求也会被 `daprd` 拦在 Go 方法入口之外排队，根本无法触达 `lastSnapshot`。
2. **跨 Actor 同步环路死锁（A → B → A）**：只要 Actor A 在自己的 Turn（含 `ReminderCall`）内同步调用 Actor B，而 Actor B 又直接或间接调用 Actor A，就会精准死锁满 `DefaultStepRPCTimeout`（30 秒）；若双端超时相同，发送方发件箱收不到回执便无限期每 5 秒重入死锁。
3. **裸 Goroutine 越权篡改 Actor 状态**：部分代码（如 `after_chain.go`、`after_chain_poll.go`、`run_actor.go` 的 `reconcileWake`）直接 `go a.Method(...)`，绕过了 Dapr 的单激活与串行回合边界。

### 1.2 全仓现存 6 大通信与状态机隐患清单

| 编号 | 隐患类别 | 具体代码位置 | 触发后果与严重度 |
| :--- | :--- | :--- | :--- |
| **H0** | **`RunActor` 同步反查 `MergeActor.GetMergeState`（Issue #16）** | `OnMergeCandidateResult`（`run_actor.go:4102`）<br>`Reconcile`（`run_actor.go:1604`） | `MergeActor` 持自身锁回调 `RunActor` 时，`RunActor` 同步反查 `MergeActor.GetMergeState` 精准死锁 30 秒并永久重试，连历史 `SUCCEEDED` Run 也被锁死。 |
| **H1** | **发送方 Turn 内同步投递 Outbox + `TrapAnswer` 发件箱误吞** | `MergeActor.flushPendingAcks`（`merge/actor.go:766`）<br>`NodeActor.flushPendingNodeEventAcks`（`node/actor.go:305`）<br>`upsertPendingEventAck`（`node/actor.go:3537`） | ① `ReminderCall` 在自身 Dapr Turn 内同步等 `RunActor`；<br>② 异步下若前序 `StatusSucceeded` 尚未消账，`upsertPendingEventAck` 会把状态为 `RUNNING` 的 `TrapAnswer` 当普通中间态静默丢弃或互相覆盖！ |
| **H2** | **`RunActor.OnNodeEvent` 残留死锁、两处自返工丢指令与 `after` 持锁 RPC** | `OnNodeEvent`（`run_actor.go:3793-3842`）<br>`routeTrapReworkLocked`（`run_actor.go:7653`）<br>`applyTrapPRClosedAnswerLocked`（`run_actor.go:8071`）<br>`OnAfterStepResult`（`after_chain.go:785, 806`） | ① `ManualPaused == true` 时 `OnNodeEvent` 不提前返回，同步反调 `NodeActor.AdvanceForRework` 触发 30s 死锁；<br>② `trap "human"`（`target == ""` / `"caller"`）与 `trap_pr_closed`（`continue_rework`）自返工均漏写 `rec.FallbackAdvancing`；<br>③ `OnAfterStepResult` 在持有 `a.mu` 期间发起 `NodeActor.RecordAfterSteps` RPC。 |
| **H3** | **派发入口双重持锁长链与两处同步上行 `RegisterManagedBranch`** | `NodeActor.StartOrResume` / `OnWorkerDead` / `SubmitDecision` / `EnqueueInterjection`<br>`MergeActor.EnqueueCandidate` / `OnWorkerDead` / `CancelByRun`<br>`NodeActor.registerManagedBranch`（`node/actor.go:1583`）<br>`MergeActor.tryDispatchNext`（`merge/actor.go:935`） | ① 入站方法在双重 Actor 锁内串联 `ConfigActor`、`ProcessRegistryActor`、`WorkerDaemon`；<br>② `NodeActor` 注册 checkpoint / work 分支与 `MergeActor` 均存在同步上行调用 `RunActor.RegisterManagedBranch`，随时与下行的 `PauseNode` / `ResetForRerun` / `GetState` 形成双向死锁！ |
| **H4** | **`ProcessRegistryActor` 无持久化野协程丢通知 & 全局锁内串行 `Ping`** | `daprDeadNotifier.NotifyWorkerDead`（`registry/actor.go:840`）<br>`ProcessRegistryActor.ReminderCall`（`registry/actor.go:567`） | ① 死亡通知仅靠裸 `go func` 重试 1s，忙或重启即永久丢失；<br>② 单例锁内串行 `Ping` 疑似失联 Worker 拖慢全集群槽位分配。 |
| **H5** | **`RunActor` 锁内阻塞 Git 网络 I/O、裸协程越界自调与读路径争锁** | `resolveBranchBaseSHA`（`git ls-remote`）<br>`publishBaseAnchors`（`git push`）<br>`go a.dispatchAfterStep` / `go a.dispatchTrapPoll` / `go a.Reconcile`<br>`server.handleGetRun -> RunActor.GetRunState` | ① 远端 Git 抖动直接冻结整个 `RunActor` Turn；<br>② 裸 Goroutine 绕过 Dapr 串行边界；<br>③ 高频 CLI / Web UI 查询每次直击 `RunActor` Turn Lock。 |

---

## 2. 目标架构总览：四大核心支柱与幂等保序红线

```mermaid
flowchart TD
    subgraph Client_Server["HTTP / CLI / WebUI 读取与控制层 (internal/server)"]
        CLI["sofa runs get / WebUI"] -->|"O(1) 命中 / singleflight + gen 代数防回填"| Cache["CachingBackend (RunStateCache)"]
        PubSubEvents["Dapr PubSub: sofa.run.events<br/>(锁外发布，不刷 OperatorActor)"] -->|"实时 InvalidateRun"| Cache
    end

    subgraph Tier2["Tier 2: DAG 编排层 (纯短回合 < 15ms)"]
        Run["RunActor<br/>OnNodeEvent / OnMergeCandidateResult / SubmitTrapDecision = 纯状态归约<br/>Reconcile = 仅规划持久化意图 + 5s 受限并发派发"]
    end

    subgraph Bus["无锁异步消息与任务总线 (internal/actor/relay)"]
        ActorBus["Dapr PubSub: sofa.actor.bus<br/>(队首 OutboxEnvelope 投递 + AckOutbox 接力消账)"]
        WakeBus["Dapr PubSub: sofa.actor.wake<br/>(30s 根 ctx 单飞合并唤醒 Reconcile / TryDispatch)"]
        TaskRunner["TaskDispatcher (锁外执行器, 零明文落盘)<br/>Git ls-remote / Anchor Push / After Action / Trap Poll"]
    end

    subgraph Tier1["Tier 1: 执行协调层 (纯短回合 < 10ms, 零上行同步 RPC)"]
        Node["NodeActor<br/>全入口极速落盘 QUEUED_SLOT<br/>本地零 RPC 分支栅栏 + 事件捎带账本"]
        Merge["MergeActor<br/>全入口极速落盘 PENDING<br/>PendingAcks 队首异步投递 (无反向注册)"]
        Reg["ProcessRegistryActor<br/>ProbeNonce 栅栏锁外探测<br/>PendingDeadAcks Outbox"]
    end

    subgraph Tier0["Tier 0: 纯状态叶子层 (< 5ms, 零出站 RPC)"]
        Cfg["ConfigActor"]
        Op["OperatorActor"]
    end

    Cache -.->|"冷未命中 / 节点产物缺失穿透回源"| Run
    Node -->|"1. 队首 Outbox"| ActorBus
    Merge -->|"1. 队首 Outbox"| ActorBus
    Reg -->|"1. 死亡通知 Outbox"| ActorBus
    ActorBus -->|"2. 锁外投递 (5s)"| Run
    ActorBus -->|"2. 锁外投递 OnWorkerDead"| Node
    ActorBus -->|"2. 锁外投递 OnWorkerDead"| Merge
    ActorBus -->|"3. AckOutbox 消账并接力下一条"| Node
    ActorBus -->|"3. AckOutbox 消账并接力下一条"| Merge
    ActorBus -->|"3. AckOutbox 消账"| Reg

    Run -->|"仅传 TokenRef/SSHKeyRef 键名"| TaskRunner
    TaskRunner -->|"锁外解密执行后经 Dapr InvokeActor 回调<br/>OnGitTaskResult / OnAfterStepResult / OnTrapPollResult"| Run

    Run -->|"5s 纯入队/重置短指令"| Node
    Run -->|"5s 纯入队/取消短指令"| Merge
    Node -->|"Wake TryDispatch"| WakeBus
    Merge -->|"Wake TryDispatch"| WakeBus
    Run -->|"Wake Reconcile"| WakeBus
```

### 2.1 支柱一：严格单向 DAG 分层与零上行同步 RPC

1. **物理清零全部自底向上同步跨 Actor RPC**：
   - `MergeActor` 在异步模式下强制要求 `BranchPreRegistered: true`，废除反调 `RunActor.RegisterManagedBranch`；
   - `NodeActor` 通过下发的只读 `ProtectedSources` 与 `git.WorkBranchName` / `git.CheckpointBranchName` 在本地 `< 2ms` 完成分支归属与保护分支裁决（不做 `ckpt_branch` 投机预注册，完美兼容 `checkpoint.Manager.Recover` 使用 `rec.FinalSHA` 恢复且零空 Epoch 污染），通过 `PendingBranchRegs` Outbox 异步补账 + `NodeEventNotification.RegisteredBranches` 同事务原子捎带 + `DeleteRun` 先收齐分支再 `PlanCleanup` 保证账本 100% 完整无遗漏；
   - `RunActor` 删除全部两处同步 `MergeController.GetMergeState` 调用。
2. **纯状态归约器（Pure State Reducer）**：
   - `OnNodeEvent`、`OnMergeCandidateResult`、`SubmitTrapDecision`、`OnAfterStepResult`、`OnTrapPollResult`、`OnGitTaskResult` 在异步模式下只做内存校验、状态归约（含持久化 `FallbackAdvancing`）、一次 `saveStateLocked`，解锁后再发 `sofa.run.events` 与 `WakeReconcile`，`< 10ms` 返回。
3. **全入口受理与执行分离（Fast Intake）**：
   - `NodeActor`（`StartOrResume` / `OnWorkerDead` / `SubmitDecision` / `EnqueueInterjection`）与 `MergeActor`（`EnqueueCandidate` / `ReportCandidateResult` / `OnWorkerDead` / `CancelByRun`）全部只落盘排队态并发 `PublishWake("TryDispatch")` 立即返回。

### 2.2 支柱二：队首接力事务发件箱 + `RelayBus`（`internal/actor/relay`）

- 发送方在自身 Turn 内仅持久化 Outbox 并将**队首 `Outbox[0]`** 非阻塞发布到 `sofa.actor.bus`（配 5s 兜底 Reminder 防 `pubsub.in-memory` 重启丢信号），立即释放自身 Turn Lock；
- `RelayBus` 在锁外投递目标 Actor，收到结算回执（含确定性毒丸错误码消账防死循环）后调发送方 `AckOutbox` 消掉队首并立即接力投递下一条；
- `TopicActorWake` 采用 `RelayBus` 根上下文 + `30s` 超时单飞合并，杜绝请求 `ctx` 取消传染与并发唤醒风暴；测试套件配备 `NewTurnLockedInvoker` 在纯内存单测中精确模拟 Dapr 非重入 Turn Lock。

### 2.3 支柱三：零明文落盘的锁外 `TaskDispatcher` 与零裸协程准则

- `PendingGitOpRecord` **严禁保存解密后的明文凭据**，仅存 `TokenRef` / `SSHKeyRef` 键名，解密严格在锁外 `DefaultTaskDispatcher` 内存中完成；
- `prepareWorkerDispatchLocked` 返回 `(ready bool, err)`，挂起 Git 操作时保持 `StatusPending`（绝不提前置 `StatusQueuedSlot` 僵死，也不让 0-candidate merge 提前 `SUCCEEDED`），支持 `serialized_worker` 异步写回 `InitialBaseSHA`；
- 消灭全部 `go a.Method(...)` 裸 Goroutine，所有回调统一经 Dapr Actor RPC 串行进入。

### 2.4 支柱四：代数防回填 `CachingBackend` 与有序五段式停机（`internal/server`）

- `CachingBackend` 代理 `Backend` 全部 21 个方法，通过 `singleflight`（`WithoutCancel`）+ **per-run 单调递增代数 `gen uint64`** 彻底封死“读旧终态途中发生重跑失效、旧 `SUCCEEDED` 随后回填锁死缓存 30s”的竞态；
- `RunActor` 在锁外对子节点展开/状态/产物变化发送轻量 `sofa.run.events`（不刷 `OperatorActor.UpsertRun`）实时驱动 `ws_hub.go` 失效缓存，配合 `handleGetNode` / `handlePostBoardMessage` / `findArtifactInRun` 未命中目标时自动二次穿透回源，兼顾高命中率与零假 `404`；
- `Server.StopPublic` 确保先停公网入口、排空全部后台任务回调后再停内部 Actor 服务。

### 2.5 至少一次投递（At-Least-Once）下的全链路幂等与保序防重契约

| 消息 / 回调路径 | 去重键 / 单调栅栏（Fencing Key） | 重复或乱序到达时的精确行为 |
| :--- | :--- | :--- |
| **`MergeActor -> RunActor.OnMergeCandidateResult`** | `(MergeEpoch, SourceNodeAddr, SourceEpoch)` + `protocol.MergeTable` | 旧 Epoch 返回 `IgnoredStale: true`；同 Epoch 重复送达命中状态表返回 `AckDuplicateNoOp`（`IncrementReworkCount == false`，不双扣返工预算）；跨 `MergeEpoch` 不误刷 `LatestTargetSHA`。 |
| **`NodeActor -> RunActor.OnNodeEvent`（普通状态）** | `(NodeAddr, Epoch, Status)` + 同 Epoch 单调守卫 | ① `Epoch < CurrentEpoch` 返回 `StaleEpoch: true`；<br>② 相同 `(Epoch, Status)` 命中 `LastAckedEventEpoch/Status` 返回 `Duplicate: true`；<br>③ **精确防倒退且防卡片隐身**：当 `TrapAnswer == nil && Epoch == CurrentEpoch` 时，处于 `{SUCCEEDED, FAILED, FALLBACK_TRIGGERED, WAITING_HUMAN, PAUSED}` 或 `AfterChainResolved` 的节点忽略迟到的 `{QUEUED_SLOT, RUNNING}`（放行 `TrapAnswer != nil` 批准回 `RUNNING` 与 `WAITING_HUMAN -> PAUSED`）。 |
| **`NodeActor -> RunActor.OnNodeEvent`（`TrapAnswer`）** | `(Epoch, TrapAnswer.CardID)` + `LastAckedTrapCardID` | 在 `NodeActor` 发件箱内独立于普通状态入队绝不被吞；在 `RunActor` 按 `CardID` 幂等去重，绝不双扣 `TrapReworkCounts`；确定性非法输入返回错误码消账防毒丸死循环。 |
| **`NodeActor -> RunActor` 分支账本同步** | `(RepoURL, Branch, Epoch)` 单调合并 | `e.Epoch < existing.Epoch` 或完全一致时静默跳过；`OnNodeEvent` 原子捎带 + `DeleteRun` 停机收齐后再 `PlanCleanup`，零冲突零漏删。 |
| **`ProcessRegistryActor` 探测与死亡通知** | `ProbeNonce` + `SnapshotHeartbeated` / `LeaseID` | `ProbeNonce` 一次性核销防慢 `Ping` 重叠双扣失败计数；`OnWorkerDead` 按 `LeaseID` 幂等推进并固定返回 `nil` error 消账。 |
| **`TaskDispatcher -> RunActor`（Git / Action / Poll）** | `PendingGitOp.Token`（UUID）/ `(Epoch, StepIndex)` / `PollStartedAt` | 节点重置立即清空 `PendingGitOp`；任何超时重派或旧 Epoch 迟到回调因 `Token` 不匹配一律 `IgnoredStale: true`。 |

---

## 3. 微切片拆解路线图（`106`–`112`，共 8 个保姆级微切片）

| 切片编号 | 蓝图文档 | 职责边界（单切片 3～6 个核心文件，双模兼容老单测全绿） | 解决的隐患 | 前置依赖 |
| :--- | :--- | :--- | :--- | :--- |
| **`106`** | [106-actor-relay-envelope-and-bus.md](./106-actor-relay-envelope-and-bus.md) | `internal/protocol` + `internal/actor/relay`：`BoundaryRegistryToOwner`、`OutboxEnvelope`、毒丸分类器、`30s` 根 `ctx` 防传染 `HandleWakeEvent`、并发 `InMemoryBus` 与 `NewTurnLockedInvoker` | 支柱二底座 | 无 |
| **`107`** | [107-merge-actor-async-outbox-and-fast-enqueue.md](./107-merge-actor-async-outbox-and-fast-enqueue.md) | `internal/actor/merge`：队首接力 `PendingAcks` + `AckOutbox`（同 `MergeEpoch` 刷新 SHA）、全 4 个入口极速唤醒 `TryDispatch`、异步模式禁用反向 `RegisterManagedBranch` | H1, H3 | `106` |
| **`108`** | [108-node-actor-async-outbox-and-fast-intake.md](./108-node-actor-async-outbox-and-fast-intake.md) | `internal/actor/node`：修复 `upsertPendingEventAck` 吞 `TrapAnswer` 漏洞、队首接力 `PendingEventAcks` + `AckOutbox`、全 4 个唤醒入口极速返回 `StatusQueuedSlot` | H1, H3 | `106` |
| **`108b`** | [108b-node-branch-local-fencing-and-ledger-sync.md](./108b-node-branch-local-fencing-and-ledger-sync.md) | `internal/actor/node` + `internal/actor/run`：`NodeActor` 本地零 RPC 分支栅栏（下发 `ProtectedSources`，兼容恢复 `FinalSHA`）、`NodeEvent` 原子捎带分支账本、重排 `DeleteRun` 无死角清理 | H3 (P0-1) | `106`, `108` |
| **`109`** | [109-registry-actor-durable-dead-outbox-and-prober.md](./109-registry-actor-durable-dead-outbox-and-prober.md) | `internal/actor/registry`：持久化 `PendingDeadAcks` Outbox + `AckOutbox` 替代裸协程；带单调 `ProbeNonce` 一次性栅栏的锁外健康探测 `ReportProbeResults` | H1, H4 | `106` |
| **`110`** | [110-run-actor-pure-reducers-and-self-rework-fix.md](./110-run-actor-pure-reducers-and-self-rework-fix.md) | `internal/actor/run`：物理删除两处 `GetMergeState`；修复 `routeTrapReworkLocked` 与 `applyTrapPRClosedAnswerLocked` 自返工 `FallbackAdvancing`；纯归约收口、防 `WAITING_HUMAN` 隐身守卫、锁外 `publishRunProjectionEvent` 与双保险 `RecoverActiveRuns` | H0, H2 | `106` |
| **`111`** | [111-run-actor-async-git-and-task-executor.md](./111-run-actor-async-git-and-task-executor.md) | `internal/actor/run`：零明文落盘 `PendingGitOp` + `TaskDispatcher`（保持 `StatusPending` 防僵死、支持 `serialized_worker` `InitialBaseSHA`）、修复 `OnAfterStepResult` 持锁 RPC、防连坐防倒退并发 `dispatches` | H5 | `107`, `108`, `110` |
| **`112`** | [112-server-relay-wiring-and-run-state-cache.md](./112-server-relay-wiring-and-run-state-cache.md) | `internal/server` + `internal/cli`：全链路装配 `RelayBus` 与 `TaskDispatcher`；21 方法代数 `gen` 防回填 `CachingBackend` + 节点/产物缺失穿透重试；`StopPublic` 五段式停机与真实 Dapr 并发集成验收 | H5 + 全链路闭环 | `107`–`111` |
