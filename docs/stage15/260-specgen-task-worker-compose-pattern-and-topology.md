# 分片 260：`nib/specgen` 新增 `task_worker` 组合模式（`TaskActor × TaskWorkerActor` 冻结模板与拓扑校验）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [task-dispatch-formal-hardening-design.md](./task-dispatch-formal-hardening-design.md)（尤其是 §2.1 与 §3.4）。
> **所属阶段**：阶段 C（`TaskWorkerCluster` 跨 Actor 执行/暂停/人机/终态组合协议）
> **前置依赖**：无（与阶段 B 的 `256`–`259` 并行推进；分片 `261` 才引用真实的 `worker_state_spec.go`）。
> **工作量预算**：`C=3, B=2, L=1 (nib/specgen/gen_compose.go 校验扩展 + 全新独立模板文件 gen_compose_task_worker_template.go), S=2, G=0 => SWU=8`（上限 `<=10`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在 `nib/specgen` 中新增第 4 个冻结跨 Actor 组合模式 `ComposePatternTaskWorker = "task_worker"`，用于在分片 `261` 对 `TaskActor × TaskWorkerActor` 执行派发/重传 Fencing、两阶段协作暂停 vs 直接/立即暂停与取消、人机决策、终态不可逆与零槽位释放泄漏进行全量 TLC 穷举证明，且严格避免组合爆炸（目标状态数 `<= 200,000`，预估 `10k–80k`）：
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
       - **派发与重试 Fencing**：`StartTask(a, p)` 超时重传（每 attempt 至多 1 次网络重传，覆盖在途重复、快速完成后重复、终态后重复与轮转后重复，均被 `worker_completed` 幂等吸收或被 `p # worker_process` 围栏拒止）、`WorkerSelfFenceRotate`（`p1 -> p2` 单向轮转）、`TaskOnWorkerDead`（转 `PAUSING` + 写 `pending_releases` + 释放后重排）、新 attempt `a2` 执行期间旧 attempt `a1` 延迟上报 `StartExecution`/`Checkpoint`/`CompleteTask`/`WaitForHuman` 均被 `TaskActor` 围栏拒止；
       - **真实两阶段协作暂停 vs 直接/立即暂停与取消竞态**：严格对齐真实代码路径——
         - 协作暂停（`nib/server/handlers.go:139-151` `handlePauseTask` -> `forwardWorkerPause` -> `Tasks.PauseTask`；`nib/worker/handlers.go:199-215` & `nib/worker/execute.go:548-575`；`nib/actor/task/domain/checkpoint.go:19-20`）：`ControllerRequestGracefulPause` 置 `graceful_pause_pending = TRUE` 并向 worker 发 `PauseTask`（**`TaskActor` 保持 `RUNNING` 以允许 worker 提交暂停 `Checkpoint`**），通过严格的 4 步串行握手 `PauseTaskPkt -> PauseCheckpointPkt -> PauseCheckpointAckPkt -> PauseHandoffDonePkt`（或任一步失败转 `PauseHandoffFailedPkt` 解锁 `graceful_pause_pending` 而不卡死重试，对应 `TestPauseTaskFailedWorkerCheckpointKeepsLease`），真正实现可证伪的两阶段因果与跨 Actor 活性；
         - 直接/立即暂停（`nib/actor/task/domain/control.go:183-233` 直接 `TaskActor.PauseTask`，支持 `QUEUED`/`WAITING_HUMAN`/`LAUNCHING`/`RUNNING`/`PAUSING` 覆写 `post_release`）与取消+中止（`nib/server/handlers.go:296-305,443-451` `handleCancelTask` -> `forwardWorkerAbort` 发 `AbortTask`）：均立即下发 `AbortTaskPkt` 并登记 `pending_releases`，与在途 `CompleteTask`/`Checkpoint` 自由竞态；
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
| Create | `nib/specgen/gen_compose_task_worker_test.go` | 12 条四维单元测试（`package specgen_test`，直接复用 `gen_compose_test.go` 全部解析与正则校验辅助函数，不修改 `gen_compose_test.go`） |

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

### 步骤 3.2：`nib/specgen/gen_compose_task_worker_template.go` 精确 TLA+ 模板契约

> **状态空间与无组合爆炸数学护栏（目标 `<= 200,000`，预估 `15k–80k`）**：
> - `TaskBindAndDispatch(p)` 仅允许 `p = worker_process \/ p = "p1"`（轮转前只派发 `"p1"`，不凭空派发未诞生的 `"p2"`；轮转后既可派发新鲜 `"p2"`，也可派发缓存陈旧的 `"p1"`）；
> - `NetworkDuplicateStartTask(a, p)` 通过 `dispatched` + `dup_sent` 严格限定**每个 attempt 至多产生 1 次网络重传**，仍完整覆盖在途重传、快速完成后重传、终态后重传与轮转后重传（且分片 `261` 删除 `worker_completed` 负向变异时依然 100% 可达！）；
> - 活跃句柄的 `WorkerEmitStartExecution` 与常规 `WorkerEmitCheckpoint` 通过 `start_exec_emitted` / `ckpt_emitted` 各自限定**每 attempt 至多发射 1 次**；被隔离的幽灵句柄 `[a, p] \in worker_fenced` 在发射任意 1 条迟到回调时**确定性地移出 `worker_fenced`**（单次迟到回调后退场，杜绝多包并发堆积）；
> - 协作暂停握手采用严格的 4 步串行消费链（`PauseTaskPkt -> PauseCheckpointPkt -> PauseCheckpointAckPkt -> PauseHandoffDonePkt/PauseHandoffFailedPkt`），每步先消费前驱包再产生后继包，任意时刻 `rpc_inflight` 中至多存在 1 个暂停握手包！

1. **模块头部、占位符、`PacketSet`、`TypeOK` 与 `Init`（规范模型集约定：`Attempts == {"a1", "a2"}`、`Processes == {"p1", "p2"}`）**：
   ```tla
   ---- MODULE %MODULE% ----
   EXTENDS Naturals, FiniteSets

   %DIRECTIVES%

   \* Declared reply domains: %REPLY_DOMAINS%

   VARIABLES task_status, active_attempt, next_attempt, bound_process,
             pending_releases, post_release, graceful_pause_pending,
             terminal_status, worker_process, worker_active, worker_fenced,
             worker_completed, exec_count, dispatched, dup_sent,
             start_exec_emitted, ckpt_emitted, rpc_inflight

   vars == <<task_status, active_attempt, next_attempt, bound_process,
             pending_releases, post_release, graceful_pause_pending,
             terminal_status, worker_process, worker_active, worker_fenced,
             worker_completed, exec_count, dispatched, dup_sent,
             start_exec_emitted, ckpt_emitted, rpc_inflight>>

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
       /\ exec_count = [a \in Attempts |-> 0]
       /\ dispatched = {}
       /\ dup_sent = {}
       /\ start_exec_emitted = {}
       /\ ckpt_emitted = {}
       /\ rpc_inflight = {}
   ```

2. **全部 27 个核心动作（每个动作必须显式约束全部 18 个变量）**：
   - **A. 派发与重试 Fencing（5 个）**：
     1. `TaskBindAndDispatch(p)`：`task_status = "QUEUED" /\ next_attempt \in Attempts /\ pending_releases = {} /\ (p = worker_process \/ p = "p1")` -> `task_status' = "LAUNCHING"`、`active_attempt' = next_attempt`、`bound_process' = p`、`next_attempt' = NextAttempt(next_attempt)`、`dispatched' = dispatched \cup {[attempt |-> next_attempt, proc |-> p]}`、`rpc_inflight' = rpc_inflight \cup {StartTaskPkt(next_attempt, p)}`；
     2. `NetworkDuplicateStartTask(a, p)`：`[attempt |-> a, proc |-> p] \in dispatched /\ a \notin dup_sent /\ StartTaskPkt(a, p) \notin rpc_inflight` -> `dup_sent' = dup_sent \cup {a}`、`rpc_inflight' = rpc_inflight \cup {StartTaskPkt(a, p)}`；
     3. `WorkerAcceptStartTask(a, p)`：`StartTaskPkt(a, p) \in rpc_inflight /\ p = worker_process /\ [attempt |-> a, proc |-> p] \notin worker_active /\ [attempt |-> a, proc |-> p] \notin worker_completed /\ Cardinality(worker_active) = 0` -> 消费请求，加入 `worker_active`，`exec_count' = [exec_count EXCEPT ![a] = ClampExec(@ + 1)]`；
     4. `WorkerDedupeStartTask(a, p)`：`StartTaskPkt(a, p) \in rpc_inflight /\ p = worker_process /\ ([attempt |-> a, proc |-> p] \in worker_active \/ [attempt |-> a, proc |-> p] \in worker_completed)` -> 消费请求，**不修改 `exec_count`/`worker_active`**；
     5. `WorkerRejectStaleStartTask(a, p)`：`StartTaskPkt(a, p) \in rpc_inflight /\ p # worker_process` -> 消费请求，**不修改 `exec_count`/`worker_active`**；
   - **B. Worker 执行回调、自围栏轮转与失联（6 个）**：
     6. `WorkerEmitStartExecution(a, p)`：
        - 活跃分支（`[attempt |-> a, proc |-> p] \in worker_active /\ a \notin start_exec_emitted`）：投入 `StartExecutionPkt(a)` 并置 `start_exec_emitted' = start_exec_emitted \cup {a}`；
        - 幽灵分支（`[attempt |-> a, proc |-> p] \in worker_fenced`）：投入 `StartExecutionPkt(a)` 并确定性退场 `worker_fenced' = worker_fenced \ {[attempt |-> a, proc |-> p]}`；
     7. `WorkerEmitCheckpoint(a, p)`：
        - 活跃分支（`[attempt |-> a, proc |-> p] \in worker_active /\ a \notin ckpt_emitted`）：投入 `CheckpointPkt(a)` 并置 `ckpt_emitted' = ckpt_emitted \cup {a}`；
        - 幽灵分支（`[attempt |-> a, proc |-> p] \in worker_fenced`）：投入 `CheckpointPkt(a)` 并确定性退场 `worker_fenced' = worker_fenced \ {[attempt |-> a, proc |-> p]}`；
     8. `WorkerEmitComplete(a, p)`：
        - 活跃分支（`[attempt |-> a, proc |-> p] \in worker_active`）：移出 `worker_active`、写入 `worker_completed`、投入 `CompleteTaskPkt(a)`；
        - 幽灵分支（`[attempt |-> a, proc |-> p] \in worker_fenced`）：移出 `worker_fenced`（不写 `worker_completed`）、投入 `CompleteTaskPkt(a)`；
     9. `WorkerEmitWaitHuman(a, p)`：
        - 活跃分支（`[attempt |-> a, proc |-> p] \in worker_active`）：移出 `worker_active`、写入 `worker_completed`、投入 `WaitForHumanPkt(a)`；
        - 幽灵分支（`[attempt |-> a, proc |-> p] \in worker_fenced`）：移出 `worker_fenced`（不写 `worker_completed`）、投入 `WaitForHumanPkt(a)`；
     10. `WorkerSelfFenceRotate`：`worker_process = "p1"` -> `worker_process' = "p2"`、`worker_fenced' = worker_fenced \cup worker_active`、`worker_active' = {}`、`worker_completed' = {}`；
     11. `TaskOnWorkerDead`：`task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt # NONE` -> `task_status' = "PAUSING"`、`pending_releases' = pending_releases \cup {active_attempt}`、`post_release' = "requeue"`、`active_attempt' = NONE`、`bound_process' = NONE`、`graceful_pause_pending' = FALSE`；
   - **C. 真实两阶段协作暂停 4 步握手（6 个）**：
     12. `ControllerRequestGracefulPause`：`task_status = "RUNNING" /\ ~graceful_pause_pending /\ active_attempt # NONE /\ bound_process # NONE` -> `graceful_pause_pending' = TRUE`、`rpc_inflight' = rpc_inflight \cup {PauseTaskPkt(active_attempt, bound_process)}`（**保持 `task_status = "RUNNING"`！**）；
     13. `WorkerHandlePauseTask(a, p)`：`PauseTaskPkt(a, p) \in rpc_inflight` -> 消费 `PauseTaskPkt(a, p)`；若 `[attempt |-> a, proc |-> p] \in worker_active /\ p = worker_process` 则投入 `PauseCheckpointPkt(a, p)`（保持 `[a, p]` 在 `worker_active` 等待确认）；否则投入 `PauseHandoffFailedPkt(a)`（绝不卡死 `graceful_pause_pending`！）；
     14. `TaskHandlePauseCheckpoint(a, p)`：`PauseCheckpointPkt(a, p) \in rpc_inflight` -> 消费 `PauseCheckpointPkt(a, p)`；若 `task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a` 则设 `task_status' = "RUNNING"` 并投入 `PauseCheckpointAckPkt(a, p)`；否则投入 `PauseHandoffFailedPkt(a)`（对齐 `TestPauseTaskFailedWorkerCheckpointKeepsLease`）；
     15. `WorkerCompletePauseHandoff(a, p)`：`PauseCheckpointAckPkt(a, p) \in rpc_inflight` -> 消费 `PauseCheckpointAckPkt(a, p)`；若 `[attempt |-> a, proc |-> p] \in worker_active /\ p = worker_process` 则移出 `worker_active`、写入 `worker_completed` 并投入 `PauseHandoffDonePkt(a)`；否则（期间已被 `Complete`/`Abort`/`SelfFence` 改变）投入 `PauseHandoffFailedPkt(a)`；
     16. `TaskPauseAfterHandoff(a)`：`PauseHandoffDonePkt(a) \in rpc_inflight` -> 消费 `PauseHandoffDonePkt(a)`；若 `task_status = "RUNNING" /\ graceful_pause_pending /\ active_attempt = a` 则转 `task_status' = "PAUSING"`、`pending_releases' = pending_releases \cup {a}`、`post_release' = "pause"`、`active_attempt' = NONE`、`bound_process' = NONE`、`graceful_pause_pending' = FALSE`；否则安全忽略；
     17. `TaskPauseHandoffFailed(a)`：`PauseHandoffFailedPkt(a) \in rpc_inflight` -> 消费 `PauseHandoffFailedPkt(a)`；仅当 `graceful_pause_pending /\ active_attempt = a` 时将 `graceful_pause_pending' = FALSE`（保持 `RUNNING` 允许重试；若收到旧 attempt `a1` 的迟到失败包，绝不误清 `a2` 的 `graceful_pause_pending`！）；
   - **D. 直接/立即暂停与 Worker 中止（2 个）**：
     18. `TaskRequestPauseImmediate`（对齐 `nib/actor/task/domain/control.go:196-226`）：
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
     26. `TaskCancel`：`terminal_status = "none"` -> `task_status' = "CANCELED"`、`terminal_status' = "CANCELED"`、`graceful_pause_pending' = FALSE`、`post_release' = "none"`；若 `active_attempt # NONE` 则 `pending_releases' = pending_releases \cup {active_attempt}`、投入 `AbortTaskPkt(active_attempt, bound_process)` 并清空 `active_attempt`/`bound_process`（对齐 `nib/server/handlers.go:296-305,443-451`）；
     27. `TaskConfirmRelease(a)`：`a \in pending_releases` -> `pending_releases' = pending_releases \ {a}`；若 `task_status = "PAUSING" /\ (pending_releases \ {a}) = {}` 则按 `post_release` 精确收敛至 `"QUEUED"` / `"PAUSED"` / `"WAITING_HUMAN"` 并置 `post_release' = "none"`！

3. **弱公平性（严禁对 6 个外部/故障动作施加 `WF_vars` 或 `SF_vars`！）**：
   `Spec` **仅**对全部 14 个系统内部消息/释放消费动作施加 `WF_vars`：
   - `TaskConfirmRelease(a)`、`TaskHandleStartExecution(a)`、`TaskHandleCheckpoint(a)`、`TaskHandleComplete(a)`、`TaskHandleWaitHuman(a)`；
   - `WorkerHandlePauseTask(a, p)`、`TaskHandlePauseCheckpoint(a, p)`、`WorkerCompletePauseHandoff(a, p)`、`TaskPauseAfterHandoff(a)`、`TaskPauseHandoffFailed(a)`；
   - `WorkerHandleAbortTask(a, p)`、`WorkerAcceptStartTask(a, p)`、`WorkerDedupeStartTask(a, p)`、`WorkerRejectStaleStartTask(a, p)`。
   **严禁**对 `TaskCancel`、`WorkerSelfFenceRotate`、`TaskOnWorkerDead`、`NetworkDuplicateStartTask`、`ControllerRequestGracefulPause`、`TaskRequestPauseImmediate` 施加 `WF_vars` 或 `SF_vars`！

4. **6 条默认验证义务（5 条 `INVARIANTS` 含 `TypeOK` + 1 条 `PROPERTIES`）**：
   ```tla
   \* 1. At most one non-fenced active attempt executes on the worker, and every
   \*    attempt executes at most once across network duplicates and retries.
   ClusterInv_AtMostOneLiveAttempt ==
       /\ Cardinality(worker_active) <= 1
       /\ \A r \in worker_active : r.proc = worker_process
       /\ \A a \in Attempts : exec_count[a] <= 1

   \* 2. Terminal state is irreversible: terminal_status always agrees with
   \*    task_status, holds zero active bindings/graceful pause, and never regresses.
   ClusterInv_TerminalImmutable ==
       /\ (terminal_status = "SUCCEEDED") =>
           (task_status = "SUCCEEDED" /\ active_attempt = NONE /\ bound_process = NONE /\ ~graceful_pause_pending)
       /\ (terminal_status = "CANCELED") =>
           (task_status = "CANCELED" /\ active_attempt = NONE /\ bound_process = NONE /\ ~graceful_pause_pending)
       /\ (task_status \in {"SUCCEEDED", "CANCELED"}) => (terminal_status = task_status)

   \* 3. Waiting/paused states hold zero active leases/graceful pause, and
   \*    graceful_pause_pending is strictly confined to RUNNING with an active binding.
   ClusterInv_WaitingAndPausedProtected ==
       /\ (task_status \in {"WAITING_HUMAN", "DECISION_ANSWERED", "PAUSED"}) =>
           (active_attempt = NONE /\ bound_process = NONE /\ pending_releases = {} /\ ~graceful_pause_pending)
       /\ graceful_pause_pending =>
           (task_status = "RUNNING" /\ active_attempt # NONE /\ bound_process # NONE)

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
2. 在 `nib/specgen/gen_compose_task_worker_test.go`（声明 **`package specgen_test`**，直接复用 `gen_compose_test.go` 中的 `parseFixtureCompose`、`mutateFixture`、`varsOf`、`nextActionNames`、`actionBody`、`laneAssignments`、`laneUnchanged`、`assertByteStable`，**不修改 `gen_compose_test.go`**）编写以下 12 条四维单元测试，确保 `go test -race -count=1 ./nib/specgen/...` 全绿。

---

## 4. 绵密四维测试用例设计（`nib/specgen/gen_compose_task_worker_test.go`，全部 12 条必写）

#### A. 主流程（Happy Path）
1. **`TestGenerateCompose_TaskWorkerClusterRendersAllActionsAndObligations`**：解析 `testdata/task_worker/task_worker_compose.go` 并调用 `specgen.GenerateCompose(unit)`，断言 `.tla` 包含全部 **27 个动作**、**18 个变量**与 **6 条默认义务**，`.cfg` 包含全部 **5 个 `INVARIANTS`**（含 `TypeOK`）与 **1 个 `PROPERTIES`**，且 `assertByteStable` 二次生成逐字节稳定。
2. **`TestGenerateCompose_TaskWorkerClusterEveryActionConstrainsEveryLane`**：直接复用 `gen_compose_test.go:974`（正则 `1014–1017`）的 `varsOf`/`nextActionNames`/`actionBody`/`laneAssignments`/`laneUnchanged` 校验逻辑，断言 `taskWorkerModuleTemplate` 中**全部 27 个动作**均显式约束全部 18 个变量（零隐式自由变量、零 `IN /\ var' =` 同行违规、零 `UNCHANGED vars` 简写、`Next ==` 零空行）。
3. **`TestGenerateCompose_TaskWorkerClusterCrossDirectorySpecPathResolution`**：在临时目录模拟 `contracts/actors/task_worker_compose.go` 引用 `specs=task_spec.go,../../nib/contracts/workerstate/worker_state_spec.go`，断言 `ParseComposeFile` 正确解析出 `Participants = [TaskActor, TaskWorkerActor]` 且 `filepath.Clean` 后无残留 `..`。

#### B. 典型错误流程（Typical Error Flows）
4. **`TestGenerateCompose_TaskWorkerRejectsMissingRequiredWire`**：删去 7 条必需 RPC 边中的任意一条（表驱动测 `StartTask`、`PauseTask`、`AbortTask`、`StartExecution`、`Checkpoint`、`CompleteTask`、`WaitForHuman`），断言 `GenerateCompose` 报错 `missing the <Op> edge`。
5. **`TestGenerateCompose_TaskWorkerRejectsReversedEdgeDirection`**：反转 `StartTask`（`TaskWorkerActor -> TaskActor`）或 `CompleteTask`（`TaskActor -> TaskWorkerActor`），断言报错 `must run ... got ...`。
6. **`TestGenerateCompose_TaskWorkerRejectsMissingStartTaskReplyDomain`**：删去 `//tla:wire_reply StartTask = {Accepted, Duplicate, Stale}` 中的 `Duplicate` 或 `Stale`，断言报错 `does not declare`。
7. **`TestGenerateCompose_TaskWorkerRejectsClockAndOutboxAndUnmodelledEdge`**：尝试加 `//tla:logical_clock`、`actorspec.WireOutbox` 或未建模边（如 `ReportSuspect`），断言全部显式报错拒绝。

#### C. 对抗性边缘情况（Adversarial Edge Cases）
8. **`TestGenerateCompose_TaskWorkerNoVacuousExternalFairness`**：解析生成的 `Spec ==` 段，逐行扫描所有包含 `WF_vars(` 或 `SF_vars(` 的公平性子句（覆盖参数化 `\E a \in Attempts ... : Action(...)` 写法，杜绝子串匹配假阴性！），断言其中**没有任何一行**引用 6 个禁加公平性的外部/故障动作名（`TaskCancel`、`WorkerSelfFenceRotate`、`TaskOnWorkerDead`、`NetworkDuplicateStartTask`、`ControllerRequestGracefulPause`、`TaskRequestPauseImmediate`）。
9. **`TestGenerateCompose_TaskWorkerTwoPhaseGracefulPausePreservesRunningForCheckpoint`**：断言 `ControllerRequestGracefulPause` 保持 `task_status` 不变、`WorkerHandlePauseTask` 发射 `PauseCheckpointPkt` 而非直接发射 `PauseHandoffDonePkt`、`TaskHandlePauseCheckpoint` 接受 `RUNNING` 并发射 `PauseCheckpointAckPkt`、`TaskPauseHandoffFailed` 仅在 `active_attempt = a` 时清 `graceful_pause_pending`，且 `ClusterLive_PauseAndTerminalConverge` 包含 `(graceful_pause_pending) ~> (~graceful_pause_pending)`。
10. **`TestGenerateCompose_TaskWorkerRejectsCustomTemporalAsInvariant`**：将 `//tla:invariant ClusterLive_PauseAndTerminalConverge` 或不存在算子注入声明，断言被 `validateObligations` 拒绝。

#### D. 安全与隔离场景（Security & Isolation）
11. **`TestGenerateCompose_TaskWorkerStaleProcessAndFencedCallbackIsolation`**：断言生成的模板中 `WorkerAcceptStartTask` 强制 `p = worker_process` 且 `WorkerRejectStaleStartTask` 不修改 `exec_count`/`worker_active`；`TaskHandleComplete`/`TaskHandleCheckpoint`/`TaskHandleWaitHuman` 全部强制 `active_attempt = a` 且在 `terminal_status # "none"` 时零状态写入；`TaskCancel` 在 `active_attempt # NONE` 时必投入 `AbortTaskPkt`。
12. **`TestGenerateCompose_TaskWorkerSymbolCollisionAndIdentifierInjectionBlocked`**：注入企图覆盖保留符的 `//tla:model_set Init = {x}` 或非法 TLA+ 标识符 `//sofa:compose name=Bad-Name`，断言 fail-closed 报错拒绝。

---

## 5. 验收门禁清单（全部全绿方可提交本片）

1. `go test -race -count=1 ./nib/specgen/... ./internal/specgen/...` 全绿（含 12 条新测试与既有全部 `merge_registry`/`task_registry`/`controller_task` 零回归）；
2. `go run ./cmd/nibboundary ./nib/...` 全绿；
3. `./scripts/verify-tla.ps1`（默认 `--check-lock`，**不加 `-Force`**；既有模型 0 漂移）全绿；
4. `go run ./scripts/check-go-quality.go` 全绿（`funlen <= 80`、`gocognit <= 30`、`deadcode` 零违规）。
