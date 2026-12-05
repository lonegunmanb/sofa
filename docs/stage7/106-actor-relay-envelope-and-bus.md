# 分片 106：Actor 异步消息中继信封契约与 `RelayBus` 总线底座

## 1. 目标与边界

本分片构建 Stage 7 控制面 Actor 异步消息解耦的**零侵入通信底座**（不改动任何现有 Actor 业务逻辑）：

1. 在 `internal/protocol` 中扩展：
   - 第四个交接边界常量 `BoundaryRegistryToOwner HandoffBoundary = "REGISTRY_TO_OWNER"`（供 `ProcessRegistryActor -> NodeActor / MergeActor` 失联驱逐 Outbox 使用），并在 `allHandoffBoundaries` 与 `buildOutboxTable()` 中补齐其 12 条确定性状态转移项，确保 `ValidateAllTables()` 100% 通过；
   - 短回合跨 Actor 受理/消账超时常量 `DefaultFastActorRPCTimeout = 5 * time.Second` 与发布超时常量 `DefaultRelayPublishTimeout = 2 * time.Second`；
   - Dapr PubSub 内部异步消息主题常量 `TopicActorBus = "sofa.actor.bus"` 与 `TopicActorWake = "sofa.actor.wake"`；
   - 标准跨 Actor 异步发件箱信封 `OutboxEnvelope`、消账请求响应 `AckOutboxReq` / `AckOutboxResp` 与轻量唤醒信封 `WakeEnvelope`。
2. 新建包 `internal/actor/relay`：
   - 定义供各 Actor 注入的轻量发布接口 `Publisher`（`PublishOutbox`、`PublishWake`）；
   - 实现同时兼容 **Dapr PubSub 生产传输**（`PublishEvent` + `common.TopicEventHandler` 订阅消费）与 **纯内存回环测试传输（`InMemoryBus` + 非重入 Turn-Lock 模拟装饰器 `NewTurnLockedInvoker`）** 的无锁异步中继器 `RelayBus`：在**不持有任何发送方 Actor Turn Lock** 的前提下，向目标 Actor 投递载荷、解析 `protocol.AckVerdict`（含确定性毒丸错误识别），并在结算判定（`ClearOutboxItem == true`）时回调发送方 Actor 的 `AckOutbox` 方法完成消账。

**前置依赖**：无（独立底座，不依赖任何其他 Stage 7 切片）。

---

## 2. 涉及包与文件清单（严格限定 5 个文件）

- `internal/protocol/handoff.go`（扩展常量与信封类型）
- `internal/protocol/table.go`（补齐 `BoundaryRegistryToOwner` 的 12 条转移规则）
- `internal/protocol/handoff_test.go`（补充 `BoundaryRegistryToOwner` 与信封序列化校验单测）
- `internal/actor/relay/bus.go`（新增：`Publisher`、`ActorInvoker`、`RelayBus`、`InMemoryBus`、`NewTurnLockedInvoker`）
- `internal/actor/relay/bus_test.go`（新增：正常消账、毒丸拒绝消账、瞬时失败保留、唤醒单飞合并与根 `ctx` 防取消传染、模拟 Turn-Lock 防重入单测）

> **严禁越界修改**：本分片严禁修改 `internal/actor/{merge,node,registry,run,config}`、`internal/server` 或 `internal/cli` 中的任何文件！

---

## 3. 保姆级实现细则与防坑约束

### 3.1 `internal/protocol/handoff.go` 与 `table.go` 精确定义

1. 在 `internal/protocol/handoff.go` 新增常量与结构体（`protocol` 包必须保持**零外部运行库依赖**，仅允许标准库 `encoding/json`、`time`）：

```go
const (
	// DefaultFastActorRPCTimeout bounds a fast non-blocking Actor intake, reducer, or AckOutbox turn.
	DefaultFastActorRPCTimeout = 5 * time.Second
	// DefaultRelayPublishTimeout bounds best-effort Dapr PubSub publish inside an Actor turn.
	DefaultRelayPublishTimeout = 2 * time.Second

	TopicActorBus  = "sofa.actor.bus"
	TopicActorWake = "sofa.actor.wake"
)

const (
	// 追加在 BoundaryMergeToRun 之后：
	BoundaryRegistryToOwner HandoffBoundary = "REGISTRY_TO_OWNER"
)

// OutboxEnvelope carries a self-contained, idempotent event from SenderActor's durable outbox
// to TargetActor via TopicActorBus without holding SenderActor's Dapr turn lock.
type OutboxEnvelope struct {
	MessageID       string          `json:"message_id"`
	Boundary        HandoffBoundary `json:"boundary"`
	SenderActorType string          `json:"sender_actor_type"`
	SenderActorID   string          `json:"sender_actor_id"`
	TargetActorType string          `json:"target_actor_type"`
	TargetActorID   string          `json:"target_actor_id"`
	TargetMethod    string          `json:"target_method"`
	Payload         json.RawMessage `json:"payload"`
	CreatedAt       time.Time       `json:"created_at"`
}

// AckOutboxReq settles a delivered OutboxEnvelope on the sender actor.
type AckOutboxReq struct {
	MessageID string     `json:"message_id"`
	Verdict   AckVerdict `json:"verdict"`
}

// AckOutboxResp reports whether the sender cleared the item and whether its outbox is now empty.
type AckOutboxResp struct {
	Cleared bool `json:"cleared"`
	Empty   bool `json:"empty"`
}

// WakeEnvelope triggers an asynchronous execution turn (e.g., Reconcile or TryDispatch) on TargetActor
// via TopicActorWake after the caller has already released its own turn lock.
type WakeEnvelope struct {
	TargetActorType string `json:"target_actor_type"`
	TargetActorID   string `json:"target_actor_id"`
	TargetMethod    string `json:"target_method"`
	Reason          string `json:"reason,omitempty"`
}
```

2. **防坑红线（`table.go` 完备性校验器）**：
   - `internal/protocol/validate.go` 中的 `validateOutboxTables` 会遍历 `allHandoffBoundaries × allOutboxStates × allAckVerdicts` 共 `4 × 3 × 4 = 48` 个组合，且强制要求非 `BoundaryWorkerToActor` 的 `ReleaseWorkerLease` 必须为 **`false`**！
   - 因此在 `table.go` 中：
     1. 将 `BoundaryRegistryToOwner` 加入 `allHandoffBoundaries` 数组；
     2. 在 `buildOutboxTable()` 中严格仿照 `BoundaryMergeToRun` 补齐 `BoundaryRegistryToOwner` 在 `OutboxIdle`、`OutboxPendingAck`、`OutboxSettled` 下的全部 12 行（`AckAccepted`/`AckDuplicateNoOp`/`AckStaleOrDeleted` 均调用 `outboxSettled(false)`，`AckRetryableError` 调用 `outboxRetry(...)`）。

### 3.2 `internal/actor/relay/bus.go` 精确接口与行为契约

```go
package relay

import (
	"context"
	"encoding/json"

	"github.com/lonegunmanb/sofa/internal/protocol"
)

// Publisher is injected into NodeActor, MergeActor, ProcessRegistryActor, RunActor, and OperatorActor.
// Implementations MUST bound latency to DefaultRelayPublishTimeout and NEVER block callers on target execution.
type Publisher interface {
	PublishOutbox(ctx context.Context, env protocol.OutboxEnvelope) error
	PublishWake(ctx context.Context, wake protocol.WakeEnvelope) error
}

// ActorInvoker abstracts Dapr InvokeActor (and unit-test in-memory actor routing).
type ActorInvoker interface {
	InvokeActor(ctx context.Context, actorType, actorID, method string, payload []byte) ([]byte, error)
}

// VerdictClassifier translates raw target actor response bytes + invoke error into protocol.AckVerdict.
type VerdictClassifier func(boundary protocol.HandoffBoundary, rawResp []byte, invokeErr error) protocol.AckVerdict
```

1. **统一回执分类器 `DefaultClassifyVerdict`（覆盖全类型回执与毒丸防死循环）**：
   - 若 `invokeErr != nil`：一律返回 `protocol.AckRetryableError`；
   - 解析 `rawResp` JSON 为通用探测结构（涵盖 `OnNodeEventResp`、`OnMergeCandidateResultResp`、`RegisterManagedBranchResp`、`OnWorkerDeadResp`）：
     ```go
     type genericAckProbe struct {
         Accepted     *bool  `json:"accepted"`
         OK           *bool  `json:"ok"`
         Handled      *bool  `json:"handled"`
         Duplicate    bool   `json:"duplicate"`
         StaleEpoch   bool   `json:"stale_epoch"`
         IgnoredStale bool   `json:"ignored_stale"`
         RunStatus    string `json:"run_status"`
         ErrorCode    string `json:"error_code"`
     }
     ```
   - 判定优先级：
     1. **过期/已删或确定性不可恢复拒绝（毒丸防死循环！）**：若满足以下任一条件，返回 **`protocol.AckStaleOrDeleted`**（直接触发 `ClearOutboxItem: true` 消账，绝不每 5s 无限死循环重发毒丸消息！）：
        - `StaleEpoch || IgnoredStale || RunStatus == "DELETED"`
        - `ErrorCode` 属于确定性终局错误集合：`{"NOT_FOUND", "STALE_EPOCH", "INVALID_INPUT", "INVALID_DECISION", "PROTECTED_SOURCE_BRANCH", "BRANCH_OWNERSHIP_CONFLICT", "INVALID_BASE_SHA"}`
     2. **幂等重复**：若 `Duplicate` → 返回 `protocol.AckDuplicateNoOp`；
     3. **正常受理**：
        - 若 `Accepted != nil && *Accepted` → 返回 `protocol.AckAccepted`；
        - 若 `OK != nil && *OK`（例如 `RegisterManagedBranchResp{OK: true}`）→ 返回 `protocol.AckAccepted`；
        - 若 `Boundary == protocol.BoundaryRegistryToOwner && Handled != nil`（`OnWorkerDeadResp` 无论 `Handled: true` 还是节点已不在运行态返回 `Handled: false`，均代表宿主已知晓，无需再发！）→ 返回 `protocol.AckAccepted`；
     4. 其余情况（如未明示的瞬时拒绝或空载荷）→ 返回 `protocol.AckRetryableError`。

2. **`RelayBus.HandleOutboxEvent(ctx, env)` 投递与消账闭环**：
   - 校验 `env.MessageID != ""`、`TargetActorType != ""`、`TargetActorID != ""`、`TargetMethod != ""`（空字段非法消息直接忽略返回 `false, nil`）；
   - 使用 `stepCtx, cancel := protocol.NewStepContext(context.WithoutCancel(ctx), protocol.DefaultFastActorRPCTimeout)`（**`5s`**，因为所有目标接收方法均为纯内存状态归约！）调用 `invoker.InvokeActor(...)`；
   - 计算 `verdict := classifier(env.Boundary, rawResp, err)`，查表 `directive := protocol.LookupOutboxTransition(env.Boundary, protocol.OutboxPendingAck, verdict)`；
   - **当且仅当 `directive.ClearOutboxItem == true` 且 `env.SenderActorType != "" && env.SenderActorID != ""` 时**：
     - 序列化 `protocol.AckOutboxReq{MessageID: env.MessageID, Verdict: verdict}`，使用独立的 `5s` 超时调用 `invoker.InvokeActor(ackCtx, env.SenderActorType, env.SenderActorID, "AckOutbox", ackBytes)`；
   - 始终对 Dapr PubSub 返回 `(false, nil)`（由发送方 Actor 的 5s Outbox Reminder 掌控确定性重试节奏，禁止 `pubsub.in-memory` 毫秒级忙等重投）。

3. **`RelayBus.HandleWakeEvent(ctx, wake)` 的 `30s` 超时与防取消传染红线（关键防坑点！）**：
   - **超时为什么必须是 `DefaultStepRPCTimeout`（`30s`）而非 `5s`？**
     因为 `TopicActorWake` 唤醒的是 `RunActor.Reconcile`（冷启动可能下载解压 `.sofaplan`、批量 `SeedReusedNode`）和 `NodeActor/MergeActor.TryDispatch`（需跨网调 `WorkerDaemon` 拉起容器），正常执行可能超过 `5s`！
   - **单飞合并（In-Flight Coalescing）与根 `ctx` 隔离**：
     - `RelayBus` 构造时保存自身生命周期 `baseCtx`（由 `RelayBus.Shutdown()` 取消）；
     - 按 `key = wake.TargetActorType + "\x00" + wake.TargetActorID + "\x00" + wake.TargetMethod` 维护状态 `{running bool, rerun bool, reason string}`：
       - 若 `running == true`：仅置 `rerun = true` 并立即返回（零阻塞！）；
       - 若 `running == false`：置 `running = true`，在循环中每次使用 **`callCtx, cancel := context.WithTimeout(b.baseCtx, protocol.DefaultStepRPCTimeout)`**（**严禁直接透传首次 HTTP 请求的入参 `ctx`**，否则首次请求返回或断开会连坐取消尾部合并补跑！）调用 `invoker.InvokeActor(callCtx, wake.TargetActorType, wake.TargetActorID, wake.TargetMethod, body)`；若期间 `rerun == true` 且 `b.baseCtx.Err() == nil`，清零 `rerun` 再补跑 **1 次**，否则置 `running = false` 退出。

4. **`InMemoryBus` 并发消费池与测试专用 `NewTurnLockedInvoker`**：
   - **`InMemoryBus`**：内部使用缓冲 channel + **并发工作池**（如容量 `16` 个 worker 协程，而非单协程串行消费！防止单个测试桩 `sleep 300ms` 卡住总线上其他 Actor 的消息），提供 `WaitIdle(ctx)` 与 `Close()`；
   - **`NewTurnLockedInvoker(inner ActorInvoker) ActorInvoker`**：
     - 为每个 `actorKey = actorType + "\x00" + actorID` 维护一把非重入锁（如容量为 `1` 的 `chan struct{}` 信号量）：`select { case sem <- struct{}{}: defer func(){ <-sem }(); return inner.InvokeActor(...) case <-ctx.Done(): return nil, ctx.Err() }`；
     - 这样后续 `107`–`111` 的 Tier-1 单元测试只要套上 `NewTurnLockedInvoker`，无需启动 `daprd` 就能 **100% 精确复现 Dapr 单线程非重入 Turn-Lock 语义**，任何残存的 `A -> B -> A` 同步环路都会在单测里当场超时暴露！

---

## 4. 必测 TDD Red → Green 用例清单

1. **`internal/protocol/handoff_test.go`**：
   - `TestValidateAllTables_IncludesRegistryToOwner`：断言 `ValidateAllTables()` 返回 `nil`，且 `BoundaryRegistryToOwner` 结算指令 `ReleaseWorkerLease == false`。
2. **`internal/actor/relay/bus_test.go`**：
   - `TestRelayBus_DeliversOutboxOutsideSenderLockAndCallsAckOutbox`：配合 `NewTurnLockedInvoker`，验证发送方 `PublishOutbox` 返回释放自身 Turn 锁后，目标哪怕反查发送方只读方法也不会死锁，且投递成功后自动调用 `AckOutbox`。
   - `TestRelayBus_PoisonPillDeterministicErrorClearsOutbox`：目标返回 `{"accepted":false,"error_code":"INVALID_DECISION"}` 或 `{"ok":false,"error_code":"PROTECTED_SOURCE_BRANCH"}` 时，断言被归类为 `AckStaleOrDeleted` 并调用 `AckOutbox` 清理毒丸。
   - `TestRelayBus_TransientTargetErrorSkipsAckOutboxWithoutLooping`：目标返回网络错误时，断言不调 `AckOutbox` 且返回 `(false, nil)`。
   - `TestRelayBus_WakeCoalescingUsesBusBaseContextNotCancelledCallerCtx`：并发发起两次同一目标的 `HandleWakeEvent`（其中第一次传入的 caller `ctx` 在 `5ms` 后被主动 `cancel()`），断言第一次执行与第二次尾部合并补跑均使用 `RelayBus` 根上下文完整跑完，不被已取消的 caller `ctx` 中断，且 20 次并发唤醒总执行次数 `<= 2`。
   - `TestInMemoryBus_SlowTargetDoesNotHeadOfLineBlockOtherActors`：Actor A 的 `TryDispatch` 阻塞 `200ms` 期间，向 Actor B 发送 `OutboxEnvelope`，断言 Actor B 在 `< 20ms` 内完成投递与消账。
