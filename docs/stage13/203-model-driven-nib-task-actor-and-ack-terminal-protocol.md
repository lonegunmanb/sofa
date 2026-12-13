# 分片 203：模型生成式 `nib.TaskActor` 与 `AckTaskTerminal` / 写前预挂 Reminder 协议

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 D（`TaskActor` 与 `Registry` 协议加固及分层形式化验证）
> **前置依赖**：`202`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在净空后的 `nib/` 中新建完全符合 `.golangci.yml`（`funlen <= 80`、`gocognit <= 30`）与 `hookspurity` 门禁的模型驱动式 `nib.TaskActor`（`nib/actor/task` + `nib/actor/task/domain` + `contracts/actors/task_spec.go` → `nib/actor/gen/task`），完整落地第四章全部单 Actor 协议不变量：
  1. **四元组版本围栏（4.1 节）**：`Generation`（绑定 `TaskID`）、`Attempt`（Worker `DEAD` 换机 / `DecisionAnswered` 授权恢复 / `PAUSED` 恢复时递增）、`LeaseID`、`CheckpointSeq`（同 `Generation` 内跨 `Attempt` 单调递增）；检查点与终态结算强制校验当前活跃 `(Generation, Attempt, LeaseID)`；
  2. **11 态闭式状态枚举与暂停收敛（4.4 节）**：`QUEUED`、`CLAIMING`、`LAUNCHING`、`RUNNING`、`WAITING_HUMAN`、`DECISION_ANSWERED`、`PAUSING`、`PAUSED`、`SUCCEEDED`、`FAILED`、`CANCELED`；等待态（`WAITING_HUMAN`/`DECISION_ANSWERED`）与暂停态（`PAUSED`）严格 0 租约；
  3. **绑定 `(ControlVersion, DecisionID)` 的两步恢复握手（4.4 节，铁律 8）**：
     - 人类提交回答后，Task 仅允许从 `WAITING_HUMAN` 转入静止态 `DECISION_ANSWERED`，**绝不自行入队抢槽位**；
     - 上层调用 `ResumeTask` 时，必须同时校验 `req.ControlVersion > state.AppliedControlVersion` 以及（从决策恢复时）`req.DecisionID == state.PendingDecisionID`，通过后方可更新 `AppliedControlVersion`、递增 `Attempt++` 并转入 `QUEUED`；
  4. **`SubmitDeadline` + `AckTaskTerminal` 终态采纳确认协议（4.3 节，铁律 6）**：
     - `IssuedAt` 与 `SubmitDeadline`（`MaxSubmitLifetime = 15m`、`MaxClockSkew = 30s`、`TombstoneTTL = 1h`）严禁顺延；`Cancel`/`Pause` 先于 `Submit` 到达时写入预置拦截记录；
     - 进入终态（`SUCCEEDED`/`FAILED`/`CANCELED`）时原子挂上托管锁 `ArtifactPin(Holder = "nib.terminal:" + TaskID)`，立即将租约加入 `PendingReleases` 释放，并持久保留百字节级 `TerminalReceipt`（`TaskID, Generation, Status, OutcomeDigest, ArtifactRefs, FinishedAt`），最长保留 `UnackedTerminalRetention = 7d`，**严禁随 `SubmitDeadline` 到期删除未确认的 `TerminalReceipt`**；
     - 收到上层 `AckTaskTerminal(TaskID, Generation)` 后解锁 `nib.terminal` Pin 并将记录转入短时尾包去重回收；
  5. **写前预挂持久 Reminder 状态机（4.5 节，铁律 7）**，统一覆盖 `PendingEvents` Outbox 与 `PendingReleases`：
     - 写入新待发事件或新待释放租约前，于当前 Actor Turn 互斥锁内先确保周期持久 Reminder 注册成功；**`RegisterReminder` 失败必须立即返回错误中止，严禁提交新状态**；
     - `SaveState` 原子落盘（Outbox 上限 `MaxPendingOutboxEvents = 1024`，超限返回 `ErrOutboxBackpressure`；独立业务 `EventID` 严禁合并，仅 `wake` 可合并），随后立即尝试投递/释放；
     - **仅在同一个 Actor Turn 互斥锁内确认队列彻底排空（`len == 0`）的同一临界区内同步调用 `UnregisterReminder`**，严禁在锁外或异步 goroutine 中注销；
     - `TaskActor` 仅在收到 `ProcessRegistryActor` 返回 `ClosedClaims` 确认后才清除 `PendingReleases` 义务；
  6. 运行 `sofa-spec-gen` 生成 `nib/actor/gen/task`，并执行 `scripts/verify-tla.sh` 完成 `TaskActor` 单 Actor TLC 验证与 `proofs.lock.json` 锁定。
- **严禁触碰的禁区**：
  - 严禁手改 `nib/actor/gen/task` 生成代码（铁律 11）；
  - 严禁在 `nib/actor/task` 引入任何 `sofa/internal`、Git、HCL、`cty` 或 DAG 概念（必须通过 `[NIB001]` + `[NIB002]`）；
  - 严禁任何函数超过 `funlen <= 80` 或 `gocognit <= 30`（铁律 1）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/actor/task/*.go` | `TaskActor` DTO、接口、`TerminalReceipt`、`ArtifactPin` 接口钩子与 Outbox/Reminder 辅助类型 |
| Create | `nib/actor/task/domain/*.go` | 纯函数领域状态转移逻辑（四元组围栏、11 态状态机、双键恢复、`TerminalReceipt`、写前预挂 Reminder 队列管理） |
| Create | `contracts/actors/task_spec.go` | `TaskActor` 形式化规约 |
| Create | `nib/actor/gen/task/*` | 由 `sofa-spec-gen` 生成的 `TaskActor` 宿主代码 |
| Modify | `nib/actorrt/*.go`（如需补充通用写前预挂 Reminder 原语） | 支撑 Turn 锁内写前 `RegisterReminder` 失败中止与空队列同步 `UnregisterReminder` |
| Create | `nib/actor/task/domain/*_test.go`、`nib/actor/gen/task/*_test.go` | 全状态转移、围栏拒收、双键握手、写前 Reminder 失败回滚、Outbox 背压与 `AckTaskTerminal` 单测 |

---

## 3. 核心契约与验收标准

1. `go run ./cmd/hookspurity ./nib/...` 零告警；`go run ./cmd/nibboundary ./nib/...`（`[NIB001]` + `[NIB002]`）零告警。
2. `scripts/verify-tla.sh` 对 `TaskActor` 单 Actor TLC 模型验证通过并锁入 `verification/tla/generated/proofs.lock.json`。
3. 单元测试验证：`RegisterReminder` 注入失败时不提交 `SaveState`；`PendingEvents` 超 `1024` 返回 `ErrOutboxBackpressure`；`DECISION_ANSWERED` 缺 `DecisionID` 或 `ControlVersion` 未严格递增时拒绝恢复；过期 `Attempt`/`LeaseID` 的检查点与结算全部拒收；未确认 `TerminalReceipt` 不随 `SubmitDeadline` 删除。
4. 门禁验收：`go run scripts/check-go-quality.go` 全绿。
