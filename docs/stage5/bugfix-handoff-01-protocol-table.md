# Stage 5 P0 微切片 1：`bugfix-handoff-01-protocol-table`（唯一事实交接协议表与静态自检器）

> **所属批次**：[bugfix-handoff-protocol-overview.md](./bugfix-handoff-protocol-overview.md)（第 1 / 4 片）
> **前置依赖**：无（纯领域基础包，零外部进程/Dapr/Git/容器依赖）
> **独占文件范围**：
> - `internal/protocol/handoff.go`（核心角色、边界、签收裁决、状态与动作原语定义）
> - `internal/protocol/table.go`（唯一事实状态转换表与运行时动态查表入口）
> - `internal/protocol/validate.go`（协议表完整性、无死锁、幂等性静态自检器）
> - `internal/protocol/step_ctx.go`（单步独立 30 秒超时与退避策略原语）
> - `internal/protocol/handoff_test.go`（表完整性体检测试与乱序/丢包/重放仿真测试）
> - `specs/bugfix-handoff-01-protocol-table/`（Spec Kit 规范产物）
>
> **范围红线**：本切片**严禁**修改 `internal/actor/*` 或 `internal/worker/*` 中的现有生产代码，确保协议表本身先作为独立、100% 经数学自检验证的纯 Go 底座合入。

---

## 1. 设计目标

把原本散落在 `RunActor`、`MergeActor`、`NodeActor`、`WorkerDaemon` 各自 `if/else` 中的隐式交接假设，收敛到 `internal/protocol` 的**唯一事实状态转换表**中，满足：
1. 任意角色在收到事件或 RPC 响应时，调用统一的查表函数即可得知 **“下一个状态是什么、该回什么章、该不该销账下班、该不该重试、能不能扣返工计数”**；
2. 单元测试通过 `ValidateAllTables()` 对整张表做静态图遍历自检，任何违反“未签收不下班”、“作废免签退场”或“重复投递零副作用”的表项修改都会直接令单测红灯失败。

---

## 2. 核心类型与表结构契约（`internal/protocol`）

### 2.1 统一签收裁决与动作原语（`handoff.go`）
```go
package protocol

import "time"

const (
	// DefaultStepRPCTimeout 为跨 Actor / 跨服务单跳调用的默认独立超时上限（严禁跨多跳累加）。
	DefaultStepRPCTimeout = 30 * time.Second
	// DefaultRelayWakeDelay 为“记账即挂断”后触发下一 Actor Turn 接力处理的持久化闹钟延迟。
	DefaultRelayWakeDelay = 10 * time.Millisecond
	// DefaultOutboxRetryPeriod 为下级待签收箱（Outbox）未获签收时的周期重发间隔。
	DefaultOutboxRetryPeriod = 5 * time.Second
)

// HandoffBoundary 标识全系统三类跨角色交接边界。
type HandoffBoundary string

const (
	BoundaryWorkerToActor HandoffBoundary = "WORKER_TO_ACTOR" // WorkerDaemon -> NodeActor / MergeActor
	BoundaryNodeToRun     HandoffBoundary = "NODE_TO_RUN"     // NodeActor -> RunActor
	BoundaryMergeToRun    HandoffBoundary = "MERGE_TO_RUN"    // MergeActor <-> RunActor (含 Rework 升版握手)
)

// AckVerdict 定义全系统唯一的下级交差签收裁决（“未获正式章或作废章，下级绝不下班”）。
type AckVerdict string

const (
	AckAccepted       AckVerdict = "ACK_ACCEPTED"         // 上级首次落盘受理：下级销账下班
	AckDuplicateNoOp  AckVerdict = "ACK_DUPLICATE_NO_OP"  // 同单号/版本重复到达：上级不改账不扣次数，补盖签收章放行下级下班
	AckStaleOrDeleted AckVerdict = "ACK_STALE_OR_DELETED" // 任务已删除或版本已过期：上级盖“作废免签章”，下级立即销账下班（防死循环）
	AckRetryableError AckVerdict = "ACK_RETRYABLE_ERROR"  // 网络超时/忙/暂不可达：下级保留待签收项并退避重试（绝不丢结果、绝不提前退租约）
)

// OutboxState 定义发送方待签收箱状态。
type OutboxState string

const (
	OutboxIdle       OutboxState = "IDLE"
	OutboxPendingAck OutboxState = "PENDING_ACK"
	OutboxSettled    OutboxState = "SETTLED"
)

// OutboxDirective 为查表返回的发送方标准动作指令。
type OutboxDirective struct {
	NextState          OutboxState
	ClearOutboxItem    bool // true 表示可安全删除待交差记录
	ReleaseWorkerLease bool // 仅 BoundaryWorkerToActor 使用：true 时方可释放工位槽位
	EnsureRetryTimer   bool // true 表示必须保持/注册重发定时器或继续退避循环
	UnregisterTimer    bool // 当队列清空且 NextState == OutboxIdle 时注销持久化闹钟休眠
}
```

### 2.2 合并候选在总调度侧的全生命周期状态表（`handoff.go` & `table.go`）
针对本次故障重灾区 `RunActor` ↔ `MergeActor`（含冲突打回 `NodeActor` 升版握手），显式定义绑定 `SourceEpoch` 的单向受控状态机：

```go
// MergeTrackState 表示单个候选分支在某个 (MergeEpoch, SourceEpoch) 下的唯一受控状态。
type MergeTrackState string

const (
	MergeTrackUntracked       MergeTrackState = "UNTRACKED"        // 当前 SourceEpoch 尚未发起入队
	MergeTrackEnqueuing       MergeTrackState = "ENQUEUING"        // 正在向 MergeActor 发起入队（尚未确认收单）
	MergeTrackEnqueued        MergeTrackState = "ENQUEUED"         // MergeActor 已收单（PENDING / IN_FLIGHT），等待结果
	MergeTrackReworkAdvancing MergeTrackState = "REWORK_ADVANCING" // 已确认冲突打回（已精确扣减 1 次 ReworkCounts），等待源节点确认升至 SourceEpoch+1
	MergeTrackMerged          MergeTrackState = "MERGED"           // 当前 SourceEpoch 已确认合入目标分支
	MergeTrackFailed          MergeTrackState = "FAILED"           // 当前候选遇到非冲突硬故障，驱动流水线停机
)

// MergeEvent 枚举驱动合并跟踪状态迁移的全部输入事件（无论来自入队响应、工头快报还是对账查询，统一走同一入口）。
type MergeEvent string

const (
	MergeEvBeginEnqueue          MergeEvent = "BEGIN_ENQUEUE"
	MergeEvEnqueueRPCFailed      MergeEvent = "ENQUEUE_RPC_FAILED"       // 如 context canceled / 网络超时
	MergeEvTicketActive          MergeEvent = "TICKET_ACTIVE"            // 工头返回 PENDING / IN_FLIGHT
	MergeEvTicketCompleted       MergeEvent = "TICKET_COMPLETED"         // 工头返回或通知 COMPLETED
	MergeEvTicketReworkRequired  MergeEvent = "TICKET_REWORK_REQUIRED"   // 工头返回或通知 REWORK_REQUIRED
	MergeEvTicketFailed          MergeEvent = "TICKET_FAILED"            // 工头返回或通知硬故障 FAILED
	MergeEvTicketCancelled       MergeEvent = "TICKET_CANCELLED"         // 人工暂停 CancelByRun 导致的 CANCELLED
	MergeEvSourceEpochAdvanced   MergeEvent = "SOURCE_EPOCH_ADVANCED"    // NodeActor.AdvanceForRework 确认已升至 TargetSourceEpoch
)

// MergeTransition 给出查表后的精确状态迁移与副作用许可（由协议表唯一授权）。
type MergeTransition struct {
	NextState              MergeTrackState
	Verdict                AckVerdict
	IncrementReworkCount   bool // 仅首次进入 REWORK_ADVANCING 为 true，其余一律 false（根治双扣！）
	ClearNodeErrorMessage  bool // 推进成功时强制擦除残留的 RPC 报错（如 context canceled）
	RequestSourceAdvance   bool // 需要呼叫 NodeActor.AdvanceForRework(ExpectedEpoch = SourceEpoch + 1)
	AllowSourceDispatch    bool // 仅在 SOURCE_EPOCH_ADVANCED 后回到下一轮时允许派发新版本源节点
	AdvanceTargetTipSHA    bool // 允许使用权威尖端 SHA 单调前推目标分支版本
	FailMergeNodeAndRun    bool // 硬故障停机
	WakeReconcileImmediate bool // 立即触发收敛检查（如第 4 个切片直接由 ENQUEUING/UNTRACKED 跳至 MERGED 时当场结算 SUCCEEDED）
}
```

### 2.3 关键转换规则（必须在 `table.go` 显式编码，零隐式分支）
1. **发送方 Outbox 表（三层共用 `LookupOutboxTransition(boundary, curState, verdict)`）**：
   - `(PENDING_ACK, ACK_ACCEPTED)` → `SETTLED`（销账、若为 Worker 则退租约、队列空则关闹钟休眠）；
   - `(PENDING_ACK, ACK_DUPLICATE_NO_OP)` → `SETTLED`（同上）；
   - `(PENDING_ACK, ACK_STALE_OR_DELETED)` → `SETTLED`（同上，防催命鬼死循环）；
   - `(PENDING_ACK, ACK_RETRYABLE_ERROR)` → `PENDING_ACK`（`ClearOutboxItem: false, ReleaseWorkerLease: false, EnsureRetryTimer: true`，严禁丢弃或提前退租约）。
2. **合并跟踪表（`LookupMergeTransition(curState, event, sameEpoch)`）**：
   - 当 `event` 的 `(MergeEpoch, SourceEpoch)` 小于当前记录：一律返回 `Verdict: AckStaleOrDeleted`、状态不变、零副作用；
   - `(UNTRACKED | ENQUEUING, TICKET_COMPLETED)`（**本次线上事故重试入队命中已完成历史单的路径！**）→ 直接跳转 `MERGED`，`ClearNodeErrorMessage: true`，`AdvanceTargetTipSHA: true`，`WakeReconcileImmediate: true`，`Verdict: AckAccepted`！（绝不允许再误写成 `ENQUEUED`）；
   - `(ENQUEUING, ENQUEUE_RPC_FAILED)` → 回退 `UNTRACKED`（等待下一轮巡检重试）；若此时状态已被并发到达的工头报喜推进为 `MERGED` / `REWORK_ADVANCING` / `FAILED`，迟到的 `ENQUEUE_RPC_FAILED` 或 `TICKET_ACTIVE` 查表命中 **终态保护规则**，状态保持不变、零覆盖！
   - `(ENQUEUING | ENQUEUED | UNTRACKED, TICKET_REWORK_REQUIRED)` → `REWORK_ADVANCING`，`IncrementReworkCount: true`，`RequestSourceAdvance: true`，`ClearNodeErrorMessage: true`；
   - `(REWORK_ADVANCING, TICKET_REWORK_REQUIRED)`（重复通知或对账重入）→ 保持 `REWORK_ADVANCING`，`Verdict: AckDuplicateNoOp`，**`IncrementReworkCount: false`**（铁律防双扣！），`RequestSourceAdvance: true`；
   - `(REWORK_ADVANCING, SOURCE_EPOCH_ADVANCED)` → 重置为新 `SourceEpoch+1` 下的 `UNTRACKED` 且 `AllowSourceDispatch: true`；
   - `(MERGED, TICKET_COMPLETED)` → 保持 `MERGED`，`Verdict: AckDuplicateNoOp`，零副作用；
   - `(任意非终态, TICKET_FAILED)` → `FAILED`，`FailMergeNodeAndRun: true`，`Verdict: AckAccepted`；`(FAILED, TICKET_FAILED)` → `AckDuplicateNoOp`；
   - `(ENQUEUING | ENQUEUED, TICKET_CANCELLED)` → 回退 `UNTRACKED`（供 `ResumeRun` 重新入队）。
3. **单步独立超时原语（`step_ctx.go`）**：
   - `NewStepContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc)`：基于 `context.Background()`（与上游调用方剩余倒计时彻底解耦；仅在显式进程级停机信号时取消）创建独立 `timeout`（默认 `30s`）秒表；
   - `NextBackoff(attempt int, initial, max time.Duration) time.Duration`：确定性指数退避计算（`500ms -> 1s -> 2s -> 4s -> 5s` 封顶），供 `WorkerDaemon` 重试交差使用。

### 2.4 静态完整性校验器（`validate.go`）
提供 `ValidateAllTables() error`，执行以下自动化图论与不变量检查：
1. **全覆盖性**：所有 `(OutboxState, AckVerdict)` 组合及合法 `(MergeTrackState, MergeEvent)` 组合均有明确定义，无未定义空洞；
2. **不丢球不变量**：在 `ACK_RETRYABLE_ERROR` 下，任何边界的 `ClearOutboxItem` 和 `ReleaseWorkerLease` 必须为 `false` 且 `EnsureRetryTimer` 为 `true`；
3. **作废必退场不变量**：在 `ACK_STALE_OR_DELETED` 与 `ACK_DUPLICATE_NO_OP` 下，`ClearOutboxItem` 必须为 `true`，确保任何下级都能收敛休眠；
4. **单次扣减不变量**：在同一 `SourceEpoch` 的任意可达路径上（含任意次数重复投递 `TICKET_REWORK_REQUIRED`），`IncrementReworkCount == true` 至多触发 **1 次**；
5. **乱序免疫不变量**：一旦进入 `MERGED`、`REWORK_ADVANCING` 或 `FAILED`，迟到的 `ENQUEUE_RPC_FAILED` 或 `TICKET_ACTIVE` 绝不能将状态倒退回 `UNTRACKED` 或 `ENQUEUED`。

---

## 3. 强制 Red → Green TDD 测试清单（`internal/protocol/handoff_test.go`）

1. **`TestValidateAllTables`**：调用 `ValidateAllTables()` 断言零错误；并构造故意破坏表项的副本（例如让 `ACK_RETRYABLE_ERROR` 提前清 Outbox、或让重复 `TICKET_REWORK_REQUIRED` 再次扣次数），断言 `ValidateAllTables()` 精确报错拦截。
2. **`TestMergeProtocol_ReplayProductionContextCanceledScenario`**：完整重放本次线上事故序列：`BEGIN_ENQUEUE` → `ENQUEUE_RPC_FAILED (context canceled)` → 后台工头已完成，重试入队收到去重 `TICKET_COMPLETED` → 断言直接进入 `MERGED`、`ClearNodeErrorMessage == true`、`WakeReconcileImmediate == true`。
3. **`TestMergeProtocol_LateEnqueueResponseNeverOverwritesReworkOrMerged`**：验证在 `ENQUEUING` 期间工头快报先一步将状态推入 `REWORK_ADVANCING` 或 `MERGED` 后，慢半拍返回的 `TICKET_ACTIVE` 或 `ENQUEUE_RPC_FAILED` 均被安全忽略（不倒退回 `ENQUEUED` 或 `UNTRACKED`）。
4. **`TestMergeProtocol_DuplicateReworkIncrementsCounterExactlyOnce`**：连续喂入 5 次同版本 `TICKET_REWORK_REQUIRED`，断言第 1 次 `IncrementReworkCount == true && Verdict == AckAccepted`，第 2～5 次均为 `IncrementReworkCount == false && Verdict == AckDuplicateNoOp`。
5. **`TestStepContext_DecoupledFromCallerDeadline`**：传入一个 1ms 后即取消的上游 `ctx`，验证 `NewStepContext` 产出的 `stepCtx` 不受其连带取消，且自身在指定单步时长到期后准时取消。

---

## 4. 验收门禁
- `gofmt -l .` 输出为空
- `go vet ./...` 零告警
- `go test ./... -count=1` 全绿
