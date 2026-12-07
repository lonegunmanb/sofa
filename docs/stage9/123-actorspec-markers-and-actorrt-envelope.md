# 分片 123：`internal/actorspec` 标记库与 `internal/actorrt` 同框原子运行时底座

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [model-driven-actor-codegen-design.md](./model-driven-actor-codegen-design.md) §3.1、§4。
> **前置依赖**：无（可紧接 `122` 独立开发，不修改任何现有业务 Actor）。

---

## 1. 目标与严格边界

本分片交付两套核心基础设施包：
1. **`internal/actorspec`**：仅供未来 `contracts/actors/*_spec.go` 导入的零依赖编译期 AST 标记包（含 `Domain`、`Effects`、`Ctx`、`Eval`、`Set*`、`Seq*`、`Map*`、`Implies`、`OutboxEmpty`）。
2. **`internal/actorrt`**：供未来生成的 `*_actor.gen.go` 生产代码调用的 Dapr 受控运行时底座，实现 **`Control + Domain + Outbox` 单键单次 `Save` 原子提交**、`Domain` 深拷贝防脏内存隔离、直接对接现有 `protocol.OutboxEnvelope` + `relay.Publisher`（含 `AckOutbox` 队首结算与无 `RelayPublisher` 时的测试同步回环）、免 `daprd` 内存测试桩 `MemHarness` 以及 `-tags with_tla` 状态跃迁轨迹输出器。

- **本分片严禁触碰的文件**：严禁修改 `internal/actor/*`、`internal/protocol/*` 或 `internal/server/*` 的任何现有文件；直接复用已有的 `github.com/lonegunmanb/sofa/internal/protocol` 与 `github.com/lonegunmanb/sofa/internal/actor/relay`。

---

## 2. 精确文件清单

| 操作 | 相对路径 | 包名 | 职责说明 |
| :---: | :--- | :--- | :--- |
| Create | `internal/actorspec/markers.go` | `actorspec` | 完整实现 [model-driven-actor-codegen-design.md](./model-driven-actor-codegen-design.md) §3.1 定义的全部标记类型与函数 |
| Create | `internal/actorrt/envelope.go` | `actorrt` | `KeyActorEnvelope`、`PersistedEnvelope[TCtrl, TDom]`、`ReminderEnvelope`、错误哨兵、`CloneDomain` 与 `Set*`/`Seq*`/`Map*` 纯函数 |
| Create | `internal/actorrt/runtime.go` | `actorrt` | `Runtime[TCtrl, TDom]`：封装 `LoadEnvelope`、`SaveAtomic`、`ScheduleReminder`、`CancelReminder`、`DeliverHeadOutbox`、`PublishWake` 与 `AckOutbox` |
| Create | `internal/actorrt/mem_harness.go` | `actorrt` | 免 `daprd` 内存测试底座 `MemStateManager` 与 `MemHarness`（支持 `SimulateDeactivate`、乱序消息队列与手动触发 Reminder） |
| Create | `internal/actorrt/trace_nop.go` | `actorrt` | `//go:build !with_tla` 零开销空函数 `EmitTransitionTrace` |
| Create | `internal/actorrt/trace_tla.go` | `actorrt` | `//go:build with_tla` 向配置的 `io.Writer` / `SOFA_TLA_TRACE_FILE` 追加 NDJSON 状态跃迁记录 |
| Create | `internal/actorrt/runtime_test.go` | `actorrt_test` | 单测原子保存失败回滚、`CloneDomain` 防脏隔离、钝化重建、`AckOutbox` 队首推进与过期世代 Reminder 丢弃 |
| Create | `internal/actorrt/trace_tla_test.go` | `actorrt_test` | `//go:build with_tla` 单测验证 NDJSON 跃迁轨迹格式 |

---

## 3. 保姆级实现细则

### 3.1 `internal/actorrt/envelope.go` 精确定义

1. **常量与错误哨兵**：
   ```go
   const (
       KeyActorEnvelope       = "sofa:actor:envelope"
       DefaultAckReminderName = "actorrt-outbox-ack-retry"
   )

   var (
       ErrGuardRejected           = errors.New("actorrt: precondition guard rejected")
       ErrBranchContractViolation = errors.New("actorrt: domain outcome violated BranchRequire contract")
       ErrUndeclaredOutcome       = errors.New("actorrt: undeclared domain outcome enum value")
       ErrStaleReminderIgnored    = errors.New("actorrt: stale reminder ignored")
   )
   ```
2. **信封结构体**：
   ```go
   type PersistedEnvelope[TCtrl any, TDom any] struct {
       Control TCtrl                     `json:"control"`
       Domain  TDom                      `json:"domain"`
       Outbox  []protocol.OutboxEnvelope `json:"outbox,omitempty"`
   }

   type ReminderEnvelope struct {
       Name     string            `json:"name"`
       BoundI64 map[string]int64  `json:"bound_i64,omitempty"`
       BoundU64 map[string]uint64 `json:"bound_u64,omitempty"`
       BoundStr map[string]string `json:"bound_str,omitempty"`
   }
   ```
3. **`CloneDomain[TDom any](dom TDom) (TDom, error)` 深拷贝隔离**：
   - 定义泛型接口 `type Cloner[T any] interface { Clone() T }`；
   - 在 `CloneDomain` 中：先做类型断言 `if c, ok := any(dom).(Cloner[TDom]); ok { return c.Clone(), nil }`；
   - 否则执行 `raw, err := json.Marshal(dom)` + `var cp TDom; err = json.Unmarshal(raw, &cp)` 返回深拷贝副本。
4. **确定性容器操作函数（供 `.gen.go` 直接调用，零副作用，一律返回新切片/新 Map）**：
   - `SetHas[T cmp.Ordered](set []T, item T) bool`
   - `SetInsert[T cmp.Ordered](set []T, item T) []T`：复制切片，若不存在则插入并调用 `slices.Sort` 排序返回（保证 JSON 序列化顺序 100% 确定性！）。
   - `SetRemove[T comparable](set []T, item T) []T`：复制切片并移除所有等于 `item` 的元素。
   - `SeqHead[T any](seq []T) T`（空切片返回零值）、`SeqTail[T any](seq []T) []T`（空切片返回 `nil`，否则返回 `slices.Clone(seq[1:])`）、`SeqAppend[T any](seq []T, item T) []T`、`SeqPrepend[T any](item T, seq []T) []T`、`SeqRemove[T comparable](seq []T, item T) []T`、`SeqHas[T comparable](seq []T, item T) bool`。
   - `MapGet[K comparable, V any](m map[K]V, k K) V`、`MapSet[K comparable, V any](m map[K]V, k K, v V) map[K]V`（先 `maps.Clone(m)`，若为 `nil` 则 `make(map[K]V, 1)`，再赋值返回新 Map，绝不原地修改旧 Map！）。

### 3.2 `internal/actorrt/runtime.go` 精确行为

定义 `ReminderScheduler` 接口（与现有 `merge`/`registry` 的 Dapr Reminder 注册解耦）：
```go
type ReminderScheduler interface {
    RegisterReminder(ctx context.Context, actorType, actorID, name string, data []byte, dueTime, period time.Duration) error
    UnregisterReminder(ctx context.Context, actorType, actorID, name string) error
}

// FallbackHandler 供未注入 RelayPublisher 且无 Dapr ClientProvider 的内存单测同步回环投递 Outbox 与 Wake。
type FallbackHandler struct {
    DeliverOutbox func(ctx context.Context, env protocol.OutboxEnvelope) protocol.AckVerdict
    DeliverWake   func(ctx context.Context, wake protocol.WakeEnvelope)
}
```

`Runtime[TCtrl, TDom]` 核心方法步骤：
1. **`LoadEnvelope(ctx, sm, initCtrl, initDom) (PersistedEnvelope[TCtrl, TDom], error)`**：
   - 调用 `exist, err := sm.Contains(ctx, KeyActorEnvelope)`；
   - 若 `!exist`：返回 `{Control: initCtrl(), Domain: initDom()}`（零写盘）；
   - 若存在：调用 `sm.Get(ctx, KeyActorEnvelope, &env)` 返回。
2. **`SaveAtomic(ctx, sm, actorID string, prevCtrl, nextCtrl TCtrl, nextDom TDom, nextOutbox []protocol.OutboxEnvelope) error`**：
   - 构造 `nextEnv := PersistedEnvelope[TCtrl, TDom]{Control: nextCtrl, Domain: nextDom, Outbox: slices.Clone(nextOutbox)}`；
   - 调用 `if err := sm.Set(ctx, KeyActorEnvelope, nextEnv); err != nil { return err }`；
   - 调用 **唯一一次** `if err := sm.Save(ctx); err != nil { return err }`；
   - **仅当 `sm.Save` 返回 `nil` 后**，调用 `EmitTransitionTrace(r.actorType, actorID, ...)`。
3. **队首有序 Outbox 投递 `FlushHeadOutbox(ctx, sm, actorID string)` 与结算 `AckOutbox(ctx, sm, actorID string, req *protocol.AckOutboxReq) (*protocol.AckOutboxResp, error)`**：
   - **严格对齐 Stage 7 Track B 队首阻塞契约**：
     - 当 `len(env.Outbox) == 0`：注销 `AckReminderName` 并返回 `&protocol.AckOutboxResp{Empty: true}`；
     - 当 `RelayPublisher != nil`：注册 `AckReminderName`（周期 `protocol.DefaultOutboxRetryPeriod`），调用 `_ = r.relayPublisher.PublishOutbox(ctx, env.Outbox[0])`（仅发 `Outbox[0]` 队首！绝不循环全发！）；
     - 当 `RelayPublisher == nil && HasDaprClient`：仅注册 `AckReminderName`；
     - 当 `RelayPublisher == nil && !HasDaprClient && Fallback.DeliverOutbox != nil`（老单测同步回环模式）：循环取队首调用 `verdict := Fallback.DeliverOutbox(ctx, head)`，若 `verdict` 属于 `{AckAccepted, AckDuplicateNoOp, AckStaleOrDeleted}` 则通过 `AckOutbox` 弹出队首继续下一条，若为 `AckRetryableError` 则注册 `AckReminderName` 并停止循环！
   - **`AckOutbox` 结算规则**：加锁加载 `env`，若 `len(env.Outbox) > 0 && env.Outbox[0].MessageID == req.MessageID` 且 `req.Verdict` 为 `{AckAccepted, AckDuplicateNoOp, AckStaleOrDeleted}` 之一，则 `env.Outbox = env.Outbox[1:]` 并 `SaveAtomic`；若队列已空则注销 `AckReminderName` 返回 `{Cleared: true, Empty: true}`，若仍有剩余则在锁外立即 `FlushHeadOutbox` 投递新队首并返回 `{Cleared: true, Empty: false}`。

### 3.3 `internal/actorrt/mem_harness.go` 免 `daprd` 测试底座

实现符合 `actor.StateManagerContext` 接口的内存状态管理器 `MemStateManager`：
- **关键真实性模拟**：`Set` 仅写入 `staged map[string][]byte`（JSON 序列化字节），**只有调用 `Save` 时**才将 `staged` 原子合并进 `committed map[string][]byte`！若配置了 `FailNextSave(err)`，则 `Save` 返回错误且 `committed` 丝毫无损（精准测试事务回滚！）。
- `MemHarness[TActor]` 提供：
  - `SimulateDeactivate()`：丢弃当前内存中的 `TActor` 实例并用工厂函数重新 new 一个绑定同一 `MemStateManager` 的新实例（精准检验是否存在违反 `HP005` 的未持久化内存状态！）；
  - `PendingReminders()` / `FireReminder(ctx, name)`：捕获所有注册的 `ReminderEnvelope` 并支持乱序/重复触发（测试过期 `epoch` 闹钟自动丢弃）。

---

## 4. 下游 Agent 防踩坑清单

1. **严禁在 `Save` 前发消息或注册 Reminder**：所有 `ScheduleReminder`、`CancelReminder`、`PublishOutbox`、`PublishWake` 必须在 `SaveAtomic` 成功且**释放 Actor 互斥锁之后**执行，防止对方秒回 `AckOutbox` 时撞上本 Actor 自己的锁造成死锁！
2. **`MemStateManager.Get` 必须做 JSON 反序列化**：不要在 `MemStateManager` 里直接存 Go 指针引用，必须存 `[]byte` JSON，否则无法测出结构体漏写 `json` Tag 或共享底层切片引用的 Bug。

---

## 5. 必测 TDD 用例与验收门禁命令

1. `TestSaveAtomic_RollsBackStagedWritesOnSaveFailure`：模拟 `MemStateManager.FailNextSave`，验证 `LoadEnvelope` 读到的仍是旧 `Control`、`Domain` 与 `Outbox`。
2. `TestCloneDomain_IsolatesMutatedSliceAndMapOnError`：测试实现 `Clone()` 与未实现 `Clone()`（回退 JSON）两种 `Domain` 结构，在业务中途修改切片后报错放弃保存，验证内存与持久化状态零污染。
3. `TestSimulateDeactivate_PreservesEnvelopeAcrossInstanceRebuild`：执行跃迁 → `SimulateDeactivate()` 重建实例 → 验证 `Control`、`Domain`、`Outbox` 完整恢复。
4. `TestAckOutbox_HeadOfLineSettlementAndFallbackLoopback`：塞入 2 条 `OutboxEnvelope`，验证非队首 `MessageID` 的 `AckOutbox` 不误删、`AckRetryableError` 保留队首、`AckAccepted` 弹出队首并自动触发第 2 条投递。
5. `TestTraceTLA_EmitsNDJSONUnderBuildTag`（`//go:build with_tla`）：验证开启 `-tags with_tla` 时输出包含 `actor_type`、`actor_id`、`action`、`prev`、`next` 的合法单行 JSON。

```powershell
gofmt -w ./internal/actorspec ./internal/actorrt
go vet ./internal/actorspec/... ./internal/actorrt/...
go test -v ./internal/actorspec/... ./internal/actorrt/... -count=1
go test -v -tags with_tla ./internal/actorrt/... -count=1
go test ./... -count=1
```
