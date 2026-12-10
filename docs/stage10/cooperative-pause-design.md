# 协作式单一暂停（Cooperative Pause）架构设计真源

> **适用范围**：Stage 10 Track B，切片 `160`–`167`。本文是该 Track 的**唯一设计真源**；与 `README.md` 的 Track B 章节、各分片蓝图冲突时，以本文为准并先修订本文再改代码。
> **形式化验证结论（已核实）**：按当前设计，本 Track 预期不需要修改 `contracts/actors/*`、`internal/actor/gen/{merge,registry}/**`、`verification/tla/**`，`proofs.lock.json` 预期不变。但这不是硬性禁令：若评估后认为修改它们是必需的或更好，允许修改，前提是重新生成并重跑 TLC 证明、更新 `proofs.lock.json`，且该改动单独成片提交（细则见 §6.1）。

---

## 1. 背景与问题

现状（以代码为准）：

- `RunActor.PauseRun` 有 `mode = "planned" | "immediate"` 两种：
  - `planned`：run 进入 `PAUSING`，**不干预**运行中的 worker，等它们自己结束；长任务会让 `PAUSING` 无限期挂起，额度无法让位。
  - `immediate`：run 直接进入 `PAUSED`，`NodeActor.PauseNode` 执行 `CurrentEpoch++`、清租约、`WorkerDispatcher.AbortNode` 强杀容器内执行，并对 merge 节点 `CancelByRun`；session 自上一个检查点之后的进展全部丢失。
- 强制检查点（`session/gates.go`）已证明「门控拒绝所有业务工具 → 模型被迫调用 `sofa_checkpoint`」这一机制可靠。

## 2. 目标

把两种暂停合并为**一种**，由 session **主动交卷**把控制权还给控制器：

1. 用户点击 run 的 Pause → run 进入 `PAUSING`，不再启动任何新任务。
2. 正在运行的 session 工具调用一律被门控拒绝，错误文案要求模型调用新的 typed tool **`sofa_pause`**；模型调用后保存检查点并结束 session，节点进入 `PAUSED` 并**释放槽位租约**。
3. 所有节点静止后 run 进入 `PAUSED`。被释放的额度由排队中的其他 run 自动取得（手动让位场景：先启动的 run A 占满槽位，紧急 run B 排队，暂停 A 后 B 自动开始）。
4. `PauseRun` 对外只有两个入口：**Pause**（协作式，可选 `grace_seconds`：省略 = 永不超时强杀；正整数 = 超时仍未静止则强制终止并回退到上一个检查点）与 **Pause Immediate**（`immediate = true`：不等交卷，立即强制终止，等价旧 `immediate`）。
5. 删除 `mode`，不保留兼容。

## 3. 冻结的设计决策（共 17 条）

| # | 决策 |
| :-: | :--- |
| D1 | 单一暂停语义；`PauseRunReq.Mode`、`node.PauseNodeReq.Mode`、REST `?mode=`、MCP `mode`、CLI `--mode`、前端 `planned/immediate` 全部删除。 |
| D2 | 新增 session typed tool `sofa_pause`（常量 `session.ToolSofaPause = "sofa_pause"`）。入参与 `sofa_checkpoint` 相同（`DiaryInput`：`completed`、`next_steps` 必填数组）。成功后保存检查点（复用 `OnCheckpointRequested`）并以 `OutcomePaused` 结束本轮会话。**仅当控制器已请求暂停时可调用**，否则返回协议拒绝。 |
| D3 | 暂停门控 `pauseRequested`：`GateControllerConfig.PauseRequested func() bool`（拉取式，每次工具调用现取现判，不需要把信号「推」进 `GateController`）。门控命中时拒绝除 `sofa_pause` 与豁免工具以外的**所有**工具（含 `sofa_checkpoint`、`sofa_complete_work`）。豁免集合与现有 `isExemptFromCheckpointGate` 完全相同：`sofa_request_decision`、`sofa_pause_for_human`、`sofa_escalate`、`sofa_post_message`（ask 类工具本身就是一种暂停；`sofa_post_message` 保持豁免，模型被门控拒绝期间仍可回复人类留言；注意「未回复人类留言」硬门禁只作用于 `HostToolCompleteWork`/`HostToolCustomTerminate`（`isCompletionKind`），不拦截 `HostToolHandoff` 的 `sofa_pause`）。 |
| D4 | 暂停只作用于 **Work 阶段** session。QC、协商、仲裁专家会话不接线 `PauseRequested`，让其自然结束；随后进入下一 Work 轮时首个工具调用即被门控拒绝。 |
| D5 | 下行通道：`NodeActor` → worker daemon 新增独立 RPC **`pause_node`**（Dapr 服务调用方法名字面量，与 `abort_node` 同级）。**不复用 `AbortNode`**（它是终止）。daemon 侧类型 `daemon.PauseNodeRequest{RunID,NodeAddr,Epoch}` / `daemon.PauseNodeResponse{Accepted bool}`，接口方法 `WorkerDispatcher.PauseNode`。以 `nodeTaskKey(runID,nodeAddr,epoch)` 精确匹配做 epoch fencing；找不到任务返回 `Accepted:false`，不报错；重复调用幂等。daemon 为每个 `activeTask` 持有 `pauseRequested *atomic.Bool`，经 `runner.NodeExecutionRequest.PauseRequested func() bool` 一路传到 `GateControllerConfig.PauseRequested`。 |
| D6 | 交卷结果：新增 `session.OutcomePaused`（`"paused"`）与 `runner.StatusPaused`（`"paused"`），经既有 `ReportNodeOutcome` 回传；`NodeActor.ReportNodeOutcome` 新增 `case runner.StatusPaused`（否则落入 `default` 被判 `FAILED`）。 |
| D7 | `NodeActor` 新增持久化字段 `PausePending bool`（`json:"pause_pending,omitempty"`）。RUNNING 节点收到暂停时**不设置** `ManualPaused`（否则会封死 `MintScopedBlobURL`、`EnqueueInterjection`、`OnWorkerDead`，session 无法上传日志与检查点），只置 `PausePending`。交卷成功后才置 `ManualPaused = true`、状态 `PAUSED`。 |
| D8 | 强制终止路径：`node.PauseNodeReq.Force = true` 沿用旧 `immediate` 的完整实现（`CurrentEpoch++`、清租约、`AbortNode`、`releaseSlotClaim`、`PAUSED` 事件）。`DeleteRun` 改用 `Force:true`，行为不变，且仍须返回 `RegisteredBranches`。 |
| D9 | 重发与超时由 **RunActor** 的 reconcile 驱动（`DefaultReconcileInterval = 5s`，`PAUSING` 期间该 reminder 仍会触发）：每次 reconcile 对仍在途（`QUEUED_SLOT` 或 `RUNNING`，且自身没有未完成 after 链）的 worker 节点重新调用 `NodeController.PauseNode`（幂等，等价重发 `pause_node`）；若 `PauseGraceDeadline` 已过则执行强制终止。超时精度因此为一个 reconcile 周期（5 秒），这是已接受的取舍。`NodeActor` 不新增 reminder。 |
| D10 | `action`（含 `after` 链里的 action 步骤）占槽位且**不可暂停**：已开始的跑完，`PAUSING` 期间不启动新 `action`（现有 `planAfterStepDispatchesLocked` 已保证）。`merge` 的 in-flight 票据同理不可暂停（`ExecuteMergeCandidate` 是确定性 git 集成，无 agent session）。**排队中的 merge 票据本期不取消**，随队列自然排空（`hasInFlightExecution` 已把 `Enqueuing/Enqueued/ReworkAdvancing` 计为在途）；仅在强制终止路径调用既有 `MergeController.CancelByRun`。 |
| D11 | `trap` 的 `probe` / `github_pr` 轮询是 reminder 驱动：暂停期间 reminder 触发时直接跳过且**不注销**（但 run 已终态或 `DELETING` 时仍必须注销，不得因 `ManualPaused` 残留而泄漏）；resume 后立即补一次轮询，并把 `ARMED` 轮询步骤的 `ArmedAt` 与 `DeadlineAt`（若非 nil）**同时**顺延暂停时长（`persistedRunState.PausedAt`），使暂停时间不计入 trap `timeout`（`trapPollTimeout` 由 `DeadlineAt.Sub(ArmedAt)` 推导，只顺延 `ArmedAt` 会代数抵消）。 |
| D12 | `PAUSING` 期间收到 `ResumeRun`：不立即恢复，持久化 `ResumeQueued = true`，响应 `Queued:true`；run 到达 `PAUSED` 的瞬间自动执行恢复。`PAUSING` 期间再次 `PauseRun` 会清除 `ResumeQueued`（用户改了主意）。 |
| D13 | 对外只有两个入口，名字固定：**Pause** 与 **Pause Immediate**。`PauseRunReq{Reason string; GraceSeconds *int; Immediate bool}`。**Pause** = 协作式暂停，可选 `GraceSeconds`（仅接受正整数，超时后强制终止并回退到上一个检查点；`<= 0` 报错 `invalid grace_seconds %d (must be > 0)`）。**Pause Immediate** = `Immediate: true`，不等交卷，立即走强制路径（`node.PauseNodeReq{Force:true}` + merge `CancelByRun`），等价旧 `immediate`。`Immediate` 与 `GraceSeconds` 互斥，同时给出报错 `immediate and grace_seconds are mutually exclusive`。`PAUSING` 期间再次发起 Pause Immediate 会把进行中的协作式暂停升级为强制。REST/MCP 字段 `immediate`（bool）与 `grace_seconds`；CLI `--immediate` 与 `--grace`；UI 按钮 `Pause` 与 `Pause Immediate`。 |
| D14 | `PauseGraceDeadline` 只属于**单次暂停会话**：新一轮暂停（调用前 run 状态不是 `PAUSING`）且未给 `grace_seconds` 时清零；`ResumeRun` 的真正恢复路径（非排队分支）清零；强制路径清零；`PAUSING` 重入时无参数调用**不**清除。禁止让过期截止时间跨暂停周期残留。 |
| D15 | 排队恢复由 `RunActor` 在 **Reconcile turn** 内应用：run 到达 `PAUSED` 且 `ResumeQueued` 时，用纯状态变更函数 `applyResumeReducerLocked`（与 `ResumeRun` 共用）在**同一次 save** 中把 `Status` 置 `RUNNING`、清 `ResumeQueued`。`OnNodeEvent` / `OnAfterStepResult` 等回调 turn 内**绝不**同步调用 `ResumeRun` 或任何 Node/Merge RPC（Dapr turn lock 重入死锁），只允许 `wakeReconcileAsync`（同步模式走既有的尾部 Reconcile）。 |
| D16 | 节点暂停意图不得被派发竞态吞掉：`PausePending` 为真时，`dispatchCurrentEpoch` 的重新加锁点与 `enterQueuedSlot` 必须把节点转为 `PAUSED`（`ManualPaused=true`、释放 claim、上报 `PAUSED` 事件），而不是 `QUEUED_SLOT`。`RunActor` 在每次 `PAUSING` reconcile 对仍在途（`QUEUED_SLOT` 或 `RUNNING`，且无未完成 after 链）的 worker 节点重发 `PauseNode`（幂等）；`ResumeRun` 不得重置仍在途的 `RUNNING` after 步骤。 |
| D17 | `sofa_pause` 与整改、人类确认门禁互通：暂停被请求期间整改授额条件为 `checkpointPending \|\| PauseRequested()`；暂停门控允许消耗整改额度（与 Gate 2 同样的 host/非 host 区别）；整改与耗尽提示文案引导重试 `sofa_pause`；`isAllowedDuringHumanPause` 放行 `sofa_pause`；`driveTurnLoop` 的暂停提醒分支必须累加 `protocolAttempts`。 |

## 4. 状态流转

```mermaid
stateDiagram-v2
    [*] --> RUNNING
    RUNNING --> PAUSING: PauseRun（有在途执行）
    RUNNING --> PAUSED: PauseRun（无在途执行）
    PAUSING --> PAUSED: 全部节点静止
    PAUSING --> PAUSED: grace 到期 / Pause Immediate（强制终止）
    PAUSING --> PAUSING: ResumeRun（排队，ResumeQueued=true）
    PAUSED --> RUNNING: ResumeRun
    PAUSING --> RUNNING: 到达 PAUSED 且 ResumeQueued（原子完成）
```

**「静止」判定**：沿用 `hasInFlightExecution` 为 false（它已把 `WAITING_HUMAN` 视为静止，无需改）。

## 5. 单个 RUNNING worker 节点的交卷时序

```mermaid
sequenceDiagram
    participant R as RunActor
    participant N as NodeActor
    participant D as WorkerDaemon
    participant S as Session(GateController)
    R->>N: PauseNode{Reason}
    N->>N: PausePending=true（Status 仍 RUNNING）
    N->>D: pause_node{RunID,NodeAddr,Epoch}
    D->>D: activeTask.pauseRequested=true
    S->>S: 下一次工具调用：PauseRequested()==true
    S-->>S: 拒绝（提示调用 sofa_pause）
    S->>S: sofa_pause → 保存检查点 → OutcomePaused
    D->>N: ReportNodeOutcome{Status: paused}
    N->>N: Status=PAUSED, ManualPaused=true, 释放租约
    N->>R: NodeEventNotification{PAUSED}
    R->>R: 全部静止 → run PAUSED
```

## 6. 全局红线（所有分片共同遵守）

1. **形式化证明基线**：按当前设计，本 Track 预期**不需要**修改 `contracts/actors/**`、`internal/actor/gen/{merge,registry}/**`、`verification/tla/**`，`proofs.lock.json` 预期不变。**这不是硬性禁令**：若实现者评估后认为修改它们是必需的，或明显更好，**允许修改**，但必须同时满足：(a) 在该分片的提交说明里写明动机与影响面；(b) 重新生成 `verification/tla/generated/*` 并**重跑 TLC 证明**、更新 `proofs.lock.json`（按 `verification/tla/generated/README.md` 的流程）；(c) 该改动单独成一个切片提交，不与其他改动混在同一个 commit。每个分片提交前运行下面的命令评估是否触及：
   ```powershell
   git diff --name-only HEAD | Select-String -Pattern 'contracts/actors|internal/actor/gen/(merge|registry)|verification/tla|wontonsched'
   ```
   无输出即未触及；有输出则按上面 (a)(b)(c) 处理。`internal/third_party/wontonsched/**` 与 `MCPEventJournalActor` 仍不在本 Track 范围内。
2. 不新增 Dapr Actor，不新增 `NodeActor` reminder。
3. 错误文案、常量名、字段名、JSON 标签**必须逐字使用本文与分片蓝图给出的版本**，禁止自创。
4. 每个分片严格 TDD：先写失败测试并确认因预期原因失败，再实现。
5. 每个分片完成后：`gofmt -w`、`go vet ./...`、`go test ./... -count=1` 全绿，再独立 `git commit` + `git push`，`git status` 干净后才能开始下一片。
6. 删除 `Mode` 字段会让既有测试编译失败：**必须同步更新这些测试**（分片蓝图逐文件列出），不得删除测试来逃避，也不得注释掉。

## 7. 遗留决策记录（已由架构方拍板，实现者勿改）

- 前台 `sofa apply` 按 Ctrl+C：由「`immediate` 暂停并退出 130」改为「发送普通 Pause（无 grace、非 immediate），打印提示，仍以 `130` 退出，不等待 run 静止」。
- Web UI 删除 `Pause (Planned)` / `Pause (Immediate)` 两个旧按钮，改为 **`Pause`** 与 **`Pause Immediate`**；`Pause Immediate` 在 run 处于 `RUNNING` 与 `PAUSING` 时均可点击（`PAUSING` 时用于把协作式暂停升级为强制）。
- 「`action` 零权重占槽位」不在本 Track 范围（会触及 registry spec 与 TLA+，另立切片）。
- 自动按优先级抢占不在本 Track 范围；本 Track 仅提供手动暂停并释放额度。
- 排队中的 merge 票据本期不取消（D10）。由于现在允许修改 TLA+ 模型，若后续评估认为「Pause 时取消排队票据、仅保留 in-flight 票据」更好（需要 MergeActor 暴露排队/在途区分，涉及 merge_spec.go 与 TLC 重跑），可另立切片，不要混入 Track B 现有切片。
- **已知限制（仲裁 e3 期间暂停）**：NodeActor 在 StatusPaused 回报时清空 PendingArbitrationDirective（与 WAITING_HUMAN 一致，runner 已先持久化 ArbitrationExecuted / PendingFreshQC）。若在仲裁驱动的 e3 首个无记忆新 QC 之前暂停，Resume 后 qcRound 从 0 重新计数，新 QC 提示词丢失「人类已拍板方案」告知，但不会重跑双专家。如需完整保真，另立切片把 ResumeQCRound 与人类拍板说明持久化进 qcLedgerSnapshot。PauseNode{Force:true} 不清空该指令（与 OnWorkerDead 一致，强杀可能发生在落盘之前）。
