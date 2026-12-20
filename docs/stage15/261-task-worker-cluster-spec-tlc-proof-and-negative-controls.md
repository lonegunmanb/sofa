# 分片 261：`contracts/actors/task_worker_compose.go`、TLC 全量证明与 7 条形式化负向变异反例

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [task-dispatch-formal-hardening-design.md](./task-dispatch-formal-hardening-design.md)（尤其是 §2.1 与 §3.4）。
> **所属阶段**：阶段 C（`TaskWorkerCluster` 跨 Actor 执行/暂停/人机/终态组合协议）
> **前置依赖**：分片 `255`（工具链跨目录发现与 `./verification/tla/...` 门禁）、分片 `257`（`nib/contracts/workerstate/worker_state_spec.go` 已落盘且声明 `//sofa:actor type=TaskWorkerActor`）、分片 `260`（`ComposePatternTaskWorker = "task_worker"` 模板与校验已合入）。
> **工作量预算**：`C=2, B=2, L=0 (零旧生产 Go 代码修改，仅新增强类型 compose 声明 + 自动生成 TLA 产物与锁账), S=3, G=2 (TLC 全量模型检验 + 7 条 //go:build formal 负向变异反例与 4 条增量/防漂移单测) => SWU=9`（上限 `<=10`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 新增强类型跨目录组合连线声明文件 `contracts/actors/task_worker_compose.go`，将 `contracts/actors/task_spec.go`（`TaskActor`）与 `nib/contracts/workerstate/worker_state_spec.go`（`TaskWorkerActor`）接入分片 `260` 的 `pattern=task_worker` 冻结组合模板；
  2. 通过增量命令 `go run ./cmd/sofa-spec-gen --verify --tla-out verification/tla/generated --update-lock` 生成 `verification/tla/generated/TaskWorkerCluster.{tla,cfg}` 并运行真实 `tlc2.TLC` 完成全量状态空间穷举证明，刷新 `verification/tla/generated/proofs.lock.json`（**硬红线：`distinct_states <= 200,000`**，且 `source_specs` 规范化后零 `..`、零改动其他既有模型指纹）；
  3. 在 `verification/tla/negative_control_stage15_task_worker_test.go`（`//go:build formal`，函数名全部严格以 `TestFormal_Stage15TaskWorkerCluster_` 开头以被 `verify-tla.{sh,ps1}` 和 CI 的 `-run TestFormal` 自动命中！）固化 **7 条形式化检验**（1 条正向状态数预算校验 + 6 条精确可达负向变异反例，逐一验证全部 5 条安全不变量与 1 条跨 Actor 活性属性均真实可证伪！）；
  4. 在 `verification/tla/task_worker_incremental_test.go`（常规单测，无需 `-tags formal`）固化 **4 条锁账与增量传播验证**（跨目录 `source_specs` 零 `..`、修改 `worker_state_spec.go` / `task_spec.go` / `task_worker_machine.gen.go` 自动触发 `SelectAffectedModels` / `AffectedModelNames` 选中 `TaskWorkerCluster`、防漂移与防路径穿越）。
- **严禁触碰的禁区**：
  - **严禁**手改 `verification/tla/generated/TaskWorkerCluster.{tla,cfg}` 或手写 `proofs.lock.json`（必须完全由 `go run ./cmd/sofa-spec-gen --verify --tla-out verification/tla/generated --update-lock` 生成！注意：`cmd/sofa-spec-gen` **没有** `--tla` 标志，传 `--tla` 会直接报 exit 2 崩溃！）；
  - **严禁**传递 `--force` 或 `SOFA_TLA_FORCE=1` 重跑无关历史模型（不传 `--base-ref` 且不传 `--force` 时，`SmartRunner` 在 `nib/tlcrunner/smart.go:171-208` 自动跳过指纹未变的历史模型，仅验证新增的 `"TaskWorkerCluster"` 并仅合并该条目进 `proofs.lock.json`）；
  - **严禁**省略形式化测试的 `TestFormal_` 前缀（CI 与 `verify-tla.{sh,ps1}` 固定传 `-run TestFormal`，漏写前缀会导致 7 条测试全部静默跳过！）；
  - **严禁**修改 `nib/` 下任何生产代码或 `contracts/actors/task_spec.go`（若 TLC 暴露模板边界缺陷，应回到分片 `260` 模板定位，绝不可放宽不变量来凑通过！）；
  - **严禁**在 `verification/tla/negative_control_stage15_task_worker_test.go` 中用空泛断言（如只检查 `ExitCode != 0` 或裸不变量名）代替精确义务短语（`"Invariant <Name> is violated"` / `"Temporal properties were violated"`）与反例轨迹动作断言（`assertStage13TraceContains`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `contracts/actors/task_worker_compose.go` | 强类型绑定 `TaskActorWorkerBindings`、`TaskWorkerClusterBindings` 与 `ComposeTaskAndWorker`（7 条 `actorspec.WireRPC`、`Attempts = {a1, a2}`、`Processes = {p1, p2}`、`StartTask = {Accepted, Duplicate, Stale}`） |
| Create (Generated) | `verification/tla/generated/TaskWorkerCluster.tla`、`verification/tla/generated/TaskWorkerCluster.cfg` | 由 `go run ./cmd/sofa-spec-gen --verify --tla-out verification/tla/generated --update-lock` 自动生成（禁止手改） |
| Modify (Generated) | `verification/tla/generated/proofs.lock.json` | 由上述同一条命令增量追加 `"TaskWorkerCluster"` 条目（`distinct_states <= 200,000`，其余既有模型条目逐字节不变） |
| Create | `verification/tla/negative_control_stage15_task_worker_test.go` | `//go:build formal`、`package tla`；复用 `negative_control_stage13_test.go` 全部 helper，固化 7 条 `TestFormal_Stage15TaskWorkerCluster_*` TLC 形式化检验（F1 状态数预算 + F2–F7 覆盖全部 5 条安全不变量与 1 条跨 Actor 活性） |
| Create | `verification/tla/task_worker_incremental_test.go` | 无 build tag、`package tla`；固化 4 条锁账完整性、跨目录增量传播（含单 Actor -> 组合 Actor 传染验证）、防篡改漂移与路径穿越安全单测 |

---

## 3. 保姆级实施步骤与精确契约

### 步骤 3.1：编写 `contracts/actors/task_worker_compose.go`

> **关键坑点提醒（`nib/specgen/compose.go:390-412` 参数位置绑定契约）**：
> `composeReceivers` 按形参顺序将 `ComposeTaskAndWorker` 第 2、第 3 个参数分别映射到 `specs=` 列表的第 1、第 2 个参与者！因此 `specs=task_spec.go,../../nib/contracts/workerstate/worker_state_spec.go` **必须**对应形参 `(c *actorspec.ClusterCtx, task TaskActorWorkerBindings, worker TaskWorkerClusterBindings)`，顺序颠倒会导致方向校验失败。
> 同时，`actorspec.WireRPC(c, caller, callee)` 通过剥离 `callee` 的 `On` 前缀提取操作名，因此被调方法必须严格命名为 `OnStartTask`、`OnPauseTask`、`OnAbortTask`、`OnStartExecution`、`OnCheckpoint`、`OnCompleteTask`、`OnWaitForHuman`。

完整文件内容可直接照抄落盘：

```go
package actors

import "github.com/lonegunmanb/sofa/nib/actorspec"

// Compose declaration for the TaskActor x TaskWorkerActor execution,
// cooperative/immediate pause, human-decision, and terminal-immutability
// cluster. The cross-directory specs= reference binds TaskActor with the
// pure memory-machine TaskWorkerActor spec under nib/contracts/workerstate.
//
//sofa:compose name=TaskWorkerCluster pattern=task_worker specs=task_spec.go,../../nib/contracts/workerstate/worker_state_spec.go
//tla:model_set Attempts = {a1, a2}
//tla:model_set Processes = {p1, p2}
//tla:wire_reply StartTask = {Accepted, Duplicate, Stale}

// TaskActorWorkerBindings anchors the TaskActor side of the TaskWorkerCluster
// RPC boundary (outbound control calls to TaskWorkerActor and inbound worker
// lifecycle callbacks).
type TaskActorWorkerBindings struct{}

// StartTask dispatches an attempt to a target worker process.
func (TaskActorWorkerBindings) StartTask() {}

// PauseTask requests cooperative two-phase pause handoff on the worker.
func (TaskActorWorkerBindings) PauseTask() {}

// AbortTask instructs the worker to abort an active attempt immediately.
func (TaskActorWorkerBindings) AbortTask() {}

// OnStartExecution handles the worker's execution-started callback.
func (TaskActorWorkerBindings) OnStartExecution() {}

// OnCheckpoint handles a progress or pause-handoff checkpoint callback.
func (TaskActorWorkerBindings) OnCheckpoint() {}

// OnCompleteTask handles the worker's task completion callback.
func (TaskActorWorkerBindings) OnCompleteTask() {}

// OnWaitForHuman handles the worker's human-intervention callback.
func (TaskActorWorkerBindings) OnWaitForHuman() {}

// TaskWorkerClusterBindings anchors the TaskWorkerActor side of the
// TaskWorkerCluster RPC boundary.
type TaskWorkerClusterBindings struct{}

// OnStartTask handles an incoming attempt dispatch on the worker.
func (TaskWorkerClusterBindings) OnStartTask() {}

// OnPauseTask handles a cooperative pause request on the worker.
func (TaskWorkerClusterBindings) OnPauseTask() {}

// OnAbortTask handles an immediate abort request on the worker.
func (TaskWorkerClusterBindings) OnAbortTask() {}

// StartExecution notifies TaskActor that execution started for an attempt.
func (TaskWorkerClusterBindings) StartExecution() {}

// Checkpoint notifies TaskActor of execution progress or pause checkpoint.
func (TaskWorkerClusterBindings) Checkpoint() {}

// CompleteTask notifies TaskActor that execution completed for an attempt.
func (TaskWorkerClusterBindings) CompleteTask() {}

// WaitForHuman notifies TaskActor that execution paused for human input.
func (TaskWorkerClusterBindings) WaitForHuman() {}

// ComposeTaskAndWorker records the seven directed synchronous edges between
// TaskActor and TaskWorkerActor declared by the frozen task_worker pattern.
func ComposeTaskAndWorker(c *actorspec.ClusterCtx, task TaskActorWorkerBindings, worker TaskWorkerClusterBindings) {
	actorspec.WireRPC(c, task.StartTask, worker.OnStartTask)
	actorspec.WireRPC(c, task.PauseTask, worker.OnPauseTask)
	actorspec.WireRPC(c, task.AbortTask, worker.OnAbortTask)
	actorspec.WireRPC(c, worker.StartExecution, task.OnStartExecution)
	actorspec.WireRPC(c, worker.Checkpoint, task.OnCheckpoint)
	actorspec.WireRPC(c, worker.CompleteTask, task.OnCompleteTask)
	actorspec.WireRPC(c, worker.WaitForHuman, task.OnWaitForHuman)
}
```

> **编译检查**：落盘后立即运行 `go build ./contracts/...`，确认强类型连线与签名零编译错误（`contracts/actors` 不被 `cmd/sofa`/`cmd/nib` 导入，因此零 `deadcode` 负担）。

### 步骤 3.2：生成 TLA+ 产物、执行真实 TLC 证明并核验 `proofs.lock.json`

1. 运行（PowerShell 5.1 使用 `;`，**严禁加 `--force` 或 `SOFA_TLA_FORCE=1`，也严禁传不存在的 `--tla`**）：
   ```powershell
   go run ./cmd/sofa-spec-gen --verify --tla-out verification/tla/generated --update-lock
   ```
   > 原理说明（`cmd/sofa-spec-gen/main.go:80-95` & `tla.go:42-52,216-226`）：`--verify` 会先写出全量 `.tla`/`.cfg` 到 `--tla-out`，再由 `SmartRunner` 自动跳过 `artifact_sha256` 未变的历史模型，仅对新增的 `"TaskWorkerCluster"` 执行 TLC 并增量合并进 `proofs.lock.json`。
2. 人工检查 `git diff verification/tla/generated/proofs.lock.json`，**逐项确认以下 4 条硬约束**：
   - `proofs.lock.json` 中**仅新增** `"TaskWorkerCluster"` 条目，其他所有已有模型（`Task`、`ProcessRegistry`、`TaskRegistryCluster`、`TaskWorker`、`Merge` 等）零 diff；
   - `"TaskWorkerCluster"` 的 `kind` 为 `"compose"`，`actors` 为 `["TaskActor", "TaskWorkerActor"]`；
   - `"TaskWorkerCluster"` 的 `source_specs` 经 `repoRelative`（`cmd/sofa-spec-gen/tla.go:259`）与 `sortedCopy`（`nib/tlcrunner/smart.go:425`）规范化为精确的 3 个正斜杠路径（零 `..`）：
     `["contracts/actors/task_spec.go", "contracts/actors/task_worker_compose.go", "nib/contracts/workerstate/worker_state_spec.go"]`；
   - `"TaskWorkerCluster"` 的 `distinct_states` 严格满足 **`0 < distinct_states <= 200000`**（若超标说明分片 `260` 模板存在意外未收敛分支，必须立即停下排查，绝不可上调预算掩盖！）。

### 步骤 3.3：编写 7 条 `//go:build formal` 形式化测试与 4 条非 formal 增量/锁账单测

1. `verification/tla/negative_control_stage15_task_worker_test.go`（`//go:build formal`、`package tla`）：
   - **所有测试函数必须严格以 `TestFormal_Stage15TaskWorkerCluster_` 开头**（匹配 `.github/workflows/formal-actor-specs.yml:133` 与 `scripts/verify-tla.{sh,ps1}` 的 `-run TestFormal`！）；
   - 直接复用同包 `negative_control_stage13_test.go` 已有的 `requireStage13Prereqs`、`loadStage13Compose`、`runStage13TLC`、`replaceStage13Once`、`assertStage13Violated`、`assertStage13TraceContains`，避免重复造轮子；
   - 定义常量 `stage15TaskWorkerCompose = "contracts/actors/task_worker_compose.go"`、`stage15TaskWorkerMaxStates = 200000` 以及 F5 专用隔离配置：
     ```go
     const stage15GracefulPauseOnlyCfg = `SPECIFICATION Spec
     INVARIANTS
       TypeOK
       ClusterInv_WaitingAndPausedProtected
     `
     ```
   - **严禁**修改磁盘上的 `TaskWorkerCluster.tla`，所有变异只在内存字节切片上通过 `replaceStage13Once` 精准替换 1 处（多行锚定到目标动作体，杜绝裸子串误匹配 `found > 1`！），再写入 `t.TempDir()` 执行 TLC。
2. `verification/tla/task_worker_incremental_test.go`（无 build tag、`package tla`）：
   - 无需 TLC 运行时即可在普通 `go test ./verification/tla/...` 下毫秒级验证锁账完整性、跨目录 `SelectAffectedModels` / `AffectedModelNames`（含单 Actor -> 组合 Actor 传染）、防篡改漂移与路径穿越安全。

---

## 4. 绵密四维测试用例设计（全部 11 条必写：7 条 `//go:build formal` + 4 条常规单测）

### Part I：`verification/tla/negative_control_stage15_task_worker_test.go`（`//go:build formal`，F1–F7）

#### A. 主流程与状态空间防爆炸预算（Happy Path）
- **F1. `TestFormal_Stage15TaskWorkerCluster_PositiveAndStateBudget`**：
  - 调用 `loadStage13Compose(t, root, stage15TaskWorkerCompose)` + `runStage13TLC`；
  - 断言 `ExitCode == 0`、`DistinctStates > 0`、`DistinctStates <= 200000`；
  - 同步读取 `verification/tla/generated/proofs.lock.json`，断言 `lock.Models["TaskWorkerCluster"].DistinctStates == result.DistinctStates` 且 `ArtifactSHA256 == tlcrunner.ComputeModelArtifactSHA256(tla, cfg)`。

#### B. 典型错误流程与对抗性负向变异（逐一证伪 5 条安全不变量 + 1 条活性属性）
- **F2. `TestFormal_Stage15TaskWorkerCluster_NegativeControl_DropCompletedDedup`（证伪 `ClusterInv_AtMostOneLiveAttempt` — 快速完成后重传重复执行）**：
  - **精确变异**：用 `replaceStage13Once` 多行锚定 `WorkerAcceptStartTask(a, p) ==` 守卫块，仅移除 `/\ [attempt |-> a, proc |-> p] \notin worker_completed`；
  - **期望**：TLC 必返回非零退出码，`assertStage13Violated(t, res, "Invariant ClusterInv_AtMostOneLiveAttempt is violated")`，且 `assertStage13TraceContains(t, out, "NetworkDuplicateStartTask", "WorkerAcceptStartTask")`（`exec_count["a1"]` 达到 `2`！）。
- **F3. `TestFormal_Stage15TaskWorkerCluster_NegativeControl_DropStaleProcessFence`（安全隔离 — 证伪 `ClusterInv_AtMostOneLiveAttempt` 跨进程轮转围栏）**：
  - **精确变异**：用 `replaceStage13Once` **多行锚定** `WorkerAcceptStartTask(a, p) ==` 守卫块（**切忌**裸替换 `/\ p = worker_process`，因为该行在模板中至少出现 5 次会导致 `found > 1`！），仅移除 `WorkerAcceptStartTask` 内的 `/\ p = worker_process`；
  - **期望**：`assertStage13Violated(t, res, "Invariant ClusterInv_AtMostOneLiveAttempt is violated")`（`WorkerSelfFenceRotate` 轮转到 `"p2"` 后旧请求 `(a1, p1)` 被误接纳进 `worker_active`），且 `assertStage13TraceContains(t, out, "WorkerSelfFenceRotate", "WorkerAcceptStartTask")`。
- **F4. `TestFormal_Stage15TaskWorkerCluster_NegativeControl_StaleCompleteOverwritesTerminal`（安全与终态不可逆 — 证伪 `ClusterInv_TerminalImmutable`）**：
  - **精确变异（防不可达死代码坑！）**：因为 `TaskCancel` 必清空 `active_attempt' = NONE`，若只在 `task_status \in {...}` 里加 `"CANCELED"` 却保留 `/\ active_attempt = a`，该分支永远不可达导致 TLC 假绿退出 0！因此必须用 `replaceStage13Once` **精确锚定 `TaskHandleComplete(a)` 中 `task_status'` 这一行**（不动 `terminal_status'`），将其条件改写为：
    ```tla
    task_status' = IF (task_status \in {"LAUNCHING", "RUNNING"} /\ active_attempt = a) \/ task_status = "CANCELED" THEN "SUCCEEDED" ELSE task_status
    ```
  - **期望**：`assertStage13Violated(t, res, "Invariant ClusterInv_TerminalImmutable is violated")`，且 `assertStage13TraceContains(t, out, "TaskCancel", "TaskHandleComplete")`。
- **F5. `TestFormal_Stage15TaskWorkerCluster_NegativeControl_PrematurePausingOnGracefulPause`（两阶段协作暂停因果 — 证伪 `ClusterInv_WaitingAndPausedProtected`）**：
  - **精确变异（防 `UNCHANGED` 矛盾坑 & 双不变量抢先触发坑！）**：
    1. 用 `replaceStage13Once` 锚定整个 `ControllerRequestGracefulPause ==` 动作体，**同步**增加 `/\ task_status' = "PAUSING"` **并从该动作的 `UNCHANGED <<...>>` 元组中删除 `task_status`**（若忘了从 `UNCHANGED` 中删 `task_status`，TLA+ 会得到永假合取导致动作被禁用、TLC 假绿退出 0！）；
    2. 传入 `stage15GracefulPauseOnlyCfg`（仅校验 `TypeOK` 与 `ClusterInv_WaitingAndPausedProtected`）执行 TLC，杜绝与 `ClusterInv_ReleaseObligationPreserved` 竞争报错顺序；
  - **期望**：`assertStage13Violated(t, res, "Invariant ClusterInv_WaitingAndPausedProtected is violated")`，且 `assertStage13TraceContains(t, out, "ControllerRequestGracefulPause")`。
- **F6. `TestFormal_Stage15TaskWorkerCluster_NegativeControl_DropPendingReleaseOnWorkerDead`（零槽位泄漏 — 证伪 `ClusterInv_ReleaseObligationPreserved`）**：
  - **精确变异**：用 `replaceStage13Once` 锚定 `TaskOnWorkerDead ==` 中的 `pending_releases' = pending_releases \cup {active_attempt}`，替换为 `pending_releases' = pending_releases`；
  - **期望**：`assertStage13Violated(t, res, "Invariant ClusterInv_ReleaseObligationPreserved is violated")`，且 `assertStage13TraceContains(t, out, "TaskOnWorkerDead")`。
- **F7. `TestFormal_Stage15TaskWorkerCluster_NegativeControl_WedgedGracefulPauseHandoff`（跨 Actor 活性 — 证伪 `ClusterLive_PauseAndTerminalConverge`）**：
  - **精确变异**：用 `replaceStage13Once` 精准锚定 `WorkerHandlePauseTask(a, p)` 的失败分支 `(rpc_inflight \ {PauseTaskPkt(a, p)}) \cup {PauseHandoffFailedPkt(a)}`，替换为 `rpc_inflight \ {PauseTaskPkt(a, p)}`（静默吞包、不发 `PauseHandoffFailedPkt(a)`）；
  - **期望**：5 条安全不变量均不报错、无死锁，TLC 最终必报活性违背 `assertStage13Violated(t, res, "Temporal properties were violated")`，且反例轨迹确认经由 `assertStage13TraceContains(t, out, "ControllerRequestGracefulPause", "WorkerSelfFenceRotate", "WorkerHandlePauseTask")` 导致 `graceful_pause_pending` 永久卡死为 `TRUE`。

### Part II：`verification/tla/task_worker_incremental_test.go`（无 build tag，常规单测 4 条）

1. **`TestTaskWorkerCluster_LockEntryNormalizedAndWithinBudget`**（Happy Path）：加载 `verification/tla/generated/proofs.lock.json` 与 `TaskWorkerCluster.{tla,cfg}`，断言 `TaskWorkerCluster` 记录存在、`Kind == "compose"`、`Actors` 为 `["TaskActor", "TaskWorkerActor"]`、`SourceSpecs` 精确为 `["contracts/actors/task_spec.go", "contracts/actors/task_worker_compose.go", "nib/contracts/workerstate/worker_state_spec.go"]`（零 `..`）、`ArtifactSHA256` 匹配、且 `0 < DistinctStates <= 200000`。
2. **`TestTaskWorkerCluster_IncrementalSelectionPropagatesCrossDirectory`**（Adversarial Edge Case）：构造包含单 Actor `Task`（`Kind: "single"`, `Actors: ["TaskActor"]`）、单 Actor `TaskWorker`（`Kind: "single"`, `Actors: ["TaskWorkerActor"]`, `GoFiles: ["nib/worker/gen/workerstate/task_worker_machine.gen.go"]`）、组合 `TaskWorkerCluster`（`Kind: "compose"`）与无关单 Actor `Merge`（`Kind: "single"`）的 `ModelArtifact` 列表，同时验证 `tlcrunner.AffectedModelNames` 与 `tlcrunner.SelectAffectedModels` 的 `Decision.Verify`（覆盖直接 `SourceSpecs`/`GoFiles` 命中与 `propagateActorChanges` 单 Actor -> 组合 Actor 传染！）：
   - 变更 `nib/contracts/workerstate/worker_state_spec.go` -> 选中 `TaskWorker` 与 `TaskWorkerCluster`、不选 `Merge`；
   - 变更 `contracts/actors/task_spec.go` -> 选中 `Task` 与 `TaskWorkerCluster`、不选 `Merge`；
   - 变更 `nib/worker/gen/workerstate/task_worker_machine.gen.go` -> 选中 `TaskWorker` 与 `TaskWorkerCluster`、不选 `Merge`；
   - 仅变更 `contracts/actors/merge_spec.go` -> 仅选中 `Merge`，不选 `TaskWorkerCluster`。
3. **`TestTaskWorkerCluster_CheckModelDriftDetectsTamperedArtifact`**（Typical Error Flow）：把内存中读取的 `TaskWorkerCluster.tla` 篡改 1 字节后调用 `tlcrunner.CheckModelDrift`，断言必报错拦截，绝不放行未验证漂移产物。
4. **`TestTaskWorkerCluster_LockPathsSafeAndNoTraversal`**（Security & Isolation）：遍历 `proofs.lock.json` 中全部模型条目，断言所有 `SourceSpecs`、`TLAFile`、`CFGFile` 均不含 `..`、`\`、驱动器盘符前缀或前导 `/`，防止跨平台路径穿越或缓存失效。

---

## 5. 验收门禁清单（全部全绿方可提交本片）

1. `go build ./contracts/...` 全绿；
2. `go run ./cmd/sofa-spec-gen --verify --tla-out verification/tla/generated --update-lock` 全绿（**不加 `--force`**；`TaskWorkerCluster` `distinct_states <= 200,000`；`proofs.lock.json` 中其他历史模型 0 diff）；
3. `go test -race -count=1 ./verification/tla/... ./nib/specgen/... ./cmd/sofa-spec-gen/...` 全绿；
4. `go test -tags formal -count=1 -v ./verification/tla -run TestFormal_Stage15TaskWorkerCluster`（全部 7 条 F1–F7 全绿）；
5. `./scripts/verify-tla.ps1`（默认 `--check-lock`，**不加 `-Force`**；自动跑 `-run TestFormal` 命中全部 7 条）全绿；
6. `go run ./scripts/check-go-quality.go` 全绿（`funlen <= 80`、`gocognit <= 30`、`deadcode` 零违规）。
