# 分片 260：`nib/specgen` 新增 `task_worker` 组合模式（`TaskActor × TaskWorkerActor` 冻结模板与拓扑校验）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [task-dispatch-formal-hardening-design.md](./task-dispatch-formal-hardening-design.md)（尤其是 §2.1 与 §3.4）。
> **所属阶段**：阶段 C（`TaskWorkerCluster` 跨 Actor 执行/暂停/人机/终态组合协议）
> **前置依赖**：无（与阶段 B 的 `256`–`259` 并行推进；分片 `261` 才引用真实的 `worker_state_spec.go`）。
> **工作量预算**：`C=3, B=2, L=1 (nib/specgen/gen_compose.go 校验扩展 + 全新独立模板文件 gen_compose_task_worker_template.go), S=2, G=0 => SWU=8`（上限 `<=10`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在 `nib/specgen` 中新增第 4 个冻结跨 Actor 组合模式 `ComposePatternTaskWorker = "task_worker"`，用于在分片 `261` 对 `TaskActor × TaskWorkerActor` 执行派发/重传 Fencing、两阶段协作暂停 vs 直接/立即暂停与取消、人机决策、终态不可逆与零槽位释放泄漏进行全量 TLC 穷举证明，且严格避免组合爆炸（目标状态数 `<= 200,000`，规范夹具实测完整安全+活性 TLC `196,952` distinct states）：
  1. **注册 `ComposePatternTaskWorker = "task_worker"`**：
     - 在 `nib/specgen/gen_compose.go` 增加 `ComposePatternTaskWorker`、`composePatternNames["TaskWorkerCluster"]` 与 `composePatternSpecs[ComposePatternTaskWorker]`；
     - 声明 7 条有向强类型 RPC 边：
       - `TaskActor -> TaskWorkerActor`：`StartTask`、`PauseTask`、`AbortTask`；
       - `TaskWorkerActor -> TaskActor`：`StartExecution`、`Checkpoint`、`CompleteTask`、`WaitForHuman`；
     - 声明必需有限集 `Attempts`（规范元素 `{"a1", "a2"}`）、`Processes`（规范元素 `{"p1", "p2"}`），零逻辑时钟（`composeClockForbidden`）、零消费 outbox（`requiredOutbox: nil`），以及 **6 条默认验证义务**（**5 条 `INVARIANTS` 含 `TypeOK` + 1 条 `PROPERTIES`**）：
       - `TypeOK`
       - `ClusterInv_AtMostOneLiveAttempt`
       - `ClusterInv_TerminalImmutable`
       - `ClusterInv_WaitingAndPausedProtected`
       - `ClusterInv_ReleaseObligationPreserved`
       - `ClusterLive_PauseAndTerminalConverge`
  2. **独立模板文件 `nib/specgen/gen_compose_task_worker_template.go`（零膨胀污染既有 `gen_compose_template.go`）**：
     - 严格刻画 Issue `#84` 目标 2 全部 3 大高危时序面：
       - **派发与重试 Fencing**：`StartTask(a, p)` 超时重传（每 attempt 至多 1 次网络重传，在 `task_status \in {"LAUNCHING", "RUNNING", "SUCCEEDED"}` 内覆盖在途重传、快速完成后重传、完成后重传与轮转后重传，受状态预算约束，均被 `worker_completed` 幂等吸收或被 `p # worker_process` 围栏拒止；分片 `261` 负向控制依赖完成后重传可达）、`WorkerSelfFenceRotate`（`p1 -> p2` 单向轮转）、`TaskOnWorkerDead`（转 `PAUSING` + 写 `pending_releases` + 释放后重排）、新 attempt `a2` 执行期间旧 attempt `a1` 延迟上报 `StartExecution`/`Checkpoint`/`CompleteTask`/`WaitForHuman` 均被 `TaskActor` 围栏拒止；
       - **真实两阶段协作暂停 vs 直接/立即暂停与取消竞态**：严格对齐真实代码路径——
         - 协作暂停（`nib/server/handlers.go:139-151` `handlePauseTask` -> `forwardWorkerPause` -> `Tasks.PauseTask`；`nib/worker/handlers.go:199-215` & `nib/worker/execute.go:548-575`；`nib/actor/task/domain/checkpoint.go:19-20`）：`ControllerRequestGracefulPause` 在已绑定租约的 `LAUNCHING` 或 `RUNNING` 均置 `graceful_pause_pending = TRUE` 并向 worker 发 `PauseTask`（**`TaskActor` 保持 `LAUNCHING`/`RUNNING` 不变以允许 worker 提交暂停 `Checkpoint`**），区分真实 worker-first 分支：活跃预留走 4 步握手 `PauseTaskPkt -> PauseCheckpointPkt -> PauseCheckpointAckPkt -> PauseHandoffDonePkt`（成功 checkpoint 将 `LAUNCHING` 晋升 `RUNNING`）；无活跃句柄（含 `LAUNCHING` 尚未预留）返回 `Accepted=true/Found=false` 的 `PauseHandoffDonePkt`，由 `TaskActor` 直接转 `PAUSING` 并登记 pending release；保留的失败 handoff 或错误进程重放 `PauseHandoffFailedPkt` 解锁 `graceful_pause_pending` 而不卡死重试并保留租约/状态（对应 `TestPauseTaskFailedWorkerCheckpointKeepsLeaseAcrossRetry`），真正实现可证伪的两阶段因果与跨 Actor 活性；
         - 直接/立即暂停（`nib/actor/task/domain/control.go:183-233` 直接 `TaskActor.PauseTask`，支持 `QUEUED`/`WAITING_HUMAN`/`LAUNCHING`/`RUNNING`/`PAUSING` 覆写 `post_release`）与取消+中止（`nib/server/handlers.go:296-305,443-451` `handleCancelTask` -> `forwardWorkerAbort` 发 `AbortTask`）：均立即下发 `AbortTaskPkt` 并登记 `pending_releases`，与在途 `CompleteTask`/`Checkpoint` 自由竞态；当绑定 `LAUNCHING` 的 `StartTask` 与优雅暂停 `PauseTask` 同时在途时，取消与立即暂停仍可 control-first 胜出（有界二包 `{StartTask, pause}` 配对）并保留 `AbortTaskPkt`/`pending_releases`（QC-003）；
       - **人机决策与终态不可逆保护**：`WaitForHuman` -> `PAUSING` -> `WAITING_HUMAN` -> `SubmitDecision` -> `DECISION_ANSWERED` -> `Resume`（推进 `a1 -> a2`）；`CompleteTask`/`CancelTask` 进入终态不可逆、拒绝一切迟到回调且必留存并排空 `pending_releases`；
     - 严格无活性假阳性：`Spec` **严禁**对外部/故障动作（`TaskCancel`、`WorkerSelfFenceRotate`、`TaskOnWorkerDead`、`NetworkDuplicateStartTask`、`ControllerRequestGracefulPause`、`TaskRequestPauseImmediate`）施加 `WF_vars`；
  3. **完整的拓扑校验、跨目录 `specs=` 解析与四维单元测试**：新增测试夹具 `nib/specgen/testdata/task_worker/` 与 `nib/specgen/gen_compose_task_worker_test.go`。
- **严禁触碰的禁区**：
  - 严禁修改既有三个模式（`merge_registry`、`task_registry`、`controller_task`）的模板或校验规则（零回归）；
  - 严禁在本片创建 `contracts/actors/task_worker_compose.go` 或运行 TLC 改写 `verification/tla/generated/proofs.lock.json`（留给分片 `261`，以便本片可与 `256`–`259` 彻底解耦并行）；
  - 严禁触犯 `TestGenerateCompose_EveryActionConstrainsEveryLane`（`nib/specgen/gen_compose_test.go:974`）的三条正则契约：
    1. `UNCHANGED` 必须始终使用 `UNCHANGED <<v1, v2, ...>>` 显式列出变量名（禁止 `UNCHANGED vars` 或裸写 `UNCHANGED x`）；
    2. 每一条带撇赋值 `<var>' = ...` 必须独占一行起首（`^\s*(?:/\\\s*)?<var>' =`），**严禁**与 `IN` 写在同一行或内联写成 `IF ... THEN var' = ...`（应写成 `var' = IF ... THEN ... ELSE ...`）；
    3. `Next ==` 段内部**严禁出现空行**（`nextActionNames` 按 `\n\n` 切分），每条 `\/` 分支必须单行书写；
  - 严禁让 `nib/specgen` 导入任何 `sofa/internal/...`（遵守 `[NIB001]`/`[NIB002]`）；
  - 严禁在模板中对 6 个外部取消/暂停/故障注入动作施加 `WF_vars` 或 `SF_vars`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/specgen/gen_compose_task_worker_template.go` | 独立存放 `taskWorkerModuleTemplate`（完整 TLA+ 模块头/占位符、`PacketSet`、`TypeOK`、`Init`、全部 27 个动作、无假阳性 `Spec`、5 条 `INVARIANTS` 与 1 条 `PROPERTIES`） |
| Modify | `nib/specgen/gen_compose.go` | 新增 `ComposePatternTaskWorker = "task_worker"`、映射 `"TaskWorkerCluster"` 与 `composePatternSpecs[ComposePatternTaskWorker]` 完整契约（7 条有向 RPC 边、reply domains、必需集合、无 clock/outbox、6 条默认义务）；同步更新 `resolveComposePattern` 两处错误提示语（`gen_compose.go:309` 与 `316`） |
| Create | `nib/specgen/testdata/task_worker/task_spec.go`、`worker_spec.go`、`task_worker_compose.go` | 最小合法测试夹具（供 `nib/specgen` 单测独立验证，不依赖分片 `257`/`261` 的真实 `worker_state_spec.go`） |
| Create | `nib/specgen/gen_compose_task_worker_test.go` | 15 条四维单元测试（含 QC-008 完成与协作暂停握手交错的通道守卫回归测试与 QC-003 `LAUNCHING` `{StartTask, pause}` 配对守卫回归）（含 QC-001 单守卫负向控制可达性与 QC-002 canonical set 拒绝/逆序接受，`package specgen_test`，直接复用 `gen_compose_test.go` 全部解析与正则校验辅助函数，不修改 `gen_compose_test.go`） |

---

## 3. 保姆级实施步骤与精确契约

### 步骤 3.1：`nib/specgen/gen_compose.go` 注册 `ComposePatternTaskWorker`

1. 常量与名称映射：
   ```go
   ComposePatternTaskWorker ComposePattern = "task_worker"
   ```
   - `composePatternNames` 追加 `"TaskWorkerCluster": ComposePatternTaskWorker`；
   - **同时更新 `resolveComposePattern` 的两处错误消息**（`nib/specgen/gen_compose.go:309` 与 `316`）：
     - `pattern=` 报错：`(want merge_registry, task_registry, controller_task, task_worker)`；
     - `name=` 报错：`(want MergeRegistryCluster, TaskRegistryCluster, ControllerTask, TaskWorkerCluster or an explicit pattern=)`。
2. `composePatternSpecs[ComposePatternTaskWorker]` 精确契约：
   ```go
   ComposePatternTaskWorker: {
       template:    taskWorkerModuleTemplate,
       requiredOps: []string{"StartTask", "PauseTask", "AbortTask", "StartExecution", "Checkpoint", "CompleteTask", "WaitForHuman"},
       allowedOps:  []string{"StartTask", "PauseTask", "AbortTask", "StartExecution", "Checkpoint", "CompleteTask", "WaitForHuman"},
       requiredDirections: map[string]composeEdge{
           "StartTask":      {From: "TaskActor", To: "TaskWorkerActor"},
           "PauseTask":      {From: "TaskActor", To: "TaskWorkerActor"},
           "AbortTask":      {From: "TaskActor", To: "TaskWorkerActor"},
           "StartExecution": {From: "TaskWorkerActor", To: "TaskActor"},
           "Checkpoint":     {From: "TaskWorkerActor", To: "TaskActor"},
           "CompleteTask":   {From: "TaskWorkerActor", To: "TaskActor"},
           "WaitForHuman":   {From: "TaskWorkerActor", To: "TaskActor"},
       },
       transientPolicy: map[string]bool{
           "StartTask": false, "PauseTask": false, "AbortTask": false,
           "StartExecution": false, "Checkpoint": false, "CompleteTask": false, "WaitForHuman": false,
       },
       requiredReplies: map[string][]string{
           "StartTask": {"Accepted", "Duplicate", "Stale"},
       },
       requiredSets: []string{"Attempts", "Processes"},
       exactSets: map[string][]string{
           "Attempts":  {"a1", "a2"},
           "Processes": {"p1", "p2"},
       },
       clockPolicy:  composeClockForbidden,
       invariants: []string{
           "TypeOK",
           "ClusterInv_AtMostOneLiveAttempt",
           "ClusterInv_TerminalImmutable",
           "ClusterInv_WaitingAndPausedProtected",
           "ClusterInv_ReleaseObligationPreserved",
       },
       properties: []string{
           "ClusterLive_PauseAndTerminalConverge",
       },
   },
   ```
   > **契约边界说明（给弱实现 Agent 的清晰提示）**：`nib/specgen/compose.go:255-282` 的 `validateWires` 仅校验参与者的 `//sofa:actor type=...` 名称（即 `TaskActor` 与分片 `257` 的 `TaskWorkerActor`），不会拿 `WireRPC` 的 `op` 字符串去匹配分片 `257` 内存状态机内部的 `//sofa:rpc` 方法名（如 `OnBeginReserve`/`OnRequestPause`/`OnRequestAbort`）。这里的 7 个 `op` 对应跨进程外部线缆边界（`nib/server/interfaces.go` 的 `WorkerInvoker` 与 `contracts/actors/task_spec.go` 的回调接口）。
   >
   > **规范有限集精确校验契约（QC-002）**：`composePatternSpec` 增加可选 `exactSets map[string][]string`，仅 `ComposePatternTaskWorker` 设置为 `Attempts={a1, a2}`、`Processes={p1, p2}`；`validateProjection` 在 `requiredSets` 存在性校验后按无序成员精确校验（允许 `{a2, a1}` / `{p2, p1}` 声明顺序，拒绝缺失、改名、额外或重复元素），错误必须指出 pattern、集合名、期望集合与实际集合，且其他三个冻结模式行为不变。模板硬编码 `NextAttempt(a1)=a2` 与 `a1`/`a2`/`p1`/`p2`，此校验确保 `GenerateCompose` 绝不成功输出首步即违反 `TypeOK` 的非法模型。

### 步骤 3.2：`nib/specgen/gen_compose_task_worker_template.go` 精确 TLA+ 模板契约

> **状态空间与无组合爆炸数学护栏（目标 `<= 200,000`，规范夹具实测完整安全 + 活性 TLC 证明 `196,952` distinct states）**：
> - `TaskBindAndDispatch(p)` 仅允许 `p = worker_process \/ p = "p1"`（轮转前只派发 `"p1"`，不凭空派发未诞生的 `"p2"`；轮转后既可派发新鲜 `"p2"`，也可派发缓存陈旧的 `"p1"`），且仅在 `rpc_inflight = {}` 时发射；
> - `NetworkDuplicateStartTask(a, p)` 通过 `dispatched` + `dup_sent` 严格限定**每个 attempt 至多产生 1 次网络重传**，并限定 `task_status \in {"LAUNCHING", "RUNNING", "SUCCEEDED"}`（状态预算约束），仍覆盖在途重传、快速完成后重传、完成后重传与轮转后重传（且分片 `261` 删除 `worker_completed` 负向变异时依然 100% 可达！），且仅在 `rpc_inflight = {}` 时发射；
> - 活跃句柄的 `WorkerEmitStartExecution` 与常规 `WorkerEmitCheckpoint` 通过 `start_exec_emitted` / `ckpt_emitted` 各自限定**每 attempt 至多发射 1 次**；被隔离的幽灵句柄 `[a, p] \in worker_fenced` 在发射任意 1 条迟到回调时**确定性地移出 `worker_fenced`**（单次迟到回调后退场，杜绝多包并发堆积）；`WorkerEmitStartExecution`/`WorkerEmitCheckpoint`/`WorkerEmitWaitHuman` 仅允许 `rpc_inflight` 为空或仅含匹配同 `(a, p)` 的 `AbortTaskPkt(a, p)`（保留 F4 `CompleteTaskPkt` 与 `AbortTaskPkt` 并存的反例可达性）；`WorkerEmitComplete` 额外允许在 `graceful_pause_pending` 且 `[attempt |-> a, proc |-> p] \in worker_active` 时与唯一同 attempt 暂停握手包并存（活跃执行在优雅暂停握手在途时仍可发射完成回调，保留完成 vs 优雅暂停竞态并受状态预算约束）；
> - 协作暂停握手采用严格的 4 步串行消费链（`PauseTaskPkt -> PauseCheckpointPkt -> PauseCheckpointAckPkt -> PauseHandoffDonePkt/PauseHandoffFailedPkt`），每步先消费前驱包再产生后继包；**每条 attempt 的暂停握手链**在 `rpc_inflight` 中至多保留 1 个同 attempt 暂停握手包；由于 `TaskBindAndDispatch` 与 `ControllerRequestGracefulPause` 要求通道为空或仅含匹配 `StartTask`，旧 attempt 的暂停包不可能遗留进新 attempt 绑定或与新暂停链共存，而 `TaskPauseHandoffFailed` 仍仅在 `active_attempt = a` 时清理 `graceful_pause_pending`（尝试级围栏）；
> - 规范通道策略（QC-004）与在途暂停竞态（QC-006/QC-001）：`ControllerRequestGracefulPause` 仅允许 `rpc_inflight = {}` 或唯一匹配 `StartTask(active_attempt, bound_process)` 在途（保留绑定 `LAUNCHING`/`RUNNING` 的 worker-first 暂停路径）；`TaskRequestPauseImmediate` 与 `TaskCancel` 在 `active_attempt # NONE` 的 `LAUNCHING`/`RUNNING` 分支允许：空通道、全部为匹配 `StartTask(active_attempt, bound_process)` 或同 attempt 普通回调 `StartExecution`/`Checkpoint`/`CompleteTask`/`WaitForHuman`、或有界暂停竞态混合集（全部为同 attempt 暂停握手包 `PauseTask`/`PauseCheckpoint`/`PauseCheckpointAck`/`PauseHandoffDone`/`PauseHandoffFailed` 或同 attempt `CompleteTask`，且 `Cardinality(rpc_inflight) = 1` 或 `Cardinality = 2` 且恰含 1 个 `CompleteTask`）、或有界 `StartTask+pause` 二包配对（`Cardinality(rpc_inflight) = 2` 且恰含 1 个匹配 `StartTask(active_attempt, bound_process)` 与 1 个同 attempt 暂停握手包；QC-003：`Init -> TaskBindAndDispatch(p1) -> ControllerRequestGracefulPause` 后 `LAUNCHING` 通道恰含 `{StartTaskPkt(a1,p1), PauseTaskPkt(a1,p1)}`，取消/立即暂停仍保持启用并保留 `AbortTaskPkt` 与 `pending_releases`）；因此优雅暂停握手包与已完成发射的在途 `CompleteTask` 并存时，取消与立即暂停仍保持启用并可在完成回调到达前胜出（control-first trace：`ControllerRequestGracefulPause -> WorkerEmitComplete -> TaskCancel/TaskRequestPauseImmediate -> TaskHandleComplete` 中途安全丢弃；以及 `TaskBindAndDispatch -> ControllerRequestGracefulPause -> TaskCancel/TaskRequestPauseImmediate` 的 `LAUNCHING` 控制先行轨迹）。在优雅暂停等待 worker 最终 checkpoint 期间，独立取消（`TaskCancel`）与立即暂停（`TaskRequestPauseImmediate`）仍可并发触发：两者登记 `pending_releases` 并追加 `AbortTaskPkt`，迟到 checkpoint 落入 `TaskHandlePauseCheckpoint` 过期分支仅产生 `PauseHandoffFailedPkt` 且保留终态/租约，`TaskConfirmRelease` 不等待旧暂停包即可排空 `pending_releases`（`TaskCancel` 的 `active_attempt = NONE` 分支不受限）；
> - 状态预算约束（`WorkerSelfFenceRotate`、`WorkerEmitComplete` 与 `NetworkDuplicateStartTask`）：轮转仅允许在活跃任务状态 `task_status \in {"LAUNCHING", "RUNNING", "PAUSING"}` 且 `worker_active # {}` 下发生，`WorkerEmitComplete` 的暂停包分支要求当前执行仍活跃，`NetworkDuplicateStartTask` 限定在 `{"LAUNCHING", "RUNNING", "SUCCEEDED"}`，避免在终态/空闲/幽灵历史上产生冗余交错，同时保留 F3/F7 反例可达性、完成 vs 优雅暂停竞态与 `LAUNCHING` 控制先行竞态，并将规范模型压至 `196,952 <= 200,000` distinct states；
> - 失败暂停重放是**显式授权例外**：`failed_pause_settled \in SUBSET WorkerRec` 记录已结算失败的 `[attempt, proc]`，`exec_count` 永不回退作为执行历史/不变量观测（`0..2`），**不得成为普通准入的第二完成账本**。普通 `StartTask` 准入仅由 `worker_active`/`worker_completed` 去重吸收；`failed_pause_settled` 只附加单次授权约束 `(([a,p] \in failed_pause_settled) => (exec_count[a] = 1))`，使该例外最多重放一次且携带未授权重放证据（`exec_count[a] = 2`）。据此删除 `WorkerAcceptStartTask` 中唯一的 `worker_completed` 守卫时，普通完成后重放必被准入并违反 `ClusterInv_AtMostOneLiveAttempt`（Slice `261` F2 `DropCompletedDedup` 负向控制可达），而任何未持有该失败结算记录的第二次执行同样违反该不变量。

1. **模块头部、占位符、`PacketSet`、`TypeOK` 与 `Init`（规范模型集约定：`Attempts == {"a1", "a2"}`、`Processes == {"p1", "p2"}`）**：
   ```tla
   ---- MODULE %MODULE% ----
   EXTENDS Naturals, FiniteSets

   %DIRECTIVES%

   \* Declared reply domains: %REPLY_DOMAINS%

   VARIABLES task_status, active_attempt, next_attempt, bound_process,
             pending_releases, post_release, graceful_pause_pending,
             terminal_status, worker_process, worker_active, worker_fenced,
             worker_completed, exec_count, failed_pause_settled, dispatched,
             dup_sent, start_exec_emitted, ckpt_emitted, rpc_inflight

   vars == <<task_status, active_attempt, next_attempt, bound_process,
             pending_releases, post_release, graceful_pause_pending,
             terminal_status, worker_process, worker_active, worker_fenced,
             worker_completed, exec_count, failed_pause_settled, dispatched,
             dup_sent, start_exec_emitted, ckpt_emitted, rpc_inflight>>

   NONE == "none"
   Ops == %OPS%
   ReplyValues == %REPLY_VALUES%

   TaskStatuses == {
       "QUEUED", "LAUNCHING", "RUNNING", "PAUSING", "PAUSED",
       "WAITING_HUMAN", "DECISION_ANSWERED", "SUCCEEDED", "CANCELED"
   }
   PostReleaseTargets == {"none", "requeue", "pause", "wait_human"}
   TerminalStatuses == {"none", "SUCCEEDED", "CANCELED"}
   WorkerRec == [attempt : Attempts, proc : Processes]

   NextAttempt(a) == IF a = "a1" THEN "a2" ELSE "done"
   ClampExec(n) == IF n >= 2 THEN 2 ELSE n

   Packet(op, a, p) == [op |-> op, attempt |-> a, proc |-> p]
   StartTaskPkt(a, p)          == Packet("StartTask", a, p)
   PauseTaskPkt(a, p)          == Packet("PauseTask", a, p)
   AbortTaskPkt(a, p)          == Packet("AbortTask", a, p)
   StartExecutionPkt(a)        == Packet("StartExecution", a, NONE)
   CheckpointPkt(a)            == Packet("Checkpoint", a, NONE)
   CompleteTaskPkt(a)          == Packet("CompleteTask", a, NONE)
   WaitForHumanPkt(a)          == Packet("WaitForHuman", a, NONE)
   PauseCheckpointPkt(a, p)    == Packet("PauseCheckpoint", a, p)
   PauseCheckpointAckPkt(a, p) == Packet("PauseCheckpointAck", a, p)
   PauseHandoffDonePkt(a)      == Packet("PauseHandoffDone", a, NONE)
   PauseHandoffFailedPkt(a)    == Packet("PauseHandoffFailed", a, NONE)

   PacketSet ==
       { StartTaskPkt(a, p)          : a \in Attempts, p \in Processes }
       \cup { PauseTaskPkt(a, p)     : a \in Attempts, p \in Processes }
       \cup { AbortTaskPkt(a, p)     : a \in Attempts, p \in Processes }
       \cup { StartExecutionPkt(a)   : a \in Attempts }
       \cup { CheckpointPkt(a)       : a \in Attempts }
       \cup { CompleteTaskPkt(a)     : a \in Attempts }
       \cup { WaitForHumanPkt(a)     : a \in Attempts }
       \cup { PauseCheckpointPkt(a, p)    : a \in Attempts, p \in Processes }
       \cup { PauseCheckpointAckPkt(a, p) : a \in Attempts, p \in Processes }
       \cup { PauseHandoffDonePkt(a)      : a \in Attempts }
       \cup { PauseHandoffFailedPkt(a)    : a \in Attempts }

   TypeOK ==
       /\ task_status \in TaskStatuses
       /\ active_attempt \in Attempts \cup {NONE}
       /\ next_attempt \in Attempts \cup {"done"}
       /\ bound_process \in Processes \cup {NONE}
       /\ pending_releases \in SUBSET Attempts
       /\ post_release \in PostReleaseTargets
       /\ graceful_pause_pending \in BOOLEAN
       /\ terminal_status \in TerminalStatuses
       /\ worker_process \in Processes
       /\ worker_active \in SUBSET WorkerRec
       /\ worker_fenced \in SUBSET WorkerRec
       /\ worker_completed \in SUBSET WorkerRec
       /\ failed_pause_settled \in SUBSET WorkerRec
       /\ exec_count \in [Attempts -> 0..2]
       /\ dispatched \in SUBSET WorkerRec
       /\ dup_sent \in SUBSET Attempts
       /\ start_exec_emitted \in SUBSET Attempts
       /\ ckpt_emitted \in SUBSET Attempts
       /\ rpc_inflight \in SUBSET PacketSet

   Init ==
       /\ task_status = "QUEUED"
       /\ active_attempt = NONE
       /\ next_attempt = "a1"
       /\ bound_process = NONE
       /\ pending_releases = {}
       /\ post_release = "none"
       /\ graceful_pause_pending = FALSE
       /\ terminal_status = "none"
       /\ worker_process = "p1"
       /\ worker_active = {}
       /\ worker_fenced = {}
       /\ worker_completed = {}
       /\ failed_pause_settled = {}
       /\ exec_count = [a \in Attempts |-> 0]
       /\ dispatched = {}
       /\ dup_sent = {}
       /\ start_exec_emitted = {}
       /\ ckpt_emitted = {}
       /\ rpc_inflight = {}
   ```

2. **全部 27 个核心动作（每个动作必须显式约束全部 19 个变量）**：
   - **A. 派发与重试 Fencing（5 个）**：
     1. `TaskBindAndDispatch(p)`：`task_status = "QUEUED" /\ next_attempt \in Attempts /\ pending_releases = {} /\ rpc_inflight = {} /\ (p = worker_process \/ p = "p1")` -> `task_status' = "LAUNCHING"`、`active_attempt' = next_attempt`、`bound_process' = p`、`next_attempt' = NextAttempt(next_attempt)`、`dispatched' = dispatched \cup {[attempt |-> next_attempt, proc |-> p]}`、`rpc_inflight' = rpc_inflight \cup {StartTaskPkt(next_attempt, p)}`；
     2. `NetworkDuplicateStartTask(a, p)`：`[attempt |-> a, proc |-> p] \in dispatched /\ a \notin dup_sent /\ task_status \in {"LAUNCHING", "RUNNING", "SUCCEEDED"} /\ StartTaskPkt(a, p) \notin rpc_inflight /\ rpc_inflight = {}` -> `dup_sent' = dup_sent \cup {a}`、`rpc_inflight' = rpc_inflight \cup {StartTaskPkt(a, p)}`；
     3. `WorkerAcceptStartTask(a, p)`：`StartTaskPkt(a, p) \in rpc_inflight /\ p = worker_process /\ [attempt |-> a, proc |-> p] \notin worker_active /\ [attempt |-> a, proc |-> p] \notin worker_completed /\ Cardinality(worker_active) = 0 /\ (([attempt |-> a, proc |-> p] \in failed_pause_settled) => (exec_count[a] = 1))` -> 消费请求，加入 `worker_active`，`exec_count' = [exec_count EXCEPT ![a] = ClampExec(@ + 1)]`（普通准入只按 active/completed 去重；已记录失败暂停结算时仅允许 `exec_count=1` 的一次同租约重放，不额外屏蔽普通完成后重放的单守卫 `DropCompletedDedup` 负向控制）；
     4. `WorkerDedupeStartTask(a, p)`：`StartTaskPkt(a, p) \in rpc_inflight /\ p = worker_process /\ ([attempt |-> a, proc |-> p] \in worker_active \/ [attempt |-> a, proc |-> p] \in worker_completed)` -> 消费请求，**不修改 `exec_count`/`failed_pause_settled`/`worker_active`**；
     5. `WorkerRejectStaleStartTask(a, p)`：`StartTaskPkt(a, p) \in rpc_inflight /\ p # worker_process` -> 消费请求，**不修改 `exec_count`/`failed_pause_settled`/`worker_active`**；
   - **B. Worker 执行回调、自围栏轮转与失联（6 个）**：
     6. `WorkerEmitStartExecution(a, p)`：附加通道守卫 `/\ \A pkt \in rpc_inflight : (pkt.op = "AbortTask" /\ pkt.attempt = a /\ pkt.proc = p)`；
        - 活跃分支（`[attempt |-> a, proc |-> p] \in worker_active /\ a \notin start_exec_emitted`）：投入 `StartExecutionPkt(a)` 并置 `start_exec_emitted' = start_exec_emitted \cup {a}`；
        - 幽灵分支（`[attempt |-> a, proc |-> p] \in worker_fenced`）：投入 `StartExecutionPkt(a)` 并确定性退场 `worker_fenced' = worker_fenced \ {[attempt |-> a, proc |-> p]}`；
     7. `WorkerEmitCheckpoint(a, p)`：附加同 6 的匹配 `(a, p)` `AbortTask` 通道守卫；
        - 活跃分支（`[attempt |-> a, proc |-> p] \in worker_active /\ a \notin ckpt_emitted`）：投入 `CheckpointPkt(a)` 并置 `ckpt_emitted' = ckpt_emitted \cup {a}`；
        - 幽灵分支（`[attempt |-> a, proc |-> p] \in worker_fenced`）：投入 `CheckpointPkt(a)` 并确定性退场 `worker_fenced' = worker_fenced \ {[attempt |-> a, proc |-> p]}`；
     8. `WorkerEmitComplete(a, p)`：通道守卫允许 `rpc_inflight = {}`、全部为匹配同 `(a, p)` 的 `AbortTask`，或 `graceful_pause_pending /\ [attempt |-> a, proc |-> p] \in worker_active` 且唯一同 attempt 暂停握手包在途（保留完成 vs 优雅暂停竞态，受状态预算约束）；
        - 活跃分支（`[attempt |-> a, proc |-> p] \in worker_active`）：移出 `worker_active`、写入 `worker_completed`、投入 `CompleteTaskPkt(a)`；
        - 幽灵分支（`[attempt |-> a, proc |-> p] \in worker_fenced`）：移出 `worker_fenced`（不写 `worker_completed`）、投入 `CompleteTaskPkt(a)`；
     9. `WorkerEmitWaitHuman(a, p)`：附加同 6 的匹配 `(a, p)` `AbortTask` 通道守卫；
        - 活跃分支（`[attempt |-> a, proc |-> p] \in worker_active`）：移出 `worker_active`、写入 `worker_completed`、投入 `WaitForHumanPkt(a)`；
        - 幽灵分支（`[attempt |-> a, proc |-> p] \in worker_fenced`）：移出 `worker_fenced`（不写 `worker_completed`）、投入 `WaitForHumanPkt(a)`；
     10. `WorkerSelfFenceRotate`：`worker_process = "p1" /\ task_status \in {"LAUNCHING", "RUNNING", "PAUSING"} /\ worker_active # {}` -> `worker_process' = "p2"`、`worker_fenced' = worker_fenced \cup worker_active`、`worker_active' = {}`、`worker_completed' = {}`（活跃任务与活跃执行守卫为状态空间预算约束，保留 F3/F7 轮转反例可达）；
     11. `TaskOnWorkerDead`：`task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt # NONE` -> `task_status' = "PAUSING"`、`pending_releases' = pending_releases \cup {active_attempt}`、`post_release' = "requeue"`、`active_attempt' = NONE`、`bound_process' = NONE`、`graceful_pause_pending' = FALSE`；
   - **C. 真实两阶段协作暂停 4 步握手（6 个）**：
     12. `ControllerRequestGracefulPause`：`task_status \in {"LAUNCHING", "RUNNING"} /\ ~graceful_pause_pending /\ active_attempt # NONE /\ bound_process # NONE /\ (rpc_inflight = {} \/ (Cardinality(rpc_inflight) = 1 /\ \A pkt \in rpc_inflight : pkt.op = "StartTask" /\ pkt.attempt = active_attempt /\ pkt.proc = bound_process))` -> `graceful_pause_pending' = TRUE`、`rpc_inflight' = rpc_inflight \cup {PauseTaskPkt(active_attempt, bound_process)}`（**保持 `task_status` 不变，直到握手/直停收口！**）；
     13. `WorkerHandlePauseTask(a, p)`：`PauseTaskPkt(a, p) \in rpc_inflight` -> 消费 `PauseTaskPkt(a, p)`；若 `[attempt |-> a, proc |-> p] \in worker_active /\ p = worker_process` 则投入 `PauseCheckpointPkt(a, p)`（保持 `[a, p]` 在 `worker_active` 等待确认，覆盖 `LAUNCHING` 期间已预留 worker）；否则若 `p = worker_process /\ [attempt |-> a, proc |-> p] \notin failed_pause_settled` 则投入 `PauseHandoffDonePkt(a)`（对应无活跃句柄/无 retained failure 时 `Accepted=true/Found=false`，允许 `TaskActor` 直接暂停）；否则（错误进程或保留失败 handoff）投入 `PauseHandoffFailedPkt(a)`（绝不卡死 `graceful_pause_pending` 且保留租约！）；
     14. `TaskHandlePauseCheckpoint(a, p)`：`PauseCheckpointPkt(a, p) \in rpc_inflight` -> 消费 `PauseCheckpointPkt(a, p)`；成功分支（`task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a`）置 `task_status' = "RUNNING"` 并投入 `PauseCheckpointAckPkt(a, p)`；当前活跃执行因运行时已不处于可暂停状态而结算失败时，移出 `worker_active` **不写入 `worker_completed`**、**保留 `exec_count` 执行历史**、将 `[attempt |-> a, proc |-> p]` 记入 `failed_pause_settled`、仅清除该次 admission 的 `start_exec_emitted`/`ckpt_emitted` 发射上限，并投入 `PauseHandoffFailedPkt(a)` 且保留任务/租约/release 全部 lane（对齐 `nib/worker/handlers.go` retained handoff 与 `TestPauseTaskFailedWorkerCheckpointKeepsLeaseAcrossRetry`）；过期分支（`~(task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a)`）无条件投入 `PauseHandoffFailedPkt(a)`，且不修改 `worker_active`/`worker_completed`/`failed_pause_settled`/`exec_count`；
     15. `WorkerCompletePauseHandoff(a, p)`：`PauseCheckpointAckPkt(a, p) \in rpc_inflight` -> 消费 `PauseCheckpointAckPkt(a, p)`；若 `[attempt |-> a, proc |-> p] \in worker_active /\ p = worker_process` 则移出 `worker_active`、写入 `worker_completed` 并投入 `PauseHandoffDonePkt(a)`；否则（期间已被 `Complete`/`Abort`/`SelfFence` 改变）投入 `PauseHandoffFailedPkt(a)`；
     16. `TaskPauseAfterHandoff(a)`：`PauseHandoffDonePkt(a) \in rpc_inflight` -> 消费 `PauseHandoffDonePkt(a)`；若 `task_status \in {"LAUNCHING", "RUNNING"} /\ graceful_pause_pending /\ active_attempt = a` 则转 `task_status' = "PAUSING"`、`pending_releases' = pending_releases \cup {a}`、`post_release' = "pause"`、`active_attempt' = NONE`、`bound_process' = NONE`、`graceful_pause_pending' = FALSE`；否则安全忽略（无活跃 `LAUNCHING` 的 `Found=false` 直停与成功 checkpoint 后 `RUNNING` 收口均覆盖）；
     17. `TaskPauseHandoffFailed(a)`：`PauseHandoffFailedPkt(a) \in rpc_inflight` -> 消费 `PauseHandoffFailedPkt(a)`；仅当 `graceful_pause_pending /\ active_attempt = a` 时将 `graceful_pause_pending' = FALSE`（保持 `LAUNCHING`/`RUNNING` 与租约允许重试；若收到旧 attempt `a1` 的迟到失败包，绝不误清 `a2` 的 `graceful_pause_pending`！）；
   - **D. 直接/立即暂停与 Worker 中止（2 个）**：
     18. `TaskRequestPauseImmediate`（对齐 `nib/actor/task/domain/control.go:196-226`）：
         - 通道守卫：当 `task_status \in {"LAUNCHING", "RUNNING"}` 时允许 `rpc_inflight = {}`、全部为匹配 `StartTask(active_attempt, bound_process)` 或同 attempt 的 `StartExecution`/`Checkpoint`/`CompleteTask`/`WaitForHuman`、或有界暂停竞态混合集（全部为同 attempt 暂停握手包 `PauseTask`/`PauseCheckpoint`/`PauseCheckpointAck`/`PauseHandoffDone`/`PauseHandoffFailed` 或同 attempt `CompleteTask`，且 `Cardinality(rpc_inflight) = 1` 或 `Cardinality = 2` 且恰含 1 个 `CompleteTask`）、或有界 `StartTask+pause` 配对（`Cardinality(rpc_inflight) = 2` 且恰含 1 个匹配 `StartTask(active_attempt, bound_process)` 与 1 个同 attempt 暂停握手包；QC-006/QC-001/QC-003：优雅暂停握手在途、与完成回调并存或与绑定 `LAUNCHING` 的 `StartTask` 并存时立即暂停仍可 win control-first 并发）；其他状态不受限；
         - `task_status \in {"QUEUED", "WAITING_HUMAN", "LAUNCHING", "RUNNING"} \/ (task_status = "PAUSING" /\ post_release # "pause")`：
           - 若 `task_status \in {"LAUNCHING", "RUNNING"}`（此时 `active_attempt # NONE`）：转 `task_status' = "PAUSING"`、`pending_releases' = pending_releases \cup {active_attempt}`、`post_release' = "pause"`、投入 `AbortTaskPkt(active_attempt, bound_process)`、`active_attempt' = NONE`、`bound_process' = NONE`、`graceful_pause_pending' = FALSE`；
           - 若 `task_status = "PAUSING"`：仅覆写 `post_release' = "pause"`；
           - 若 `task_status \in {"QUEUED", "WAITING_HUMAN"}`：直接转 `task_status' = "PAUSED"`、`graceful_pause_pending' = FALSE`；
     19. `WorkerHandleAbortTask(a, p)`：`AbortTaskPkt(a, p) \in rpc_inflight` -> 消费 `AbortTaskPkt(a, p)`；若 `[attempt |-> a, proc |-> p] \in worker_active /\ p = worker_process`，移出 `worker_active` 并写入 `worker_completed`（绝不发 `CompleteTask`）；
   - **E. `TaskActor` 围栏回调处理（4 个）**：
     20. `TaskHandleStartExecution(a)`：消费 `StartExecutionPkt(a)`；仅当 `task_status = "LAUNCHING" /\ active_attempt = a` 时置 `task_status' = "RUNNING"`，其余一律安全丢弃；
     21. `TaskHandleCheckpoint(a)`：消费 `CheckpointPkt(a)`；仅当 `task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a` 时接受并置 `task_status' = "RUNNING"`（对齐 `nib/actor/task/domain/checkpoint.go:39`，允许 `LAUNCHING -> RUNNING` 晋升），其余（含 `PAUSING`/`PAUSED`/`WAITING_HUMAN`/终态/旧 attempt）一律安全丢弃；
     22. `TaskHandleComplete(a)`：消费 `CompleteTaskPkt(a)`；仅当 `task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a` 时转 `task_status' = "SUCCEEDED"`、`terminal_status' = "SUCCEEDED"`、`pending_releases' = pending_releases \cup {a}`、`active_attempt' = NONE`、`bound_process' = NONE`、`graceful_pause_pending' = FALSE`；其余（含已终态 `CANCELED` 或旧 attempt）一律安全丢弃；
     23. `TaskHandleWaitHuman(a)`：消费 `WaitForHumanPkt(a)`；仅当 `task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a` 时转 `task_status' = "PAUSING"`、`pending_releases' = pending_releases \cup {a}`、`post_release' = "wait_human"`、`active_attempt' = NONE`、`bound_process' = NONE`、`graceful_pause_pending' = FALSE`；其余一律安全丢弃；
   - **F. 人机决策、恢复、取消与槽位释放确认（4 个）**：
     24. `TaskSubmitDecision`：`task_status = "WAITING_HUMAN"` -> `task_status' = "DECISION_ANSWERED"`；
     25. `TaskResume`：`task_status \in {"PAUSED", "DECISION_ANSWERED"} /\ pending_releases = {}` -> `task_status' = "QUEUED"`；
     26. `TaskCancel`：`terminal_status = "none"` 且当 `active_attempt # NONE` 时 `rpc_inflight = {}` 或全部为匹配 `StartTask(active_attempt, bound_process)` 或同 attempt 的 `StartExecution`/`Checkpoint`/`CompleteTask`/`WaitForHuman`，或有界暂停竞态混合集（全部为同 attempt 暂停握手包 `PauseTask`/`PauseCheckpoint`/`PauseCheckpointAck`/`PauseHandoffDone`/`PauseHandoffFailed` 或同 attempt `CompleteTask`，且 `Cardinality(rpc_inflight) = 1` 或 `Cardinality = 2` 且恰含 1 个 `CompleteTask`），或有界 `StartTask+pause` 配对（`Cardinality(rpc_inflight) = 2` 且恰含 1 个匹配 `StartTask(active_attempt, bound_process)` 与 1 个同 attempt 暂停握手包；QC-003），`active_attempt = NONE` 时不受通道限 -> `task_status' = "CANCELED"`、`terminal_status' = "CANCELED"`、`graceful_pause_pending' = FALSE`、`post_release' = "none"`；若 `active_attempt # NONE` 则 `pending_releases' = pending_releases \cup {active_attempt}`、投入 `AbortTaskPkt(active_attempt, bound_process)` 并清空 `active_attempt`/`bound_process`（QC-006/QC-001/QC-003：优雅暂停包在途、与在途完成回调并存或与绑定 `LAUNCHING` 的 `StartTask` 并存时仍可独立取消并先于完成收口，迟到 checkpoint 经 `TaskHandlePauseCheckpoint` 过期分支安全拒绝，对齐 `nib/server/handlers.go:296-305,443-451`）；
     27. `TaskConfirmRelease(a)`：`a \in pending_releases` -> `pending_releases' = pending_releases \ {a}`；若 `task_status = "PAUSING" /\ (pending_releases \ {a}) = {}` 则按 `post_release` 精确收敛至 `"QUEUED"` / `"PAUSED"` / `"WAITING_HUMAN"` 并置 `post_release' = "none"`！

3. **弱公平性（严禁对 6 个外部/故障动作施加 `WF_vars` 或 `SF_vars`！）**：
   `Spec` **仅**对全部 14 个系统内部消息/释放消费动作施加 `WF_vars`：
   - `TaskConfirmRelease(a)`、`TaskHandleStartExecution(a)`、`TaskHandleCheckpoint(a)`、`TaskHandleComplete(a)`、`TaskHandleWaitHuman(a)`；
   - `WorkerHandlePauseTask(a, p)`、`TaskHandlePauseCheckpoint(a, p)`、`WorkerCompletePauseHandoff(a, p)`、`TaskPauseAfterHandoff(a)`、`TaskPauseHandoffFailed(a)`；
   - `WorkerHandleAbortTask(a, p)`、`WorkerAcceptStartTask(a, p)`、`WorkerDedupeStartTask(a, p)`、`WorkerRejectStaleStartTask(a, p)`。
   **严禁**对 `TaskCancel`、`WorkerSelfFenceRotate`、`TaskOnWorkerDead`、`NetworkDuplicateStartTask`、`ControllerRequestGracefulPause`、`TaskRequestPauseImmediate` 施加 `WF_vars` 或 `SF_vars`！

4. **6 条默认验证义务（5 条 `INVARIANTS` 含 `TypeOK` + 1 条 `PROPERTIES`）**：
   ```tla
   \* 1. At most one non-fenced active attempt executes on the worker. Normal
   \*    dispatch duplicates are absorbed by active/completed dedupe; a failed
   \*    graceful-pause settlement retires the execution without completion
   \*    dedupe, retains exec_count as execution history, and records the retired
   \*    handle in failed_pause_settled to authorize exactly one same-lease replay.
   \*    Any unauthorized duplicate reaching exec_count = 2 without that retained
   \*    failed-pause settlement record violates this invariant.
   ClusterInv_AtMostOneLiveAttempt ==
       /\ Cardinality(worker_active) <= 1
       /\ \A r \in worker_active : r.proc = worker_process
       /\ worker_active \cap worker_completed = {}
       /\ \A a \in Attempts : exec_count[a] <= 2
       /\ \A a \in Attempts : (exec_count[a] = 2) =>
           (\E p \in Processes : [attempt |-> a, proc |-> p] \in failed_pause_settled)

   \* 2. Terminal state is irreversible: terminal_status always agrees with
   \*    task_status, holds zero active bindings/graceful pause, and never regresses.
   ClusterInv_TerminalImmutable ==
       /\ (terminal_status = "SUCCEEDED") =>
           (task_status = "SUCCEEDED" /\ active_attempt = NONE /\ bound_process = NONE /\ ~graceful_pause_pending)
       /\ (terminal_status = "CANCELED") =>
           (task_status = "CANCELED" /\ active_attempt = NONE /\ bound_process = NONE /\ ~graceful_pause_pending)
       /\ (task_status \in {"SUCCEEDED", "CANCELED"}) => (terminal_status = task_status)

   \* 3. Waiting/paused states hold zero active leases/graceful pause, and
   \*    graceful_pause_pending is strictly confined to a bound LAUNCHING or
   \*    RUNNING attempt while its worker-first handshake resolves.
   ClusterInv_WaitingAndPausedProtected ==
       /\ (task_status \in {"WAITING_HUMAN", "DECISION_ANSWERED", "PAUSED"}) =>
           (active_attempt = NONE /\ bound_process = NONE /\ pending_releases = {} /\ ~graceful_pause_pending)
       /\ graceful_pause_pending =>
           (task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt # NONE /\ bound_process # NONE)

   \* 4. PAUSING always retains at least one pending release obligation and a
   \*    non-empty post_release target; pending_releases only exists in PAUSING/terminal.
   ClusterInv_ReleaseObligationPreserved ==
       /\ (task_status = "PAUSING") => (pending_releases # {} /\ active_attempt = NONE)
       /\ (task_status = "PAUSING") <=> (post_release # "none")
       /\ (pending_releases # {}) => (task_status \in {"PAUSING", "SUCCEEDED", "CANCELED"})

   \* 5. Cross-actor liveness: every graceful pause handshake eventually resolves
   \*    (never wedged), and every PAUSING or terminal task drains all releases.
   ClusterLive_PauseAndTerminalConverge ==
       /\ (graceful_pause_pending) ~> (~graceful_pause_pending)
       /\ (task_status = "PAUSING") ~> (task_status \in {"QUEUED", "PAUSED", "WAITING_HUMAN", "CANCELED"} /\ pending_releases = {})
       /\ (terminal_status # "none") ~> (pending_releases = {})
   ```

### 步骤 3.3：最小测试夹具与单元测试

1. 在 `nib/specgen/testdata/task_worker/` 创建最小合法的 `task_spec.go`（`//sofa:actor type=TaskActor`）、`worker_spec.go`（`//sofa:actor type=TaskWorkerActor`）与 `task_worker_compose.go`（`//sofa:compose name=TaskWorkerCluster pattern=task_worker specs=task_spec.go,worker_spec.go`）；
2. 在 `nib/specgen/gen_compose_task_worker_test.go`（声明 **`package specgen_test`**，直接复用 `gen_compose_test.go` 中的 `parseFixtureCompose`、`mutateFixture`、`varsOf`、`nextActionNames`、`actionBody`、`laneAssignments`、`laneUnchanged`、`assertByteStable`，**不修改 `gen_compose_test.go`**）编写以下 15 条四维单元测试，确保 `go test -race -count=1 ./nib/specgen/...` 全绿。

---

## 4. 绵密四维测试用例设计（`nib/specgen/gen_compose_task_worker_test.go` 全部 15 条必写生成器测试 + `gen_compose_task_worker_formal_test.go` 3 条 `//go:build formal` TLC 控制）

#### A. 主流程（Happy Path）
1. **`TestGenerateCompose_TaskWorkerClusterRendersAllActionsAndObligations`**：解析 `testdata/task_worker/task_worker_compose.go` 并调用 `specgen.GenerateCompose(unit)`，断言 `.tla` 包含全部 **27 个动作**、**19 个变量**与 **6 条默认义务**及 QC-004 规范通道守卫（`TaskBindAndDispatch`/`NetworkDuplicateStartTask` 空通道、回调匹配 `AbortTask`、`ControllerRequestGracefulPause` 空通道或唯一匹配 `StartTask`、`TaskRequestPauseImmediate`/`TaskCancel` 同 attempt 守卫含全部暂停握手包、有界暂停+`CompleteTask` 混合分支与有界 `StartTask+pause` 配对分支、`WorkerEmitComplete` 活跃执行暂停包分支、`WorkerSelfFenceRotate` 活跃状态与 `worker_active # {}` 守卫、`NetworkDuplicateStartTask` `{"LAUNCHING", "RUNNING", "SUCCEEDED"}` 状态界），`.cfg` 包含全部 **5 个 `INVARIANTS`**（含 `TypeOK`）与 **1 个 `PROPERTIES`**，且 `assertByteStable` 二次生成逐字节稳定。
2. **`TestGenerateCompose_TaskWorkerClusterEveryActionConstrainsEveryLane`**：直接复用 `gen_compose_test.go:974`（正则 `1014–1017`）的 `varsOf`/`nextActionNames`/`actionBody`/`laneAssignments`/`laneUnchanged` 校验逻辑，断言 `taskWorkerModuleTemplate` 中**全部 27 个动作**均显式约束全部 19 个变量（零隐式自由变量、零 `IN /\ var' =` 同行违规、零 `UNCHANGED vars` 简写、`Next ==` 零空行）。
3. **`TestGenerateCompose_TaskWorkerClusterCrossDirectorySpecPathResolution`**：在临时目录模拟 `contracts/actors/task_worker_compose.go` 引用 `specs=task_spec.go,../../nib/contracts/workerstate/worker_state_spec.go`，断言 `ParseComposeFile` 正确解析出 `Participants = [TaskActor, TaskWorkerActor]` 且 `filepath.Clean` 后无残留 `..`。

#### B. 典型错误流程（Typical Error Flows）
4. **`TestGenerateCompose_TaskWorkerRejectsMissingRequiredWire`**：删去 7 条必需 RPC 边中的任意一条（表驱动测 `StartTask`、`PauseTask`、`AbortTask`、`StartExecution`、`Checkpoint`、`CompleteTask`、`WaitForHuman`），断言 `GenerateCompose` 报错 `missing the <Op> edge`。
5. **`TestGenerateCompose_TaskWorkerRejectsReversedEdgeDirection`**：反转 `StartTask`（`TaskWorkerActor -> TaskActor`）或 `CompleteTask`（`TaskActor -> TaskWorkerActor`），断言报错 `must run ... got ...`。
6. **`TestGenerateCompose_TaskWorkerRejectsMissingStartTaskReplyDomain`**：删去 `//tla:wire_reply StartTask = {Accepted, Duplicate, Stale}` 中的 `Duplicate` 或 `Stale`，断言报错 `does not declare`。
7. **`TestGenerateCompose_TaskWorkerRejectsClockAndOutboxAndUnmodelledEdge`**：尝试加 `//tla:logical_clock`、`actorspec.WireOutbox` 或未建模边（如 `ReportSuspect`），断言全部显式报错拒绝。

#### C. 对抗性边缘情况（Adversarial Edge Cases）
8. **`TestGenerateCompose_TaskWorkerNoVacuousExternalFairness`**：解析生成的 `Spec ==` 段，逐行扫描所有包含 `WF_vars(` 或 `SF_vars(` 的公平性子句（覆盖参数化 `\E a \in Attempts ... : Action(...)` 写法，杜绝子串匹配假阴性！），断言其中**没有任何一行**引用 6 个禁加公平性的外部/故障动作名（`TaskCancel`、`WorkerSelfFenceRotate`、`TaskOnWorkerDead`、`NetworkDuplicateStartTask`、`ControllerRequestGracefulPause`、`TaskRequestPauseImmediate`）。
9. **`TestGenerateCompose_TaskWorkerTwoPhaseGracefulPausePreservesRunningForCheckpoint`**：断言 `ControllerRequestGracefulPause` 允许绑定租约的 `LAUNCHING`/`RUNNING` 且保持 `task_status` 不变、`WorkerHandlePauseTask` 对活跃预留发射 `PauseCheckpointPkt`，对无活跃句柄且未结算失败发射 `PauseHandoffDonePkt`（`Found=false` 直停），对保留失败 handoff/错误进程重放 `PauseHandoffFailedPkt`、`TaskHandlePauseCheckpoint` 接受 `LAUNCHING`/`RUNNING` 并以成功 checkpoint 晋升 `RUNNING` 及发射 `PauseCheckpointAckPkt`、`TaskPauseAfterHandoff` 支持 `LAUNCHING`/`RUNNING`、pending-pause 不变量允许绑定 `LAUNCHING`、`TaskPauseHandoffFailed` 仅在 `active_attempt = a` 时清 `graceful_pause_pending` 并保留租约，且 `ClusterLive_PauseAndTerminalConverge` 包含 `(graceful_pause_pending) ~> (~graceful_pause_pending)`；并含 QC-006/QC-001 竞态回归子测试，对每个在途暂停握手包及 `LAUNCHING` 场景求值 `TaskRequestPauseImmediate`/`TaskCancel` 的生成守卫（允许同 attempt singleton、与同 attempt `CompleteTask` 的有界混合及与匹配 `StartTask` 的有界二包配对，拒绝跨 attempt、错误进程、cardinality-3 与超界混合），断言两者仍登记 `pending_releases` + 追加 `AbortTaskPkt`、可 control-first 胜出（`PAUSING`/`CANCELED`），迟到 checkpoint 走过期分支且保留租约/终态、`TaskConfirmRelease` 无需等待旧暂停包即可排空 `pending_releases`；同时断言失败暂停结算不写 `worker_completed`、保留 `exec_count`、写入 `failed_pause_settled`，`WorkerAcceptStartTask` 仅对失败结算记录约束一次重放（`([a,p] \in failed_pause_settled) => (exec_count[a] = 1)`），且 `ClusterInv_AtMostOneLiveAttempt` 用 `failed_pause_settled` 证据显式区分授权重放与未授权重复。
10. **`TestGenerateCompose_TaskWorkerRejectsCustomTemporalAsInvariant`**：将 `//tla:invariant ClusterLive_PauseAndTerminalConverge` 或不存在算子注入声明，断言被 `validateObligations` 拒绝。

#### D. 安全与隔离场景（Security & Isolation）
11. **`TestGenerateCompose_TaskWorkerStaleProcessAndFencedCallbackIsolation`**：断言生成的模板中 `WorkerAcceptStartTask` 强制 `p = worker_process` 且 `WorkerRejectStaleStartTask` 不修改 `exec_count`/`failed_pause_settled`/`worker_active`；`TaskHandleComplete`/`TaskHandleCheckpoint`/`TaskHandleWaitHuman` 全部强制 `active_attempt = a` 且在 `terminal_status # "none"` 时零状态写入；`TaskCancel` 在 `active_attempt # NONE` 时必投入 `AbortTaskPkt`。
12. **`TestGenerateCompose_TaskWorkerSymbolCollisionAndIdentifierInjectionBlocked`**：注入企图覆盖保留符的 `//tla:model_set Init = {x}` 或非法 TLA+ 标识符 `//sofa:compose name=Bad-Name`，断言 fail-closed 报错拒绝。
13. **`TestGenerateCompose_TaskWorkerDropCompletedDedupMutationIsReachable`**（QC-001）：对生成模块的 `WorkerAcceptStartTask` 仅删除唯一的 `worker_completed` 守卫，断言守卫求值在普通完成后重放状态（`exec_count=1` 且无 `failed_pause_settled`）下由拒绝变为准入，并产生 `active ∩ completed` 与 `exec_count=2` 无 `failed_pause_settled` 证据的 `ClusterInv_AtMostOneLiveAttempt` 反例；同时断言已记录失败暂停重放在 `exec_count=1` 时准入一次、`exec_count=2` 时拒绝。
14. **`TestGenerateCompose_TaskWorkerRejectsNoncanonicalTopologySets`**（QC-002）：表驱动断言 `Attempts`/`Processes` 缺失元素、改名、额外或重复元素时 `GenerateCompose` 返回含 pattern/集合名/期望与实际集合的明确错误；断言 `{a2, a1}` 与 `{p2, p1}` 逆序声明仍成功生成且其他冻结模式不受影响。
15. **`TestGenerateCompose_TaskWorkerCompletionDuringGracefulPauseRace`**（QC-008）：对 `WorkerEmitComplete` 生成守卫求值，断言在 `graceful_pause_pending`、当前执行活跃且 `rpc_inflight` 含唯一同 attempt `PauseTask` 包时仍允许完成发射（同时保持空通道、匹配 `AbortTask` 与非活跃执行、其它非法槽位拒绝），并断言随后 `TaskHandleComplete` 在 `PauseTask` 包仍在途时仍可收口 `SUCCEEDED` 且保留租约/终态与待释放 obligation，迟到暂停包不会破坏终态或泄漏 `pending_releases`。

#### E. 可执行形式化 TLC 控制（`nib/specgen/gen_compose_task_worker_formal_test.go`，`//go:build formal`）

16. **`TestFormalTaskWorkerCluster_Positive`**（Stage 15 README rule 9）：解析 `testdata/task_worker/task_worker_compose.go` 并渲染交付模板，调用 pinned `tla2tools.jar` 以 `TaskWorkerCluster.cfg` 执行完整安全+活性 TLC，断言 exit code 0、探索到状态且 `DistinctStates <= 200,000`（规范夹具实测 `196,952`）、无任何 `violated` 报告。
17. **`TestFormalTaskWorkerCluster_LaunchingControlFirstRaceReachable`**（QC-003）：渲染交付模板并在最终 `====` 前注入两个见证不变量，分别验证 `Init -> TaskBindAndDispatch(p1) -> ControllerRequestGracefulPause -> TaskCancel` 与 `-> TaskRequestPauseImmediate` 的 `LAUNCHING` 控制先行状态可达；见证状态要求 `exec_count["a1"] = 0`、`worker_active = {}`、`worker_completed = {}`、`StartTaskPkt("a1","p1")`/`PauseTaskPkt("a1","p1")`/`AbortTaskPkt("a1","p1")` 同驻 `rpc_inflight`、`pending_releases = {"a1"}` 与 `CANCELED`/`PAUSING` 终态/暂停收口，调用 pinned TLC 断言 exit code 12、见证不变量违例且轨迹包含 `TaskBindAndDispatch`/`ControllerRequestGracefulPause` 与对应控制动作（实测数十 states，cancel/immediate_pause 约 62–69 states）。
18. **`TestFormalTaskWorkerCluster_CompletedDedupNegativeControl`**（QC-002）：渲染同一交付模板并仅将 `WorkerAcceptStartTask` 唯一的 `/\ [attempt |-> a, proc |-> p] \notin worker_completed` 守卫替换为 `/\ TRUE`，调用 pinned TLC 断言非零退出（exit code 12）、报告 `Invariant ClusterInv_AtMostOneLiveAttempt is violated`、探索轨迹包含第二次 `WorkerAcceptStartTask` 准入与 `NetworkDuplicateStartTask` 重放；生产 `contracts/actors/task_worker_compose.go` 声明与 `proofs.lock.json` 锁文件仍严格留待 Slice `261`。

---

## 5. 验收门禁清单（全部全绿方可提交本片）

1. `go test -race -count=1 ./nib/specgen/... ./internal/specgen/...` 全绿（含 15 条生成器测试与 3 条 `//go:build formal` TLC 控制，与既有全部 `merge_registry`/`task_registry`/`controller_task` 零回归）；
2. `go run ./cmd/nibboundary ./nib/...` 全绿；
3. `./scripts/verify-tla.ps1`（默认 `--check-lock`，**不加 `-Force`**；既有模型 0 漂移）全绿；
4. `go run ./scripts/check-go-quality.go` 全绿（`funlen <= 80`、`gocognit <= 30`、`deadcode` 零违规）。
