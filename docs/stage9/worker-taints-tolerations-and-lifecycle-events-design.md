# sofa Worker 污点与容忍度调度（Taints & Tolerations）、全生命周期事件（SEP-3415 & WebSocket）及零竞态排干运维架构设计规范

> - **文档状态**：经全仓源码交叉审计与多轮 `/grill-me` 决策收敛定稿（2026-12-08）
> - **所属阶段与轨道**：阶段九（Stage 9）**Track E（Worker 污点与任务容忍度调度、四类 Worker 生命周期事件、REST/MCP/CLI/Web UI 污点管控与零竞态排干等待，共 9 个保姆级单领域微切片 `143`–`151`）**
> - **上位契约**：[hcl-contract.md](../hcl-contract.md)、[architecture-contract.md](../architecture-contract.md)、[mcp-and-sep3415-events-design.md](../stage8/mcp-and-sep3415-events-design.md)
> - **覆盖包范围**：`internal/spec/`、`internal/{worker,merge,action,trap}/spec/`、`internal/planner/`、`internal/applyeval/`、`internal/diverge/`、`internal/actor/{registry,node,merge,run}/`、`internal/actor/gen/{registry,merge}/`（`129c`/`129d` 渐进双轨硬接线生产状态机）、`internal/worker/daemon/`、`internal/server/`、`internal/mcpserver/`、`internal/cli/`、`internal/uidemo/`、`web/`

---

## 1. 背景、核心场景与总体架构

### 1.1 问题陈述与核心运维场景

在多机分布式 `sofa` 集群中，运维人员与自动化运维 Agent 面临两项关键诉求：
1. **专用节点隔离与定向投放**：部分机器（如灰度升级验证节点、独占高优测试机、特定合规环境节点）需要打上**污点（`taints: set(string)`）**，默认阻止任何普通任务落入，仅允许显式声明了超集或等集**容忍度（`tolerations: set(string)`）**的任务调度执行；
2. **不停机平滑封锁排干（Cordon & Drain）**：当需要升级或维护某台在线 `sofa worker` 时，运维流程为：
   - **Step 1（封锁）**：通过 REST API、MCP Tool、CLI 或 Web UI 为目标 Worker 打上污点（如 `["upgrading"]`），立即阻断所有未容忍该污点的新任务（含 `worker`、`merge`、`after` 链 `action` 与轮询 `trap`）进入，同时**绝不中断该机器上已在运行的存量任务**（`NoSchedule` 语义）；
   - **Step 2（等待排干）**：监听 Worker 生命周期事件（或执行 `sofa workers taint <id> upgrading --wait` / `sofa workers wait-idle <id>`），当机器上所有运行中的任务自然归零（或打污点瞬间本已处于 `0` 任务空闲态）时，立即收到确定性的 **`sofa.worker.drained`** 排干完成事件；若等待期间机器异常失联转 `DEAD`（收到 `sofa.worker.liveness_changed`）或有人中途清空了污点取消排干（收到 `sofa.worker.taints_cleared`），等待端立即以明确区分的退出码终止阻塞；
   - **Step 3（摘除更新与重启）**：安全停机更新二进制或宿主机环境；进程重启后若未传 `--taint`，默认以无污点全新 `process_id` 注册上线恢复接活；若需继续带污点灰度的机器，启动时显式传入 `--taint`（或 `SOFA_WORKER_TAINTS`）。

### 1.2 总体数据流与事件拓扑

```mermaid
flowchart TB
    subgraph Operators["运维与编排入口 (Control Surfaces)"]
        CLI_OP["CLI: sofa workers taint / untaint / wait-idle\nsofa events watch --worker"]
        MCP_OP["MCP: sofa_update_worker_taints\nSEP-3415 poll / stream / webhook"]
        WEB_OP["Web UI: WorkersView 污点胶囊、筛选与内联增删\nREST PUT/PATCH /api/v1/workers/{id}/taints"]
    end

    subgraph DSL_Apply["HCL 任务层容忍度与延迟求值 (143-144, 146)"]
        HCL_BLK["任务块声明 tolerations = [...]\nworker / dynamic_worker.workers[*] / serialized_worker.workers[*]\nmerge / action / trap(probe, github_pr)"]
        APPLY_EVAL["applyeval 动态求值\n支持引用 var.* / local.* / 上游运行期输出 / caller"]
        ACTORS_DISP["调度消费方统一占槽与释放\nNodeActor / MergeActor / RunActor(after action & poll_trap)"]
    end

    subgraph Registry_Core["ProcessRegistryActor('global') (145, 147)"]
        TAINT_STORE["ProcessRecord.Taints (set(string), 单上限 64)\n污点子集准入: proc.Taints ⊆ req.Tolerations\n7 维拒绝漏斗 (+tainted) & DrainReservation 联动重验"]
        HB_SYNC["HeartbeatResp 回传权威 Taints\n真重启按 --taint 初始化 | selfFenceAndRotate 继承动态污点"]
        PUB_EVT["锁外异步发布 Dapr PubSub: sofa.worker.events\ntask_started | drained | taints_cleared | liveness_changed"]
    end

    subgraph Event_Fanout["控制面事件扇出与持久化账本 (149)"]
        WS_HUB["WSHub (/api/v1/ws?topics=sofa.worker.events)"]
        INGEST["EventIngestor.ObserveWorkerEvent\n幂等写入 MCPEventJournalActor('global') (零改动复用)"]
    end

    CLI_OP & MCP_OP & WEB_OP -->|"UpdateTaints / ListProcesses"| TAINT_STORE
    HCL_BLK --> APPLY_EVAL --> ACTORS_DISP -->|"ClaimSlot(Tolerations) / ReleaseSlot"| TAINT_STORE
    TAINT_STORE <-->|"RegisterProcess / Heartbeat"| HB_SYNC
    TAINT_STORE -.->|"PubSub"| PUB_EVT
    PUB_EVT --> WS_HUB
    PUB_EVT --> INGEST
    INGEST --> MCP_OP & CLI_OP
```

---

## 2. 冻结的核心设计契约（8 条铁律）

### 2.1 污点与容忍度数学模型及标识符语法（`internal/spec/taints.go`）

1. **标识符正则与集合上限**：
   - 每个污点（Taint）与容忍度（Toleration）元素在去除首尾空白？**不隐式裁剪掩盖格式错误**：要求原始字符串严格匹配正则 **`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`**（长度 `1..128`，以字母或数字开头，仅含 ASCII 字母、数字、`.`、`_`、`:`、`/`、`-`，天然不含空白字符与逗号）；
   - 单台 Worker（或单个任务）最多携带 **`MaxTaintsPerEntity = 64`** 个去重后的元素；
   - 归一化存储：统一去重并按字典序升序排列为 `[]string`（空集合在内部可为 `nil`，在一切对外 REST / MCP / CLI JSON 响应中**强制序列化为非 `null` 空数组 `[]`**）。
2. **准入判定谓词（子集包含关系）**：
   - 设机器污点集合为 $W = \text{proc.Taints}$，任务容忍集合为 $T = \text{req.Tolerations}$：
     $$\text{ToleratesAll}(T, W) \iff W \subseteq T \iff \forall w \in W,\; w \in T$$
   - 当 $W = \emptyset$（机器无污点）时，$\emptyset \subseteq T$ **恒为真**，任何任务均可调度；
   - 当 $W \neq \emptyset$（机器存在至少一个污点）时，任务必须显式容忍 $W$ 中的**每一个**污点（$T \supseteq W$，包含或等于）才允许准入，否则被硬性拦截并计入第 7 拒绝维度 `PlacementRejections.Tainted`（`tainted=%d`）。
3. **非抢占（`NoSchedule`）与 `ActiveDrain` 预留防死锁**：
   - 给正在运行任务的 Worker 打上新污点**绝不终止或驱逐**已获批的在途租约（`SlotLease`）；
   - 一旦 Worker 污点集合变更（`UpdateTaints`），`ProcessRegistryActor` 必须在同一锁回合内无条件执行 `a.reconcileDrain(&state, now)`，且当 `state.ActiveDrain == nil` 时立即调用 `a.ensureDrainReservation(&state, a.drainEligibleClaim(&state), now)`——既能在打污点封锁时撤除/迁移不再容忍该机器的旧排空预留，又能在 `untaint` 释放机器时立即为排队中的大规格任务建立 `ActiveDrain` 防饿死预留。

### 2.2 HCL `tolerations` 声明层级与全块运行期动态求值契约

1. **声明层级（严格仅限任务块，不污染 `sandbox` 也不在外层聚合块重复）**：
   - **允许声明 `tolerations = [...]`（`set(string)` / `list(string)`，自动去重升序归一化）的任务块**：
     1. 顶层 `worker "<name>"`；
     2. `dynamic_worker "<name>"` 与 `serialized_worker "<name>"` 中 **`workers = [ { name = ..., tolerations = [...] } ]` 的单元素对象**（**外层 `dynamic_worker` / `serialized_worker` 块本身不设 `tolerations` 属性**，写了在 Plan 期按未知属性报错）；
     3. 顶层 `merge "<name>"`；
     4. 全部顶层 `action "<type>" "<name>"`（`git_push`、`github_pr`、`tool`）；
     5. 落 Worker 执行的轮询型 `trap "<type>" "<name>"`：**仅 `trap "probe"` 与 `trap "github_pr"` 允许声明 `tolerations`**；纯控制面驻留、永不落 Worker 的 **`trap "human"` 与 `trap "timer"` 在 Plan 期（`validateTrapSurface`）显式报错拒绝 `tolerations`**（`unsupported argument "tolerations" in trap "human" block: human traps run on the control plane without scheduling onto a worker`，`"timer"` 同理）。
   - **`sandbox "<name>"` 块不设 `tolerations` 属性**。
   - **`sofa diverge` 完整支持**：`worker`、`dynamic_worker` 分片与 `merge` 的 `ExportNodeHCL`、`self.tolerations` 只读快照（含 `sensitive` 属性脱敏导出为 `self.tolerations` 与 `concat(self.tolerations, ...)`）及 `diverge` HCL 覆盖合并完整支持 `tolerations` 属性导出与覆写。
2. **全块支持引用上游节点运行期输出（Plan 期静态早筛 + Apply 期动态求值）**：
   - 在 Plan 期：
     - 若 `tolerations` 表达式（或其已知元素）已求值为已知值，立即执行类型校验（必须为字符串集合/列表，禁止 `null` 元素；元素判空与判 `!elem.IsKnown()` 必须在 `elem.AsString()` 之前以避免带类型未知 `cty.UnknownVal(cty.String)` Panic）与 `ValidateTaintToken` 格式校验，非法字符在 `sofa validate` / `sofa plan` 期直接报错；
     - 若表达式包含未知值（`!val.IsWhollyKnown()`，例如引用了 `jsondecode(worker.decide.result).tolerations`、子模块动态输出、或 `action`/`trap` 引用了 `caller.result` 及同链前序 `action.*` 输出），Plan 期放行并持久化原始表达式源码（`worker` 在 `decodeCore` 显式置 `*deferred = true` 以确保生成 `DeferredExpression`；`merge`、`action`、`trap` 持久化 `TolerationsExpr string`）；
   - 在 Apply 期（`RunActor` 每次派发前经 `internal/applyeval` 动态求值）：
     - `worker` / `dynamic_worker` / `serialized_worker`：在 `applyeval.EvalReadyWorker`（含非延迟分支 `validateMaterializedWorker` 与延迟分支）/ `EvalDynamicWorkerList` / `EvalSerializedWorkerList` 中从求值后的对象解码并校验 `Config.Tolerations []string`；
     - `merge`：流式合并由 `RunActor` 调用 **`applyeval.EvalMergeBase`**（`EvalReadyMerge` 委托复用其结果）求值 `TolerationsExpr` 产出 `MaterializedMerge.Tolerations []string`（`areMergeBaseDepsSucceeded` 将 `tolerations_expr` 引用的上游块并入必等前置依赖，且 `run_actor.go` 的 `diverge` 节点覆盖分支显式拷贝 `mat.Tolerations = slices.Clone(overridden.Tolerations)`），随 `EnqueueCandidateReq` 传入 `MergeActor`；
     - `action` 与 `trap`（`probe` / `github_pr`）：在 `RunActor` 构造单步执行/轮询请求时，在已绑定 `caller` 与同链前序 `action` 输出的局部 `hcl.EvalContext` 中动态求值 `TolerationsExpr`（要求此时必须 `IsWhollyKnown` 并通过 `ValidateTaintToken`），用于当步选机占槽。

### 2.3 `after` 链 `action` 与轮询 `trap` 统一纳入 `ClaimSlot` / `ReleaseSlot` 槽位生命周期

为彻底消除“宿主 `worker`/`merge` 主任务结束释放槽位后，`after` 链 `action` 或 `poll_trap` 绕过 `ProcessRegistryActor` 裸跑导致正在执行 `action` 的机器被误判 `active_slots == 0` 提前发 `drained` 事件”的架构漏洞：
1. **无死信同步租约所有者哨兵与三态沙箱需求映射**：
   - `after` 链步骤与轮询探针由控制面 `TaskDispatcher`（及单测内联回退路径）通过同步 Dapr RPC 驱动，不设独立 Actor；`ClaimSlotReq` 统一填写专用哨兵常量 `OwnerActorType = registry.EphemeralSyncOwnerActorType`（`"TaskDispatcher"`）、`OwnerActorID = runID`、`RunID = runID`、`NodeAddr = hostCanon`；当持有该租约的 Worker 崩溃转 `DEAD` 时，`ProcessRegistryActor` 正常清理槽位但**跳过写入 `PendingDeadAcks` 发件箱**（避免向不存在 `OnWorkerDead` 的目标永久死信重试，同步 RPC 断连后由 `defer ReleaseSlot` 幂等兜底）；
   - **三态沙箱与架构约束映射**：
     - ① 无沙箱动作/探针（`action "git_push"`、`action "github_pr"`、`trap "github_pr"`，以及合成单测中 `Sandbox.Runtime == ""`）：`RequireHostSandbox = false`、`RequiredArch = ""`、默认最小资源地板；
     - ② 宿主沙箱（`action "tool"` / `trap "probe"` 绑定 `Sandbox.Runtime == "host"`）：`RequireHostSandbox = true`、`RequiredArch = ""`、`SchedulerDemandFor(Sandbox)`；
     - ③ 容器沙箱（`action "tool"` / `trap "probe"` 绑定容器运行时）：`RequireHostSandbox = false`、`RequiredArch = st.RequiredArch`、`SchedulerDemandFor(Sandbox)`。
2. **`action` 单步占槽、带退避 `QUEUED_SLOT` 防热自旋重试与取消释放**：
   - `RunActor` 派发 `after` 链 `action` 步骤时（同时覆盖 `TaskDispatcher.DispatchAfterStep` 与 `TaskDispatcher == nil` 内联回退双路径），通过 `ProcessRegistryActor.ClaimSlot` 申请确定性租约键 `after-action/<run_id>/<host_canon>/e<epoch>/s<step_index>`（`TaskKind = "action"`，`Tolerations` 为当步动态求值结果）；
   - 若所有健康机器均被污点封锁或满载（`Granted == false`），**绝不直接把 `action` 判为 `FAILED`，也绝不立即触发 `wakeReconcileAsync` / 同步 `Reconcile` 热自旋**！`OnAfterStepResult(SlotQueued: true)` 将 `AfterStepRecord.Status` 置为 `QUEUED_SLOT`、清除 `DispatchInFlight`、记录 `NextSlotRetryAt = now.Add(clampSlotRetry(RetryAfter))`（基于 `registry.DefaultClaimRetryInterval`）并注册退避定时器（当步骤已处于 `QUEUED_SLOT` 时抑制重复状态事件防刷屏）；`planAfterStepsForHostLocked` 仅在 `!DispatchInFlight`（配 `DispatchStartedAt` 超时自愈）且 `!now.Before(NextSlotRetryAt)` 时重新尝试派发，重试期间保持 `StatusQueuedSlot` 不提前翻回 `StatusRunning`；
   - 一旦 `ClaimSlot` 获批，锁定派发至 `(proc.AppID, proc.ProcessID)` 执行 `WorkerDaemon.ExecuteAction`，并在单步返回后**立即 `defer ReleaseSlot`**；若宿主节点或 Run 在 `QUEUED_SLOT` 期间遭遇 `DeleteRun`、`PauseRun(immediate)`、`RerunNode` 或返工 Epoch 重置，同步调用 `ReleaseSlot` 主动清理 `PendingQueue` 排队项（消除 `30s` `DefaultPendingClaimTTL` 残留预留）；
3. **轮询 `trap`（`probe` / `github_pr`）单次 Tick 占槽与即用即放**：
   - `pollTrapOnce` 携带 `token` 与 `Tolerations` 调用 `ClaimSlot`（租约键 `after-trap/<run_id>/<host_canon>/e<epoch>/s<step_index>/t<token_nano>`，`TaskKind = "trap_poll"`，`NoQueue = true`）；
   - 若 `Granted == false`，因 `NoQueue == true` 既不入持久 `PendingQueue` 也不在无状态变更时触发 `ProcessRegistryActor.saveState` 写放大，直接清除 `PollInFlight` 等待下一轮 `poll_interval` 重试；获批后执行单次 `PollTrap` 并**立即 `defer ReleaseSlot`**。

### 2.4 Worker 重启清零污点 vs 存活期 `selfFenceAndRotate` 污点无损继承

1. **进程真正重启与 Fail-Closed 参数解析**：
   - `sofa worker`（及 `sofa server --dev` 内嵌 Worker；非 `--dev` 传 `sofa server --taint` 直接报用法错误退出码 `2`）新增 `--taint`（可重复或逗号分隔，对应环境变量 `SOFA_WORKER_TAINTS`）；**显式传入 `--taint` 标志时若值为空串（如 `--taint ""`）或含空段（如 `"a,,b"`），一律 Fail-Closed 返回用法错误退出码 `2`**（防脚本未定义变量静默裸奔启动；仅当未传 `--taint` 且 `SOFA_WORKER_TAINTS` 未设置/全空白时视为空集）；
   - 每次 OS 进程全新启动时分配全新 UUID `process_id`，`RegisterProcessReq.Taints` 严格等于本次解析出的 `InitialTaints`——**重启时不传 `--taint` 即天然为无污点 `[]`**；
2. **同一 `process_id` 存活期刷新**：
   - 正常 `Heartbeat` 与同 `process_id` 容量重注册刷新时，`ProcessRegistryActor` **保留控制面当前 `proc.Taints`** 不被覆盖；
3. **进程未退出仅因网络抖动被判 `DEAD` 后的 `selfFenceAndRotate` 自愈旋转**：
   - `ProcessRegistryActor.Heartbeat` 在**所有响应分支**（含正常 `StatusHealthy` 以及 `exists == true && proc.Status == StatusDead` 触发 `FenceRequired: true` 的分支）均在 `HeartbeatResp.Taints` 中回传该 `process_id` 在控制面的最新权威 `proc.Taints`（附 `TaintsKnown: exists` 布尔位，严格区分“控制面明确污点为空 `[]`”与“记录已被淘汰未知”）；
   - `WorkerDaemon` 在内存中维护 `d.currentTaints`（初值为启动 `InitialTaints`，每次收到 `HeartbeatResp.TaintsKnown == true` 时同步刷新为控制面最新值）；当触发 `selfFenceAndRotate` 在**同一存活进程内**旋转出 `newPID` 重新调 `RegisterProcess` 时，将 `d.currentTaints` 作为 `RegisterProcessReq.Taints` 带入新记录，完美保留此前通过 API/MCP/CLI 动态打上的污点！

### 2.5 四类一等 Worker 生命周期事件（Dapr PubSub + SEP-3415 + WebSocket + CLI）

`ProcessRegistryActor` 在状态持久化保存（`saveState`）成功并**释放 `a.mu` 锁之后**，按单调递增持久化序号 `state.NextEventSeq` 生成确定性幂等 `event_id`，向 Dapr PubSub 主题 **`sofa.worker.events`** 发布事件；`Server` 内部监听该主题，一方面实时扇出至 WebSocket `/api/v1/ws`（`topic = "sofa.worker.events"`），另一方面交由 `EventIngestor.ObserveWorkerEvent` 幂等追加至 `MCPEventJournalActor("global")`（**`MCPEventJournalActor` 零代码改动**），对外暴露以下 **4 个全新 SEP-3415 一等细粒度事件**（同时自动汇入聚合事件 `sofa.control.event`）：

| 事件名 (`name`) | 触发条件（精确状态边沿） | SEP-3415 过滤参数 (`inputSchema`) | 载荷 (`data`) | 确定性幂等键 (`eventId`) |
| :--- | :--- | :--- | :--- | :--- |
| **`sofa.worker.task_started`** | `ClaimSlot` **新分配**租约成功（`ActiveSlots: N -> N+1`；同 `LeaseKey` 幂等重放**绝不**重复触发） | `process_id?`, `run_id?`, `task_kinds?[]`, `tainted_only?` (`bool`) | `{process_id, hostname, lease_id, lease_key, task_kind, run_id, node_addr, active_slots, max_concurrency, taints[], tainted}` | `evt_wtask_<process_id>_<seq>` |
| **`sofa.worker.drained`** | **仅限两类正向跃迁**（机器 `Status != DEAD`）：<br/>① 运行任务自然归零 `ActiveSlots: >0 -> 0`（`reason = "tasks_completed"`）；<br/>② 对当前 `ActiveSlots == 0` 的存活机器**新增了至少一个新污点**（含初始带 `--taint` 空闲注册或 `UpdateTaints` 引入新污点 token，`reason = "tainted_while_idle"`）。<br/>**硬性抑制**：幂等重打相同污点、移除部分/全部污点（`untaint`）、以及机器崩溃转 `DEAD` 清租约时**绝不触发**！ | `process_id?`, `reasons?[]`, `tainted_only?` (`bool`) | `{process_id, hostname, reason, active_slots: 0, max_concurrency, taints[], tainted}` | `evt_wdrain_<process_id>_<seq>` |
| **`sofa.worker.taints_cleared`** | 存活机器（`Status != DEAD`）的污点集合从**非空（`len > 0`）变为空集 `[]`**（通过 `PUT` 设空或 `PATCH` 移除完最后一个污点） | `process_id?` | `{process_id, hostname, previous_taints[], active_slots, max_concurrency, taints: [], tainted: false}` | `evt_wtclear_<process_id>_<seq>` |
| **`sofa.worker.liveness_changed`** | Worker 健康态发生真实跃迁：<br/>① `HEALTHY -> SUSPECT`（心跳超时或派发报错失联）；<br/>② `SUSPECT/HEALTHY -> DEAD`（探测失败达阈值确认死亡）；<br/>③ `SUSPECT -> HEALTHY`（`Heartbeat`、`RegisterProcess` 容量重刷或 Ping 探测成功自愈恢复） | `process_id?`, `target_statuses?[]` (`SUSPECT`\|`DEAD`\|`HEALTHY`) | `{process_id, hostname, prev_status, status, reason, active_slots, purged_leases, taints[], tainted}` | `evt_wlive_<process_id>_<seq>` |

> **注**：`hostname` 统一从 `proc.Attributes["hostname"]` 提取；`EventIngestor.ObserveCapacity` 计算通用 `freeSlots` 时**仅累加无污点（`len(proc.Taints) == 0`）的 `HEALTHY` 节点空闲槽位**，避免维护态污点机器遮蔽普通排队任务的 `queue_blocked` 容量死锁告警；`tainted_only: true` 过滤参数仅匹配 `data.tainted == true` 的事件（故开启 `tainted_only: true` 时自然不包含 `taints_cleared`）。

### 2.6 REST API、MCP Tool 与 Web UI 污点读写契约

1. **REST API（均受 `SOFA_API_TOKEN` Bearer 鉴权与 `Origin` 反 CSRF 保护）**：
   - `GET /api/v1/workers`：`WorkerView` 新增 `Taints []string`（`json:"taints"`，始终非 `nil`，无污点序列化为 `[]`），`PlacementRejectionsView` 新增 `Tainted int`（`json:"tainted"`）；
   - `PUT /api/v1/workers/{process_id}/taints`：请求体 `{"taints": ["..."]}`（用 `*[]string` 解码：**缺省 `"taints"` 字段如 `{}` 或传 `{"taints": null}` 一律返回 `400 Bad Request`**；显式传 `{"taints": []}` 清空全部污点返回 `200 OK`）；
   - `PATCH /api/v1/workers/{process_id}/taints`：请求体 `{"add": ["..."], "remove": ["..."]}`（同请求内若同一 token 同时出现在 `add` 与 `remove`，直接返回 `400 Bad Request` 拒绝歧义；**`add` 与 `remove` 均为空如 `{}` 时按幂等空操作直接返回当前快照 `200 OK`，不写盘、不发事件**；否则计算 `(current ∪ add) \ remove`）；
   - **统一响应体 `WorkerTaintsResponse`（HTTP `200 OK`）**：
     ```json
     {
       "process_id": "worker-1",
       "status": "HEALTHY",
       "taints": ["upgrading"],
       "previous_taints": [],
       "active_slots": 0,
       "max_concurrency": 10,
       "drained": true
     }
     ```
     （其中 `drained` 定义为 `status != "DEAD" && active_slots == 0 && len(taints) > 0`）；
   - **错误状态码**：非法污点名 / 超 `64` 上限 / `PUT` 缺 `taints` 字段 / `add` 与 `remove` 冲突 → `400 Bad Request`；`process_id` 不存在 → `404 Not Found`；目标 Worker 已处于 `DEAD` 退役态 → `409 Conflict`；`ProcessRegistryActor` 未配置 → `503 Service Unavailable`。
2. **MCP（`/mcp`，对已鉴权客户端默认开放）**：
   - `sofa://workers/capacity` Resource：因直接复用 `GET /api/v1/workers` 视图构造器，自动透出每台机器的 `taints` 与排队漏斗 `tainted` 计数；
   - 新增控制面写工具 **`sofa_update_worker_taints`**：
     - 入参：`{ process_id: string, mode: "add" | "remove" | "set", taints?: string[] }`（`mode == "add"` 或 `"remove"` 时 `taints` 至少 1 项；`mode == "set"` 时允许空数组 `[]` 清空污点；标记 `idempotentAnnotations`）；
     - 委托 `internal/server` 共享编排方法执行，返回与 REST 完全同构的 `WorkerTaintsResult`。
3. **Web UI（`web/src/views/WorkersView.vue`）**：
   - 每张非 `DEAD`（及 `includeDead` 下的只读 `DEAD`）Worker 卡片展示琥珀色污点胶囊区（`data-testid="worker-taints"`），支持点击胶囊上的 `×` 一键移除单个污点、点击 `+ Taint` 内联输入（前端校验、去重并字典序 `.sort()`）添加新污点、以及当 `taints.length >= 1` 时显示 `Clear Taints`（`data-testid="clear-worker-taints"`）一键清空（`DEAD` 机器禁用编辑按钮）；写操作返回后立即使用响应乐观更新卡片 `taints` 并配合 `pendingReload` 穿透 `load()` 的 `inFlight` 守卫补拉最新列表；
   - 顶部工具栏新增污点状态筛选 `data-testid="taint-filter"`（4 项：`All` / `Tainted Only` / `Untainted Only` / `Drained`，与分片 `142` 的 `nested-virt-filter` 并存）及关键字搜索污点名；`Pending Queue` 漏斗同步展示 `Tainted` 阻塞计数。

### 2.7 CLI 污点操控与零竞态排干等待（`sofa workers taint / untaint / wait-idle`）

1. **命令集**：
   - `sofa workers list`：新增 `TAINTS` 列（紧随 `STATUS` 之后；与 Track D 分片 `141` 合入后的完整表头为 `PROCESS_ID HOST/OS IP STATUS TAINTS RUNTIMES NESTED_VIRT CPU (USED/ALLOC) MEMORY (USED/ALLOC) GPUS (USED/HEALTHY/TOTAL) NOTES`），`Pending Queue` 漏斗摘要同步输出 `tainted=<N>`；
   - `sofa workers taint <process_id> <taint>... [--replace] [--wait] [--timeout <dur>] [--json]`：默认增量 `PATCH add`，传 `--replace` 时走 `PUT` 全量替换；若传 `--wait`，在打污点成功后立即无缝进入与 `wait-idle` 完全一致的零竞态排干等待流程；
   - `sofa workers untaint <process_id> [<taint>...] [--all] [--json]`：传具体污点名走 `PATCH remove`，传 `--all`（与位置污点参数互斥）走 `PUT {"taints": []}` 一键清空；
   - `sofa workers wait-idle <process_id> [--allow-untainted] [--timeout <dur>]`：管道友好的零竞态排干阻塞命令（除参数错误退出码 `2` 与 `SIGINT` `130` 外，包括超时 `124` 在内的所有业务终态在 `stdout` 严格输出一行最终结算 JSON，诊断仅写 `stderr`）；
   - `sofa events watch`：支持 `--event` 订阅全部 4 个新事件，并新增 `--worker <process_id>` 与 `--tainted-only` 过滤标志。
2. **`wait-idle`（及 `taint --wait`）线性化 Subscribe-Before-Snapshot 协议与退出码契约**：
   - **Step 1**：调用 `/mcp` `events/poll`（订阅 `sofa.control.event`，`arguments: {"process_id": id, "event_names": ["sofa.worker.drained", "sofa.worker.taints_cleared", "sofa.worker.liveness_changed"]}`，**注意严禁传 `tainted_only: true`** 以免服务端滤掉 `taints_cleared`，`cursor: null`）锚定事件账本尾部 `cursor`；
   - **Step 2**：立即调用 `GET /api/v1/workers?include_dead=true` 检查目标 `<process_id>` 权威快照：
     - 未找到记录 → `stdout` 输出 `{"process_id": id, "settled": false, "aborted_reason": "not_found"}` 并以退出码 **`1`** 退出；
     - `status == "DEAD"` → `stdout` 输出 `{"process_id": id, "status": "DEAD", "settled": false, "aborted_reason": "worker_dead"}` 并以退出码 **`1`** 退出；
     - `!allowUntainted && len(taints) == 0`（机器当前无任何污点，例如在 `taint` 与 `wait-idle` 两步脚本间隙被他人并发 `untaint --all` 清空，或运维忘打污点） → `stdout` 输出 `{"process_id": id, "status": status, "taints": [], "active_slots": slots, "settled": false, "aborted_reason": "taints_cleared"}` 并以专用退出码 **`3`** 退出；
     - `active_slots == 0`（已排空！） → `stdout` 输出单行结算 JSON 并以退出码 **`0`** 立即成功返回！
   - **Step 3**：若 `active_slots > 0`，从 Step 1 锚定的 `cursor` 建立 `events/stream`（断线或不支持时自动回退 `events/poll`，发生 `truncated: true` 时立即重跑 Step 2 快照对账）：
     - 收到 `sofa.worker.drained` → 拉取最新快照复核：若节点已不存在或 `status == "DEAD"` 写 JSON 退 **`1`**；若 `!allowUntainted && len(taints) == 0` 写 JSON 退 **`3`**；若复核时恰好已有新容忍任务抢占槽位（`active_slots > 0`），**继续留在事件流循环等待下一次 `drained`**；确认 `active_slots == 0` 后输出单行 JSON 退 **`0`**；
     - 收到 `sofa.worker.taints_cleared`（且 `!allowUntainted`） → 输出 `aborted_reason: "taints_cleared"` 单行 JSON，退出码 **`3`**；
     - 收到 `sofa.worker.liveness_changed`：若 `status == "SUSPECT"` **继续等待自愈不退出**；若 `status == "DEAD"` → 输出 `aborted_reason: "worker_dead"` 单行 JSON，退出码 **`1`**；
     - `--timeout` 到期 → `stdout` 输出 `{"process_id": id, "settled": false, "aborted_reason": "timeout"}` 并以退出码 **`124`** 退出；用法参数错误 → 退出码 **`2`**；`SIGINT` → 退出码 **`130`**。

---

## 3. 全量保姆级微切片拆分总表（`143`–`151`，共 9 个单领域微切片）

> **执行铁律与渐进式双轨生成底座衔接（`129b`–`129d` 先行）**：
> 1. 下游 Agent 必须严格在 **Track A 收敛分片 `129b` → `129c` → `129d` 全部合并上线后** 再按本表拓扑顺序推进 Track E，且每个切片独立走完 Spec Kit + TDD 闭环、独立通过验收命令、独立 `git commit` & `git push`，严禁跨切片混改或将 Go 与 Vue 混在同一切片提交！
> 2. **唯一生产状态机真源与共享协议 DTO 分工**：经 `129c`/`129d` 硬接线后，孤立影子包 `internal/actor/process` 已删除，线上运行与全仓跨包集成测试（`server`、`run`、`node`、`daemon`）均已硬接线至 **`internal/actor/gen/registry` 与 `internal/actor/gen/merge`**，而老包 `internal/actor/{registry,merge}` 保留不动仅提供全仓共享协议结构体（`types.go` 与 `ClientStub`）。因此分片 `145` / `146` 严禁回退去改老包手写状态机：协议字段加在 `internal/actor/{registry,merge}/types.go`，状态机与调度逻辑唯一落在 `contracts/actors/registry_spec.go` + `internal/actor/gen/{registry,merge}` 并通过 `sofa-spec-gen`、`hookspurity` 与 `verify-tla` 门禁！

| 切片编号 | 蓝图文档 | 核心目录 / 文件范围（严格控单切片体积） | 前置依赖 | 核心交付物 |
| :---: | :--- | :--- | :---: | :--- |
| **`143`** | [143-worker-and-merge-tolerations-schema-and-applyeval.md](./143-worker-and-merge-tolerations-schema-and-applyeval.md) | `internal/spec/taints*.go`<br/>`internal/worker/spec/*`<br/>`internal/merge/spec/*`<br/>`internal/planner/export*.go`<br/>`internal/applyeval/eval*.go`<br/>`internal/diverge/*` | 无 | 污点标识符正则与子集校验原语；`worker`、`dynamic_worker`/`serialized_worker` 单元素对象（禁外层块）与 `merge` 的 `tolerations` HCL Schema、Plan 导出、`applyeval` 运行期动态求值及 `diverge` 导出/覆盖 |
| **`144`** | [144-action-and-trap-tolerations-schema-and-applyeval.md](./144-action-and-trap-tolerations-schema-and-applyeval.md) | `internal/action/spec/*`<br/>`internal/trap/spec/*`<br/>`internal/planner/export*.go`<br/>`internal/applyeval/after*.go`<br/>`docs/hcl-contract.md` | `143` | `action`（`git_push`/`github_pr`/`tool`）与轮询 `trap`（`probe`/`github_pr`）的 `tolerations` Schema（`trap "human"`/`"timer"` Plan 期拦截）、`TolerationsExpr` 导出、`applyeval` 含 `caller`/前序输出的运行期动态求值及 `docs/hcl-contract.md` 更新 |
| **`145`** | [145-registry-worker-taints-placement-funnel-and-events.md](./145-registry-worker-taints-placement-funnel-and-events.md) | `internal/actor/registry/types.go`（+`ClientStub`）<br/>`contracts/actors/registry_spec.go`<br/>`internal/actor/gen/registry/*` | `129d`, `143` | `ProcessRecord.Taints`、`OnUpdateTaints`（1-bit `WorkerTainted` 控制态投影 + `ActiveDrain` 双向复核 + TLC 验证）、`ClaimSlotReq.{Tolerations,TaskKind,NoQueue}`、第 7 漏斗维度 `PlacementRejections.Tainted`、`HeartbeatResp.{Taints,TaintsKnown}` 及锁外发布 `sofa.worker.events` 四类事件 |
| **`146`** | [146-actor-dispatch-tolerations-and-after-slot-leases.md](./146-actor-dispatch-tolerations-and-after-slot-leases.md) | `internal/actor/node/*`<br/>`internal/actor/merge/types.go`<br/>`internal/actor/gen/merge/*`<br/>`internal/actor/run/{after_chain,after_chain_poll,task_dispatcher,run_actor}*.go` | `129c`, `144`, `145` | `NodeActor` 与线上 `gen/merge` `MergeActor` 透传动态求值后的 `Tolerations`；`RunActor` 将 `after` 链 `action`（无机器时转 `QUEUED_SLOT` 退避重试而非报错，取消时释放）与 `poll_trap`（`NoQueue: true` 单 Tick 占槽即放）全面纳入 `ClaimSlot`/`ReleaseSlot` |
| **`147`** | [147-worker-startup-taints-and-self-fence-preservation.md](./147-worker-startup-taints-and-self-fence-preservation.md) | `internal/worker/daemon/*`<br/>`internal/cli/{worker_cmd,server_cmd}*.go` | `145` | `sofa worker --taint` / `SOFA_WORKER_TAINTS`（及 `sofa server --dev --taint`）启动校验与初始注册；`WorkerDaemon` 心跳同步最新污点并在未退出进程的 `selfFenceAndRotate` 中无损继承，真进程重启严格按 `--taint` 清零/初始化 |
| **`148`** | [148-workers-taints-rest-api-and-mcp-tool.md](./148-workers-taints-rest-api-and-mcp-tool.md) | `internal/server/{server,workers_handlers,mcp_write_port}*.go`<br/>`internal/mcpserver/{types,tools_write}*.go`<br/>`internal/uidemo/workers.go` | `145` | `GET /api/v1/workers`（含 `sofa://workers/capacity`）透出 `taints` 与 `tainted` 漏斗；新增 `PUT` / `PATCH /api/v1/workers/{process_id}/taints`；新增默认开放的 MCP 写工具 `sofa_update_worker_taints` 及 `--ui-demo` 污点演示夹具 |
| **`149`** | [149-sep3415-and-ws-worker-lifecycle-events.md](./149-sep3415-and-ws-worker-lifecycle-events.md) | `internal/mcpserver/{event_ingestor,events_rpc}*.go`<br/>`internal/server/{ws_hub,server}*.go` | `145` | `Server` 订阅 Dapr PubSub `sofa.worker.events` 扇出至 `/api/v1/ws` 与 `EventIngestor.ObserveWorkerEvent`；SEP-3415 目录正式发布 `sofa.worker.{task_started,drained,taints_cleared,liveness_changed}` 四大事件（接入 `poll`/`stream`/`webhook` 与 `sofa.control.event`） |
| **`150`** | [150-cli-workers-taint-untaint-wait-idle-and-events-watch.md](./150-cli-workers-taint-untaint-wait-idle-and-events-watch.md) | 仅 `internal/cli/{client,workers_cmd,events_cmd}*.go`（单包） | `148`, `149` | `sofa workers list` 新增 `TAINTS` 列；实现 `sofa workers taint [--replace] [--wait]`、`untaint [--all]`、`wait-idle [--allow-untainted]`（Subscribe-Before-Snapshot 协议与 `0`/`1`/`2`/`3`/`124` 退出码）；`sofa events watch` 支持 `--worker` 与 `--tainted-only` |
| **`151`** | [151-web-ui-workers-taints-display-filter-and-editor.md](./151-web-ui-workers-taints-display-filter-and-editor.md) | 仅 `web/src/api/{types,client}.ts`<br/>`web/src/views/WorkersView.{vue,spec.ts}`（纯前端 4 文件） | `148` | `WorkersView.vue` 污点胶囊展示、内联 `+ Taint`（去重排序）添加 / `×` 单项移除 / `Clear Taints` 交互（乐观更新 + `pendingReload` 穿透 `inFlight` 守卫，`DEAD` 节点只读）、4 项 `taint-filter` 筛选、`Pending Queue` `Tainted` 漏斗列及 Vitest 全覆盖单测 |
