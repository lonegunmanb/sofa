# Stage 5 P0 架构级修复总纲：基于唯一事实来源的跨角色统一交接协议状态机（Unified Handoff Protocol）

> **优先级**：**P0（最高优先级，根治 `merge` / `worker` 跨 Actor 丢通知假 `RUNNING` 卡死、累加超时与重复扣减返工额度）**
> **批次编号**：`bugfix-handoff-protocol`（含 `01`–`04` 四个单职责微切片）
> **适用前置**：`045`–`048a`（已合入 `main`；与 `bugfix-merge-conflict-retry-ref-alignment` 正交互补）
> **面向开发与 QC Agent 的强制阅读说明**：
> 本批次所有协议规则已通过 `/grill-me` 逐条对齐冻结。在为本批次任一微切片执行 `/speckit-specify`、`/speckit-plan`、`/speckit-tasks` 或编写代码前，**必须完整阅读本总纲及对应微切片蓝图**，严格围绕 `internal/protocol` 唯一事实状态表驱动各角色行为，**严禁在各 Actor / Daemon 中重新散落手写未受协议表约束的隐式状态跳转，严禁将多个微切片合并成巨石提交**。

---

## 1. 线上故障复盘与系统性病根定位

### 1.1 触发事故现场（`merge.integrate` 假 `RUNNING` 死锁）
在自举合入 4 个子切片（`b/c/d/a`）时，远端分支 `merge_integrate_e2709402` 实际已完成全部 4 个子切片的 rebase、`go_quality` 门禁校验与远端推送（最新提交 `7ebf1c62b`），宿主机无任何残留容器或 Git 进程，但控制面 `merge.integrate` 永久停留在 `RUNNING`，节点 `error_message` 残留：
```text
error invoking binding MergeActor/cce3b5e7...: rpc error: code = Canceled desc = context canceled
```

### 1.2 全系统三层同构协议错位（“下级喊一嗓子就下班 vs 上级死等包送到家”）
深度审计代码后确认，这并非孤立超时偶发问题，而是控制面与执行面 **三层跨角色交接契约普遍失配** 导致的系统性缺陷：

1. **5 秒短超时跨 5 跳同步连环传染**：
   - `WorkerDaemon` 交差仅设 `5s` 超时（`internal/worker/daemon/daemon.go:811, 1005`），但该 `ctx` 被同步串联透传了整条调用链：`WorkerDaemon` → `NodeActor` / `MergeActor` → `RunActor.OnNodeEvent` / `OnMergeCandidateResult` → `RunActor.Reconcile` → `MergeActor.EnqueueCandidate` → `ConfigActor` / `ProcessRegistryActor` / `WorkerDaemon`。最外层秒表实际统计的是 **所有下游派发动作的累加总耗时**，一旦超过 5 秒即中途掐断下游正常派单。
2. **三层“三不管”交接漏洞**：
   - **合并工头 → 总调度（`MergeActor` → `RunActor`）**：`MergeActor` 落盘 `History` 后执行 `_ = notifier.OnMergeCandidateResult(...)`（`internal/actor/merge/actor.go:491`），报错直接丢弃并休眠；随后 `RunActor` 定时巡检重试 `EnqueueCandidate` 时，`MergeActor` 命中历史去重返回 `TicketStatusCompleted` 但不再补发通知，而 `RunActor`（`internal/actor/run/run_actor.go:879-886`）盲目将已完成单写成 `"ENQUEUED"` 且漏清 `ErrorMessage`，导致后续巡检永远跳过、收敛永远差一单，形成永久死锁。
   - **普通节点 → 总调度（`NodeActor` → `RunActor`）**：`NodeActor` 完成任务后同样执行 `_ = notifier.NotifyNodeEvent(...)`（`internal/actor/node/actor.go:859`）吞错下班，而 `RunActor` 对已处于 `QUEUED_SLOT` / `RUNNING` 的节点从不反查，一旦单次通知超时同样会永久假 `RUNNING`。
   - **工人进程 → 节点/工头（`WorkerDaemon` → `NodeActor` / `MergeActor`）**：`WorkerDaemon` 执行单次 5 秒 `_ = ReportNodeOutcome` / `_ = ReportCandidateResult` 失败后直接丢弃作业并释放工位槽位；由于工人进程本身存活、心跳正常，不会触发 `OnWorkerDead`，导致上游 Actor 永久傻等。
3. **重做与乱序恢复的衍生竞争漏洞**：
   - `EnqueuedSources` 仅存裸字符串，未绑定 `SourceEpoch`：冲突打回（`REWORK_REQUIRED`）时若通知重试或锁外 `AdvanceForRework` 失败，会导致 `ReworkCounts` / `FallbackCounts` 重复扣减，或拿未升版的旧 `Epoch` 死循环重派；
   - 早期切片补账时若直接用其历史 `MergedCommitSHA` 覆写 `mRec.CommitSHA`，会将已推进到最新切片的合并分支尖端倒退回旧版本；
   - `MergeActor.findActiveOrTerminalTicket` 未纳入 `TicketStatusFailed`，导致硬故障丢回执后无限重排诈尸。

---

## 2. `/grill-me` 冻结的 5 条核心设计铁律

### 铁律一：建立协议状态机的唯一事实来源（`internal/protocol`）
- 新建纯内存、零外部 I/O 依赖的 `internal/protocol` 包，将跨角色交接抽象为**全局唯一的状态转换表**。
- **严守管辖边界**：协议表**只管“上下级交接握手与生命周期状态流转”**（派单、接单、执行中、报喜、冲突打回升版、硬故障、暂停取消、签收销账）；HCL 求值、DAG 拓扑排序、Git rebase、容器执行等业务细节留在表外各司其职。
- **静态自检门禁**：单测内置表完整性校验器 `ValidateAllTables()`，自动穷举验证：任何非终态必有重试/推进出口、重复投递必幂等零副作用、过期/已删必可退场，编译与单测期直接封杀“三不管”状态。

### 铁律二：全系统上下统一交接规矩——“没拿到上级签收章，下级绝不下班”
全仓所有跨角色汇报与关键控制指令，废除“喊一嗓子不管通没通就走”的写法，统一收敛为同一种 **待签收箱（Outbox）+ 明确签收裁决（`AckVerdict`）** 模型：
1. **`AckAccepted`（正式签收章）**：上级首次验明版本并落盘记账成功，下级销账下班；
2. **`AckDuplicateNoOp`（重复敲门补盖章）**：上级发现同一单号/版本号已处理过，**绝不重复改账、绝不二次扣减 `ReworkCounts` / `FallbackCounts`**，直接补盖签收章放行下级下班；
3. **`AckStaleOrDeleted`（作废免签章）**：上级发现整个 Run 已删除（`NOT_FOUND` / `DELETED`）或 `Epoch` 已过期作废，直接回盖“作废免签章”；下级收到后立即销账关闹钟下班，杜绝“幽灵催命鬼”死循环；
4. **`AckRetryableError`（可重试传输/超时错误）**：电话没打通或上级暂不可用，下级保留待交差记录（Actor 靠持久化 Dapr Reminder 唤醒重打，平时无待签收单时注销闹钟零开销休眠；Worker 靠内存退避重试并持有槽位租约直至签收）。

### 铁律三：冲突打回“先锁版、亲口确认升版后才重派”
- 每个合并候选在 `RunActor` 账本中必须绑定 `SourceEpoch`（当前第几版作业），显式经历 `ENQUEUING` → `ENQUEUED` → `MERGED | REWORK_ADVANCING | FAILED` 单向流转。
- 首次进入 `REWORK_ADVANCING` 时精确扣减 **1 次** `ReworkCounts`，锁定 `TargetSourceEpoch = SourceEpoch + 1` 与对齐后的 `(BasedSource, BaseSHA)`。
- `NodeActor.AdvanceForRework` 支持 `ExpectedEpoch` 幂等保护（若当前已是 `ExpectedEpoch` 直接返回成功，绝不误升到 `E+2`）；在 `RunActor` 拿到源节点确认升至 `TargetSourceEpoch` 之前，源节点绝不切回可派发的旧版 `PENDING`。

### 铁律四：尖端版本单调保护与硬故障/人工暂停严格区分
- **尖端版本保护**：补齐历史合并单时，Run 独占分支始终以 `MergeActor` 的 `LatestTargetSHA`（目标分支最新尖端提交）为准，共享分支仅按历史顺序单调前推，绝不用早期子任务的旧 `MergedCommitSHA` 倒退覆盖；每次有效推进同步清空残留的 `ErrorMessage`。
- **硬故障 vs 人工取消**：`TicketStatusFailed`（如 Git 鉴权错误、镜像拉取失败）纳入 `MergeActor` 终态去重并直接驱动流水线 `FAILED` 停机，绝不无限重排；`TicketStatusCancelled`（`PauseRun(immediate)` 人工取消）在 `ResumeRun` 时允许同版本正常重新入队；`PAUSING`（计划暂停）期间允许在途合并继续完成签收收尾。

### 铁律五：接力棒挂断 + 单步独立 30 秒秒表（消灭累加总超时）
- **记账即挂断（Relay Detach）**：在 Dapr 运行时中，`NodeActor` / `MergeActor` 收到工人汇报、`RunActor` 收到节点/工头汇报时，完成自身状态落盘并注册 `10ms` 持久化自唤醒 Reminder 后**立即返回签收响应挂断电话**，在下一个独立 Actor Turn（严格保持 Dapr Actor 单线程串行模型，不起脱离 Turn 锁的裸后台 goroutine）中接力执行下游通知或 `Reconcile`。
- **单步独立掐表**：每次跨 Actor / 跨服务出站调用均通过 `protocol.NewStepContext(30 * time.Second)` 独立创建单步超时 Context，绝不把上游剩余倒计时或同轮前序节点的耗时传染给下一个节点。

---

## 3. 微切片拆分矩阵（遵循 Anti-Monolith 铁律）

本批次严格拆分为 **4 个职责单一、可独立验证、按序递进的微切片**（注：`sofa logs` 查询 `merge` 节点返回 404 属于 `runMergeTask` 尚未接入 `logPipeline` 的独立可观测性问题，不混入本控制面协议批次）：

| 顺序 | 切片编号 | 蓝图文档 | 核心职责与修改包边界 | 前置依赖 |
| :---: | :--- | :--- | :--- | :--- |
| **1** | `bugfix-handoff-01-protocol-table` | [bugfix-handoff-01-protocol-table.md](./bugfix-handoff-01-protocol-table.md) | 新建纯内存 `internal/protocol` 包：定义三层交接唯一事实转换表、`AckVerdict` 分类器、`NewStepContext(30s)` 及静态完整性/故障注入自检单测 | 无（零外部耦合底座） |
| **2** | `bugfix-handoff-02-merge-and-rework` | [bugfix-handoff-02-merge-and-rework.md](./bugfix-handoff-02-merge-and-rework.md) | `MergeActor` 待签收箱与 `FAILED` 终态去重、`RunActor` 合并状态机接入 `internal/protocol`、`REWORK_ADVANCING` 与 `NodeActor.AdvanceForRework` 幂等升版、尖端 SHA 保护、`PAUSING` 收尾与单步秒表 | `01` |
| **3** | `bugfix-handoff-03-node-outbox-and-relay` | [bugfix-handoff-03-node-outbox-and-relay.md](./bugfix-handoff-03-node-outbox-and-relay.md) | `NodeActor` 待签收箱 + 催收 Reminder、`RunActor.OnNodeEvent` 水位线幂等防双扣 `FallbackCounts`、Dapr `10ms` 记账即挂断接力唤醒 | `01`, `02` |
| **4** | `bugfix-handoff-04-worker-delivery-ack` | [bugfix-handoff-04-worker-delivery-ack.md](./bugfix-handoff-04-worker-delivery-ack.md) | `WorkerDaemon`（`runNodeTask` / `runMergeTask`）接入 `internal/protocol`：30s 单步超时 + 指数退避重试直至签收/世代围栏失效，签收后再释放槽位租约 | `01`（与 `02`/`03` 文件正交） |

---

## 4. 每切片通用质量与提交流程门禁

1. **No Spec, No Code**：每个微切片在修改生产代码前，必须在 `specs/<slice-id>/` 下建立对应的 `spec.md`、`plan.md`、`tasks.md`。
2. **强制 Red → Green → Refactor TDD**：必须先编写复现对应协议漏洞的失败测试，确认因预期原因失败后再编写最小生产代码。
3. **全绿门禁与逐片原子推送**：每完成一个微切片并通过 `gofmt -l .`、`go vet ./...` 与 `go test ./... -count=1` 后，立即执行原子 `git commit` 与 `git push`，保持工作树干净后再进入下一微切片。
