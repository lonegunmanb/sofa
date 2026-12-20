# 分片 254：`TaskRegistryCluster` 跨 Actor 旧世代重放与无幽灵饿死形式化封锁

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [task-dispatch-formal-hardening-design.md](./task-dispatch-formal-hardening-design.md)（尤其是 §2.1 与 §3.2）。
> **所属阶段**：阶段 A（`ProcessRegistry` & `TaskRegistryCluster` 幽灵槽位与跨世代重放封锁）
> **前置依赖**：`253`。
> **工作量预算**：`C=3, B=1, L=1 (≈750 LOC: gen_compose_template.go taskRegistry段 + gen_compose.go + task_registry_compose.go), S=3, G=2 => SWU=10`（上限 `<=10`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  强化 `TaskActor × ProcessRegistryActor` 组合模型 `TaskRegistryCluster`（`nib/specgen/gen_compose_template.go` + `nib/specgen/gen_compose.go` + `contracts/actors/task_registry_compose.go` → `verification/tla/generated/TaskRegistryCluster.{tla,cfg}`），端到端穷举“高世代 `c2 (g4/g6)` 已拿到 `ActiveLease` 后，网络/旧 Dapr reminder 仍重放旧世代 `ClaimRequest(c1=g3)`”这一 `#137` QC 第 2 轮指出的高危跨 Actor 乱序重放边，并同时证明**安全不变量 `ClusterInv_NoSupersededPendingOrDrain`** 与**非空洞无幽灵饿死活性 `ClusterLive_NoGhostDrainStarvation`**：
  1. **放开可达的旧世代重放边 `NetworkReplayStaleGenClaim(c)`**：允许在同 owner 更高世代 `newer` 已进入 `lease_pool` 或 `reserved` 后，即使旧世代 `c` 从未经过 `release_acked` 或本地 `issued`，网络或旧 Dapr reminder 仍可把 `ClaimRequest(c)` 注入 `rpc_inflight`（**严禁加 `c \in issued`，否则归纳不可达**）；
  2. **补齐物理单槽容量、真实 `ActiveDrain` 阻塞与 `NextDrainHolder` 队首迁移**：
     - `RegistryReserveClaim(c, w)` 强制 `w \in FreeWorkers`（既忠实刻画 1 槽 worker 不可被两任务双订，又大幅压缩原 1.33M 冗余状态空间至 `<= 800,000`，预估 `100k–400k`！）、`~HasNewerActiveOrQueued(c)` 与 `drain_holder \in {NONE, c} \/ Supersedes(c, drain_holder)`，并原子驱逐被 `c` 覆盖的旧世代队列项；
     - 新增与 `RegistryRejectClosed` 严格互斥且带 `~Leased(c) /\ ~HasReservation(c)` 守卫的 `RegistryRejectSuperseded(c)`，消费被覆盖旧世代的 `ClaimRequest(c)` 并墓碑化（`close_reason="Superseded"`、`superseded`）；
     - 所有 4 条移除 `drain_holder` 的边统一使用 `NextDrainHolder(queued')` 迁移队首，彻底消除多元素 `queued` 破坏 `ClusterInv_DrainOwnership` 或卡死 `c3` 的风险；
  3. **根除活性假阳性（Vacuous Liveness）并精简公平性**：从 `Spec` 移除外部动作 `TaskEnqueue`、`TaskCancel`、`TaskPause`（以及一切 `Network*`）的 `WF_vars`，收口为 7 组核心推进与释放动作的按 claim 粒度 `WF_vars`（兼顾证明完备与 TLC 活性速度）；
  4. **新增安全与活性证明义务 + 精确负向变异反例**：在 `gen_compose.go` 注册 `ClusterInv_NoSupersededPendingOrDrain` 与 `ClusterLive_NoGhostDrainStarvation`，保持 Stage 13 负向测试（`verification/tla/negative_control_stage13_test.go`）100% 绿色，同步更新 `gen_compose_test.go` 中的 `TestGenerateCompose_TaskRegistrySupersededTombstone` 断言，并在 `verification/tla/negative_control_stage15_registry_cluster_test.go` 编写 `//go:build formal` 幽灵 `ActiveDrain` 双负向变异测试（安全反例 + `c3` 永久饿死反例 + 遗漏 `NextDrainHolder` 反例）。
- **严禁触碰的禁区**：
  - 严禁修改 `MergeRegistryCluster` 或 `ControllerTask` 模板（只动 `taskRegistryModuleTemplate` 与 `ComposePatternTaskRegistry` 配置）；
  - 严禁手改 `verification/tla/generated/TaskRegistryCluster.{tla,cfg}`（必须经 `sofa-spec-gen` 生成并刷新 `proofs.lock.json`）；
  - 严禁破坏 `verification/tla/negative_control_stage13_test.go` 中的精确文本替换锚点（`RegistryCloseFreed`、`TaskEnqueue`、`NetworkDuplicateClaim`、`FaultyTaskAcceptGrant`）或令 `ClusterFaultySpec` 失效；
  - 严禁在任何 `LET ... IN` 块把 `IN` 与 `/\ var' = ...` 写在同一行（否则必挂 `nib/specgen/gen_compose_test.go:1007` 的 `TestGenerateCompose_EveryActionConstrainsEveryLane` 正则检查！）；
  - 严禁改动 `TaskRequestRelease(c)`（保持原定义不变，避免破坏 `TestGenerateCompose_TaskRegistryCloseTraces`）；
  - 严禁对 `TaskEnqueue`/`TaskCancel`/`TaskPause`/`Network*` 加 `WF_vars`；
  - 严禁 `TaskRegistryCluster` 状态数突破 `800,000` 红线；
  - 严禁在日常验证中加 `--force` / `SOFA_TLA_FORCE=1`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/specgen/gen_compose_template.go` | 更新 `taskRegistryModuleTemplate`：增加 `HasNewerActiveOrQueued`、`SupersededQueuedBy`、`NextDrainHolder`、`NetworkReplayStaleGenClaim`、`RegistryRejectSuperseded`；升级 `RegistryReserveClaim`/`RegistryQueueClaim`/`RegistryPromoteQueued`/`RegistryCloseQueued`；修正 `Spec` 公平性列表；新增 `ClusterInv_NoSupersededPendingOrDrain` 与 `ClusterLive_NoGhostDrainStarvation` |
| Modify | `nib/specgen/gen_compose.go` | 在 `composePatternSpecs[ComposePatternTaskRegistry]` 的 `invariants` 追加 `ClusterInv_NoSupersededPendingOrDrain`，在 `properties` 追加 `ClusterLive_NoGhostDrainStarvation` |
| Modify | `contracts/actors/task_registry_compose.go` | 更新包注释以准确记录旧世代重放与无幽灵饿死证明范围（不改 `Claims = {c1, c2, c3}` / `Workers = {w1, w2}` / `WireRPC` 签名） |
| Modify | `nib/specgen/gen_compose_test.go` | 同步更新 `TestGenerateCompose_TaskRegistrySupersededTombstone` 中 6 条旧 `RegistryQueueClaim` 单元素断言为多元素 `evicted == SupersededQueuedBy(c)` 语义；补充 6 条新模板结构、无外部 `WF_vars` 与 Stage 13 锚点单测 |
| Regenerate | `verification/tla/generated/TaskRegistryCluster.tla`、`TaskRegistryCluster.cfg`、`proofs.lock.json` | 通过 `sofa-spec-gen --verify --tla-out verification/tla/generated --update-lock` 增量生成并锁入指纹账本 |
| Create | `verification/tla/negative_control_stage15_registry_cluster_test.go` | `//go:build formal` 正向状态预算检查 + 幽灵槽位安全反例 + `c3` 永久饿死活性反例 + 遗漏 `NextDrainHolder` 迁移反例 |

---

## 3. 保姆级实施步骤与精确 TLA+ 契约

### 步骤 3.1：`nib/specgen/gen_compose_template.go` 中 `taskRegistryModuleTemplate` 的精确修改

> **格式红线（弱开发 Agent 必读）**：
> `nib/specgen/gen_compose_test.go:1007-1028` 的 `TestGenerateCompose_EveryActionConstrainsEveryLane` 使用行首正则 `(?m)^\s*(?:/\\\s*)?([A-Za-z_][A-Za-z0-9_]*)' =` 校验每个动作是否显式约束全部 13 个状态变量。因此**每一个 `LET ... IN` 块的 `IN` 必须单独占一行**，下一行再以纯缩进 `/\ ...' = ...` 开头！切勿写成 `IN /\ rpc_inflight' = ...`！

1. **新增辅助算子（紧接 `FreeWorkers` 下方）**：
   ```tla
   HasNewerActiveOrQueued(c) ==
       \E newer \in Claims :
           Supersedes(newer, c) /\ (Leased(newer) \/ HasReservation(newer) \/ newer \in queued)

   SupersededQueuedBy(c) ==
       { old \in queued : Supersedes(c, old) }

   NextDrainHolder(Q) ==
       IF Q = {} THEN NONE ELSE CHOOSE x \in Q : TRUE
   ```

2. **新增 `NetworkReplayStaleGenClaim(c)`（紧接 `NetworkDuplicateClaim(c)` 下方；严禁改动 `NetworkDuplicateClaim` 中的 `/\ ReservedWorkers(c) # Workers` 行，Stage 13 负向测试精确匹配它！）**：
   ```tla
   \* Network / stale Dapr reminder replay of an older same-owner generation (e.g.
   \* c1 = g3) AFTER a newer generation (c2 = g4) already holds an active lease or
   \* reservation. Deliberately omits `c \in issued` (which would make this edge
   \* inductively unreachable whenever c2 already evicted queued c1).
   NetworkReplayStaleGenClaim(c) ==
       /\ c \notin closed
       /\ c \notin queued
       /\ ~Leased(c)
       /\ ~HasReservation(c)
       /\ \E newer \in Claims : Supersedes(newer, c) /\ (Leased(newer) \/ HasReservation(newer))
       /\ ClaimRequest(c) \notin rpc_inflight
       /\ rpc_inflight' = rpc_inflight \cup {ClaimRequest(c)}
       /\ UNCHANGED <<superseded, pending, canceled, closed, close_reason, reserved,
                      lease_pool, issued, release_acked, queued, paused,
                      drain_holder>>
   ```

3. **升级 `RegistryReserveClaim(c, w)`（物理单槽容量 + 真实 `ActiveDrain` 阻塞 + 原子驱逐覆盖旧世代队列；注意 `IN` 独立换行！）**：
   ```tla
   RegistryReserveClaim(c, w) ==
       /\ ClaimRequest(c) \in rpc_inflight
       /\ c \notin closed
       /\ c \notin queued
       /\ w \in FreeWorkers
       /\ ~HasNewerActiveOrQueued(c)
       /\ (drain_holder = NONE \/ drain_holder = c \/ Supersedes(c, drain_holder))
       /\ [claim |-> c, worker |-> w] \notin reserved
       /\ LeaseOf(c) = {}
       /\ LET evicted == SupersededQueuedBy(c)
              nextQueued == queued \ evicted
          IN
          /\ rpc_inflight' = (rpc_inflight \ {ClaimRequest(c)}) \cup {ClaimReply(c, w, "Granted")}
          /\ reserved' = reserved \cup {[claim |-> c, worker |-> w]}
          /\ queued' = nextQueued
          /\ drain_holder' = IF drain_holder \in evicted THEN NextDrainHolder(nextQueued) ELSE drain_holder
          /\ pending' = pending \ evicted
          /\ closed' = closed \cup evicted
          /\ close_reason' = [x \in Claims |-> IF x \in evicted THEN "Superseded" ELSE close_reason[x]]
          /\ superseded' = superseded \cup evicted
       /\ UNCHANGED <<canceled, lease_pool, issued, release_acked, paused>>
   ```
   > **为什么不破坏 Stage 13 `ClusterFaultySpec`？**
   > 当 `w1` 与 `w2` 均空闲时，同一 claim `c` 先预约 `w1`，`w2` 仍在 `FreeWorkers` 中；`NetworkDuplicateClaim(c)` 重传后，`RegistryReserveClaim(c, w2)` 仍满足 `w2 \in FreeWorkers` 且 `drain_holder = NONE`，故 `c` 仍可持有 `w1`/`w2` 竞争预约，`FaultyTaskAcceptGrant` 照常击穿 `ClusterInv_UniqueLease`；而两个**不同** claim 再也无法双订同一 `w1`，状态空间显著压缩！

4. **新增 `RegistryRejectSuperseded(c)`（紧接 `RegistryRejectClosed(c)` 下方；必须同时带 `~Leased(c)` 与 `~HasReservation(c)`，否则 8 步内会误关仍持预约/租约的旧 key 并撞破 3 条不变量！注意 `IN` 独立换行！）**：
   ```tla
   RegistryRejectSuperseded(c) ==
       /\ ClaimRequest(c) \in rpc_inflight
       /\ c \notin closed
       /\ ~Leased(c)
       /\ ~HasReservation(c)
       /\ HasNewerActiveOrQueued(c)
       /\ LET nextQueued == queued \ {c}
          IN
          /\ rpc_inflight' = rpc_inflight \ {ClaimRequest(c)}
          /\ pending' = pending \ {c}
          /\ queued' = nextQueued
          /\ drain_holder' = IF drain_holder = c THEN NextDrainHolder(nextQueued) ELSE drain_holder
          /\ closed' = closed \cup {c}
          /\ close_reason' = [close_reason EXCEPT ![c] = "Superseded"]
          /\ superseded' = superseded \cup {c}
       /\ UNCHANGED <<canceled, reserved, lease_pool, issued, release_acked, paused>>
   ```

5. **升级 `RegistryQueueClaim(c)`（多任务排队 `c3` + 禁覆盖旧世代入队 + 不偷占合法 `drain_holder`；注意 `IN` 独立换行！）**：
   ```tla
   RegistryQueueClaim(c) ==
       /\ ClaimRequest(c) \in rpc_inflight
       /\ c \notin closed
       /\ c \notin canceled
       /\ ~HasReservation(c)
       /\ LeaseOf(c) = {}
       /\ c \notin queued
       /\ ~HasNewerActiveOrQueued(c)
       /\ (FreeWorkers = {} \/ (drain_holder /= NONE /\ drain_holder # c /\ ~Supersedes(c, drain_holder)))
       /\ LET evicted == SupersededQueuedBy(c)
              nextQueued == (queued \ evicted) \cup {c}
          IN
          /\ rpc_inflight' = rpc_inflight \ {ClaimRequest(c)}
          /\ queued' = nextQueued
          /\ drain_holder' = IF drain_holder = NONE \/ drain_holder \in evicted
                             THEN c
                             ELSE drain_holder
          /\ pending' = pending \ evicted
          /\ closed' = closed \cup evicted
          /\ close_reason' = [x \in Claims |-> IF x \in evicted THEN "Superseded" ELSE close_reason[x]]
          /\ superseded' = superseded \cup evicted
       /\ UNCHANGED <<canceled, reserved, lease_pool, issued, release_acked, paused>>
   ```

6. **升级 `RegistryPromoteQueued(c, w)` 与 `RegistryCloseQueued(c)`（完整代码块，直接照抄；注意 `IN` 独立换行！）**：
   ```tla
   RegistryPromoteQueued(c, w) ==
       /\ c \in queued
       /\ drain_holder = c
       /\ w \in FreeWorkers
       /\ c \notin closed
       /\ ~HasNewerActiveOrQueued(c)
       /\ [claim |-> c, worker |-> w] \notin reserved
       /\ LeaseOf(c) = {}
       /\ LET nextQueued == queued \ {c}
          IN
          /\ rpc_inflight' = rpc_inflight \cup {ClaimReply(c, w, "Granted")}
          /\ reserved' = reserved \cup {[claim |-> c, worker |-> w]}
          /\ queued' = nextQueued
          /\ drain_holder' = NextDrainHolder(nextQueued)
       /\ UNCHANGED <<superseded, pending, canceled, closed, close_reason, lease_pool, issued,
                      release_acked, paused>>
   ```
   ```tla
   RegistryCloseQueued(c) ==
       /\ ReleaseRequest(c) \in rpc_inflight
       /\ c \in queued
       /\ ~HasReservation(c)
       /\ ~Leased(c)
       /\ LET nextQueued == queued \ {c}
          IN
          /\ rpc_inflight' = (rpc_inflight \ {ReleaseRequest(c)}) \cup {ReleaseReply(c, "Freed")}
          /\ queued' = nextQueued
          /\ drain_holder' = IF drain_holder = c THEN NextDrainHolder(nextQueued) ELSE drain_holder
          /\ pending' = pending \ {c}
          /\ closed' = closed \cup {c}
          /\ close_reason' = [close_reason EXCEPT ![c] = "Closed"]
       /\ UNCHANGED <<superseded, canceled, reserved, lease_pool, issued, release_acked, paused>>
   ```
   - **Stage 13 锚点核对（一字不动）**：保持 `TaskEnqueue(c)`、`TaskRequestRelease(c)`、`NetworkDuplicateClaim(c)`、`RegistryCloseFreed(c)`、`FaultyTaskAcceptGrant(c, w)` 原文不动！

7. **更新 `Next` 与精简无假阳性 `Spec`**：
   - `Next` 新增 `\/ \E c \in Claims : RegistryRejectSuperseded(c)` 与 `\/ \E c \in Claims : NetworkReplayStaleGenClaim(c)`；
   - `Spec` 移除 `TaskEnqueue`、`TaskCancel`、`TaskPause` 及一切 `Network*` 的 `WF_vars`，收口为 7 组支撑全部 3 条活性属性的核心按 claim 粒度 `WF_vars`（21 条约束，兼顾非空洞与 TLC 活性检查速度）：
     ```tla
     Spec == Init
         /\ [][Next]_vars
         /\ \A c \in Claims : WF_vars(\E w \in Workers : RegistryPromoteQueued(c, w))
         /\ \A c \in Claims : WF_vars(\E w \in Workers : TaskAcceptGrant(c, w))
         /\ \A c \in Claims : WF_vars(TaskRequestRelease(c))
         /\ \A c \in Claims : WF_vars(RegistryCloseFreed(c))
         /\ \A c \in Claims : WF_vars(RegistryCloseReservation(c))
         /\ \A c \in Claims : WF_vars(RegistryCloseQueued(c))
         /\ \A c \in Claims : WF_vars(RegistryCloseUnreached(c))
     ```

8. **新增 2 条核心验证义务（放在 `ClusterLive_DrainEventuallyClears` 之后）**：
   ```tla
   \* 8. Neither PendingQueue nor ActiveDrain may ever hold a generation superseded
   \*    by a newer same-owner claim in lease_pool, reserved, or queued.
   ClusterInv_NoSupersededPendingOrDrain ==
       \A c \in Claims :
           (c \in queued \/ drain_holder = c) => ~HasNewerActiveOrQueued(c)

   \* 9. Anti-ghost-drain starvation: any non-superseded, non-canceled, non-paused
   \*    queued claim (such as unrelated task c3 = #138) is never permanently
   \*    blocked in QUEUED_SLOT when capacity becomes free. Because TaskCancel and
   \*    TaskPause have NO WF_vars, a ghost drain holding ActiveDrain will genuinely
   \*    violate this liveness obligation instead of vacuously cancelling c3.
   ClusterLive_NoGhostDrainStarvation ==
       \A c \in Claims :
           (c \in queued /\ c \notin canceled /\ c \notin paused /\ ~HasNewerActiveOrQueued(c))
               ~> (HasReservation(c) \/ Leased(c) \/ c \in canceled \/ c \in paused \/ c \in closed)
   ```

### 步骤 3.2：`nib/specgen/gen_compose.go` 注册新义务

在 `composePatternSpecs[ComposePatternTaskRegistry]` 中：
- `invariants` 追加 `"ClusterInv_NoSupersededPendingOrDrain"`；
- `properties` 追加 `"ClusterLive_NoGhostDrainStarvation"`。

### 步骤 3.3：同步 `nib/specgen/gen_compose_test.go` 并生成/验证 TLA+

1. 在 `nib/specgen/gen_compose_test.go:223-235`（`TestGenerateCompose_TaskRegistrySupersededTombstone`）将旧的单元素 `RegistryQueueClaim` 6 条字符串断言更新为多元素语义（`evicted == SupersededQueuedBy(c)`、`nextQueued == (queued \ evicted) \cup {c}`、`closed' = closed \cup evicted`、`superseded' = superseded \cup evicted`、`close_reason' = [x \in Claims |-> IF x \in evicted THEN "Superseded" ELSE close_reason[x]]`），保留对 `c \notin closed`、`RegistryRejectClosed`、`ClusterInv_SupersededStaysClosed` 的全部既有断言；
2. 执行以下命令完成生成与验证：
```powershell
# 1. 运行 specgen 单元测试（含 TestGenerateCompose_EveryActionConstrainsEveryLane）
go test -race -count=1 ./nib/specgen/... ./internal/specgen/...

# 2. 增量 TLC 验证并更新 proofs.lock.json（严禁加 -Force！）
./scripts/verify-tla.ps1 -UpdateLock
# 检查输出：TaskRegistryCluster exit=0 且 distinct_states <= 800,000（显著低于原 1,336,435！）

# 3. 验证 Stage 13 旧负向测试与 Stage 15 新负向测试全绿
go test -tags formal ./verification/tla/... -run TestFormal -count=1 -v

# 4. 二次幂等 --check-lock
./scripts/verify-tla.ps1
```

---

## 4. 绵密四维测试用例设计（全部必写，缺一不可）

### 4.1 `nib/specgen/gen_compose_test.go` 单元测试（覆盖生成结构、错误边界与安全防回归）

#### A. 主流程（Happy Path）
1. **`TestGenerateCompose_TaskRegistryStaleGenReplayAndAntiStarvation`**：验证生成的 `TaskRegistryCluster.tla` 包含 `HasNewerActiveOrQueued`、`SupersededQueuedBy`、`NextDrainHolder`、`NetworkReplayStaleGenClaim`、`RegistryRejectSuperseded`、`ClusterInv_NoSupersededPendingOrDrain`、`ClusterLive_NoGhostDrainStarvation`，且 `.cfg` 包含新增的 `INVARIANTS` 与 `PROPERTIES`。
2. **`TestGenerateCompose_TaskRegistryMultiQueueNextDrainHolder`**：断言 `RegistryPromoteQueued`、`RegistryCloseQueued`、`RegistryReserveClaim`、`RegistryRejectSuperseded` 四条边全部使用 `NextDrainHolder(` 而非硬编码 `drain_holder' = NONE`，且 `RegistryRejectSuperseded` 包含 `~Leased(c)` 与 `~HasReservation(c)`。
3. **`TestGenerateCompose_TaskRegistrySupersededTombstone`（同步更新既有测试）**：断言多元素 `evicted == SupersededQueuedBy(c)` 与 `closed' = closed \cup evicted` / `superseded' = superseded \cup evicted` 语义，同时保留全部 `ClusterInv_SupersededStaysClosed` 与 `RegistryRejectClosed` 断言。

#### B. 典型错误流程（Typical Error Flows）
4. **`TestGenerateCompose_TaskRegistryRejectsBadObligationsAndDirection`**：验证自定义不存在的 `//tla:invariant`、把 `ClusterLive_NoGhostDrainStarvation` 误标为 `//tla:invariant`、或反转 `ClaimSlot` 方向（`ProcessRegistryActor -> TaskActor`）均被 `GenerateCompose` 显式报错拒绝。

#### C. 对抗性边缘情况（Adversarial Edge Cases）
5. **`TestGenerateCompose_TaskRegistryNoVacuousExternalFairness`**：解析生成的 `Spec ==` 段，断言其中**绝不包含** `WF_vars(TaskCancel`、`WF_vars(TaskPause`、`WF_vars(TaskEnqueue`、`WF_vars(Network`，防止未来改动悄悄引入活性假阳性！
6. **`TestGenerateCompose_TaskRegistryStage13AnchorsPreserved`**：直接断言 `RegistryCloseFreed`、`TaskEnqueue`、`NetworkDuplicateClaim`、`FaultyTaskAcceptGrant` 的 Stage 13 锚点文本完好无损，且 `NetworkReplayStaleGenClaim` **不含** `c \in issued`（防死代码回归）。

#### D. 安全与隔离场景（Security & Isolation）
7. **`TestGenerateCompose_TaskRegistryCrossOwnerDrainIsolation`**：检查生成的 `SameOwner` / `Supersedes` 定义，确认 `c1 (s025, g3)` 与 `c2 (s025, g4)` 仅在同 owner 下存在覆盖关系，绝不覆盖无关租户 `c3 (s026, g1)`；且 `RegistryQueueClaim(c)` 对非覆盖的已有 `drain_holder` 不允许偷占。

### 4.2 容器化 TLC 形式化与负向变异测试（`verification/tla/negative_control_stage15_registry_cluster_test.go`，`//go:build formal`）

| 编号 | 测试名 | 类型 | 精确构造 / 内存变异动作 | 精确断言 |
| :-: | :--- | :---: | :--- | :--- |
| **F1** | `TestFormal_Stage15TaskRegistryPositiveAndStateBudget` | 正向 + 防爆炸 | 对正版生成的 `TaskRegistryCluster.{tla,cfg}` 运行真实 TLC | `ExitCode == 0`、`0 < DistinctStates <= 800000`（严格低于原 `1,336,435`！） |
| **F2** | `TestFormal_Stage15GhostDrainSafetyNegativeControl` | 负向变异 1（安全） | 内存变异 `TaskRegistryCluster.tla`：在 `RegistryQueueClaim(c)` 去掉 `/\ ~HasNewerActiveOrQueued(c)` 并将 `RegistryRejectSuperseded(c)` 守卫置 `FALSE`（模拟忘记比对 `ActiveLeases` 高世代的真实 `#137` bug） | `ExitCode != 0`，输出精确包含 `Invariant ClusterInv_NoSupersededPendingOrDrain is violated`，且最短反例 trace 经过 `NetworkReplayStaleGenClaim` 与 `RegistryQueueClaim` |
| **F3** | `TestFormal_Stage15GhostDrainStarvationNegativeControl` | 负向变异 2（活性/防假阳性） | 内存变异 `TaskRegistryCluster.tla`：① 从 `RegistryQueueClaim(c)` 删除 `/\ ~HasNewerActiveOrQueued(c)` 并禁用 `RegistryRejectSuperseded(c)`；② 将 `RegistryPromoteQueued(c, w)` 的 `/\ ~HasNewerActiveOrQueued(c)` 替换为 `/\ ~(\E newer \in Claims : Supersedes(newer, c) /\ newer \in issued)`（真实刻画 `#138` 现场：`TaskActor` 推进到 `c2 (g4)` 后永久放弃旧世代 `c1 (g3)`，即便 `c2` 完工释放全部 worker，幽灵 `c1` 仍永不晋升）；③ `.cfg` 仅设 `INVARIANTS TypeOK` 与 `PROPERTIES ClusterLive_NoGhostDrainStarvation`（关闭安全不变量，逼 TLC 进入活性验证！） | `ExitCode != 0`，输出精确包含 `Temporal properties were violated`，证明在有空闲 worker 且存在幽灵 `ActiveDrain` 时无关任务 `c3` 被永久饿死（且因无 `WF_vars(TaskCancel)` 绝不空洞通过！） |
| **F4** | `TestFormal_Stage15DropNextDrainHolderNegativeControl` | 负向变异 3（队列迁移） | 内存变异 `TaskRegistryCluster.tla`：将 `RegistryPromoteQueued` 的 `drain_holder' = NextDrainHolder(nextQueued)` 改回旧的 `drain_holder' = NONE` | `ExitCode != 0`，输出精确包含 `Invariant ClusterInv_DrainOwnership is violated` |
| **F5** | `TestFormal_Stage13ClosedClaimsReleaseNegativeControl`（回归验证） | Stage 13 兼容回归 | 直接运行既有 Stage 13 负向控制测试 | 100% 全绿，零破坏 |

---

## 5. 验收门禁清单（全部全绿方可提交本片）

1. `go test -race -count=1 ./nib/specgen/... ./internal/specgen/...` 全绿（含 `TestGenerateCompose_EveryActionConstrainsEveryLane` 与 `TestGenerateCompose_TaskRegistrySupersededTombstone`）；
2. `go test -tags formal ./verification/tla/... -run TestFormal -count=1 -v` 全绿（F1–F5 与既有 Stage 13 测试全部通过）；
3. `./scripts/verify-tla.ps1`（默认 `--check-lock`，**不加 `-Force`**）全绿且 `proofs.lock.json` 中 `TaskRegistryCluster.distinct_states <= 800,000`；
4. `go run ./cmd/nibboundary ./nib/...` 与 `go run ./scripts/check-go-quality.go` 全绿。
