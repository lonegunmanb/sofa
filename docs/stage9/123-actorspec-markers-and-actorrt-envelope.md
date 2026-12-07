# 分片 123：`internal/actorspec` 标记库、`internal/actorrt` 原子运行时底座与 `daprhost` 冷键冲洗修复

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [model-driven-actor-codegen-design.md](./model-driven-actor-codegen-design.md) §3.1、§4。
> **前置依赖**：无（可紧接 `122` 独立开发，不修改任何现有业务 Actor）。

---

## 1. 目标与严格边界

本分片交付两套核心基础设施包，并顺带修复现存 `internal/daprhost` 的一处冷键 `Flush` 潜伏缺陷：
1. **`internal/actorspec`**：仅供未来 `contracts/actors/*.go` 导入的零依赖编译期 AST 标记包（含 `Domain`、`Effects`、`Ctx`、`Eval`、`PinID`、`Set*`、`Seq*`、`Map*`、`Implies`、`OutboxEmpty`）。
2. **`internal/actorrt`**：供生成的 `*_actor.gen.go` 生产代码调用的受控运行时底座，实现 **`Control + Domain + Outbox` 单键单次 `Save` 原子提交（失败强制 `sm.Flush(ctx)`）**、`Domain` 深拷贝隔离、兼容存量 `MergeActor`/`ProcessRegistryActor` 全部细节的可配置 `AckOutbox` + `TransformOutgoing` 动态载荷刷新钩子、免 `daprd` 内存测试桩 `MemHarness` 以及 `-tags with_tla` 状态跃迁轨迹输出器。
3. **`internal/daprhost/state_manager.go` 冷键 `Flush` 修复**：修复 `cachedStateManager.Flush` 在冷键首次 `Set`（`opAdd` 且 `rawBytes == nil`）后保存失败冲洗时残留空条目的问题。

- **本分片文件边界**：仅允许新建 `internal/actorspec/...`、`internal/actorrt/...`，以及修改 `internal/daprhost/state_manager.go` 与 `internal/daprhost/state_manager_test.go`；**严禁触碰 `internal/actor/*`、`internal/protocol/*` 或 `internal/server/*`**。

---

## 2. 精确文件清单

| 操作 | 相对路径 | 包名 | 职责说明 |
| :---: | :--- | :--- | :--- |
| Create | `internal/actorspec/markers.go` | `actorspec` | 严格按 [model-driven-actor-codegen-design.md](./model-driven-actor-codegen-design.md) §3.1 实现全部标记接口与泛型函数（含 `PinID`、`Set*` 统一 `cmp.Ordered`） |
| Create | `internal/actorrt/envelope.go` | `actorrt` | `KeyActorEnvelope`、`PersistedEnvelope[TCtrl, TDom]`、`ReminderEnvelope`、错误哨兵、`CloneDomain`、`SortedKeys` 与 `Set*`/`Seq*`/`Map*` 纯函数 |
| Create | `internal/actorrt/runtime.go` | `actorrt` | `Runtime[TCtrl, TDom]`：`LoadEnvelope`、`SaveAtomic`（失败必调 `sm.Flush`）、可配 `AckReminderName`、`TransformOutgoing`、`AckOutbox` 与同步回环 |
| Create | `internal/actorrt/mem_harness.go` | `actorrt` | 免 `daprd` 内存状态机 `MemStateManager`（严格复刻未 `Flush` 时读取 `staged` 的行为）与 `MemHarness` |
| Create | `internal/actorrt/trace_nop.go` | `actorrt` | `//go:build !with_tla` 零开销空函数 `EmitTransitionTrace` |
| Create | `internal/actorrt/trace_tla.go` | `actorrt` | `//go:build with_tla` NDJSON 状态跃迁轨迹输出器 |
| Create | `internal/actorrt/runtime_test.go` | `actorrt_test` | 单测 `SaveAtomic` 失败 `Flush` 防脏读、`CloneDomain`、`SimulateDeactivate`、`AckRetryableError` 重挂定时器、`TransformOutgoing` 动态刷载荷与过期 Reminder 丢弃 |
| Create | `internal/actorrt/trace_tla_test.go` | `actorrt_test` | `//go:build with_tla` 单测验证 NDJSON 跃迁轨迹格式 |
| Modify | `internal/daprhost/state_manager.go`、`state_manager_test.go` | `daprhost` | 修复 `cachedStateManager.Flush` 冷键 `opAdd` 清理逻辑并补回归单测 |

---

## 3. 保姆级实现细则

### 3.1 修复 `internal/daprhost/state_manager.go` 冷键 `Flush` 缺陷

打开 `internal/daprhost/state_manager.go` 的 `Flush` 方法（第 238–251 行），在 `if entry.kind == opRemove` 分支旁补齐 `opAdd` 冷键分支：
```go
func (s *cachedStateManager) Flush(_ context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for stateName, entry := range s.entries {
		if entry.kind == opRemove {
			delete(s.entries, stateName)
			s.absent[stateName] = struct{}{}
			continue
		}
		if entry.kind == opAdd && len(entry.rawBytes) == 0 {
			// 注意：仅从 s.entries 删除，绝对不要写入 s.absent[stateName]（因为此前可能直接调了 Set 而未执行过远端 fetchLocked）！
			delete(s.entries, stateName)
			continue
		}
		entry.kind = opNone
		entry.value = nil
	}
}
```

### 3.2 `internal/actorrt/envelope.go` 精确定义（保证与 `actorspec` 100% 签名咬合）

1. **常量与错误哨兵**：
   ```go
   const KeyActorEnvelope = "sofa:actor:envelope"

   var (
       ErrGuardRejected           = errors.New("actorrt: precondition guard rejected")
       ErrBranchContractViolation = errors.New("actorrt: domain outcome violated BranchRequire contract")
       ErrUndeclaredOutcome       = errors.New("actorrt: undeclared domain outcome enum value")
   )
   ```
2. **`CloneDomain[TDom any](dom TDom) (TDom, error)`**：若 `any(dom)` 实现 `interface{ Clone() TDom }` 则直接调用 `.Clone()`；否则走 `json.Marshal` + `json.Unmarshal` 深拷贝。
3. **确定性纯函数容器算子（全部返回新切片/新 Map，严禁原地篡改入参！）**：
   - `SortedKeys[K cmp.Ordered, V any](m map[K]V) []K`：提取所有 key，调 `slices.Sort(keys)` 返回（供生成代码确定性遍历 Map 使用！）。
   - `SetHas[T cmp.Ordered](set []T, item T) bool`、`SetLen[T cmp.Ordered](set []T) int`、`SetInsert[T cmp.Ordered](set []T, item T) []T`（去重插入并 `slices.Sort`）、`SetRemove[T cmp.Ordered](set []T, item T) []T`。
   - `SeqLen[T comparable](seq []T) int`、`SeqHas[T comparable](seq []T, item T) bool`、`SeqHead[T comparable](seq []T) T`、`SeqTail[T comparable](seq []T) []T`、`SeqAppend[T comparable](seq []T, item T) []T`、`SeqPrepend[T comparable](item T, seq []T) []T`、`SeqRemove[T comparable](seq []T, item T) []T`。
   - `MapGet[K cmp.Ordered, V any](m map[K]V, k K) V`、`MapSet[K cmp.Ordered, V any](m map[K]V, k K, v V) map[K]V`（`cp := maps.Clone(m)`；若 `cp == nil` 则 `cp = make(map[K]V, 1)`；`cp[k] = v`；返回 `cp`）。

### 3.3 `internal/actorrt/runtime.go` 精确行为（对齐 `merge_test.go` 与 `registry_test.go` 全部回归契约）

```go
type Config[TCtrl any, TDom any] struct {
    ActorType         string
    Boundary          protocol.HandoffBoundary
    // AckReminderName 为空字符串时（如 ProcessRegistryActor），不单独注册/注销独立 ack 定时器，改由业务周期 Reminder 顺带调 FlushHeadOutbox；
    // 非空时（如 MergeActor 设为 "merge-ack-retry"），严格管理该名称定时器的注册、重挂与注销！
    AckReminderName   string
    AckRetryPeriod    time.Duration
    ReminderScheduler ReminderScheduler
    RelayPublisher    relay.Publisher
    HasDaprClient     bool
    // TransformOutgoing 在每次投递队首 Outbox 前（含重试）基于当前最新 Control 与 Domain 动态刷新载荷（如 MergeActor 同世代刷新 LatestTargetSHA）。
    TransformOutgoing func(ctrl TCtrl, dom TDom, env protocol.OutboxEnvelope) protocol.OutboxEnvelope
    Fallback          FallbackHandler
}
```

核心方法硬性契约：
1. **`SaveAtomic` 失败必调 `sm.Flush(ctx)`（铁律！）**：
   ```go
   if err := sm.Set(ctx, KeyActorEnvelope, nextEnv); err != nil {
       sm.Flush(ctx)
       return err
   }
   if err := sm.Save(ctx); err != nil {
       sm.Flush(ctx)
       return err
   }
   ```
   仅当 `sm.Save(ctx)` 成功后才调用 `EmitTransitionTrace`。
2. **`FlushHeadOutbox(ctx, mu *sync.Mutex, sm, actorID, initCtrl, initDom)`**：
   - 持 `mu` 读取最新 `env`：
     - 若 `len(env.Outbox) == 0`：解 `mu`，若 `AckReminderName != ""` 则调 `UnregisterReminder(..., AckReminderName)`，返回；
     - 取出队首 `head := env.Outbox[0]`，若配置了 `TransformOutgoing != nil`，在锁内用当前最新 `env.Control` 与 `env.Domain` 调用 `head = TransformOutgoing(env.Control, env.Domain, head)`，随即解 `mu`；
   - 在锁外：
     - 若 `RelayPublisher != nil`：若 `AckReminderName != ""` 注册 `AckReminderName`，并调用 `_ = RelayPublisher.PublishOutbox(ctx, head)`（仅发队首！）；
     - 若 `RelayPublisher == nil && HasDaprClient`：若 `AckReminderName != ""` 注册 `AckReminderName`；
     - 若 `RelayPublisher == nil && !HasDaprClient && Fallback.DeliverOutbox != nil`：循环取当前队首（每次刷新 `TransformOutgoing`）调用 `Fallback.DeliverOutbox`，终态 Verdict 则移除该项继续下一条，`AckRetryableError` 则若 `AckReminderName != ""` 注册定时器并退出循环。
3. **`AckOutbox(ctx, mu *sync.Mutex, sm, actorID, initCtrl, initDom, req *protocol.AckOutboxReq)`**：
   - 使用 `directive := protocol.LookupOutboxTransition(cfg.Boundary, protocol.OutboxPendingAck, req.Verdict)`（直接复用 `internal/protocol` 现成状态表！）：
   - 若 `directive.ClearOutboxItem`：在 `mu` 保护下按 `MessageID == req.MessageID` 查找并移除匹配条目（保持其余 FIFO 顺序），若发生删除则 `SaveAtomic`；解锁后：
     - 若 `len(env.Outbox) == 0`：若 `AckReminderName != ""` 则调 `UnregisterReminder(..., AckReminderName)`，返回 `{Cleared: cleared, Empty: true}`；
     - 若 `len(env.Outbox) > 0`：若刚才删除了原队首则立即调用 `FlushHeadOutbox` 投递新队首，返回 `{Cleared: cleared, Empty: false}`；
   - 若 `!directive.ClearOutboxItem`（即 `req.Verdict == protocol.AckRetryableError`）：解锁后若 `len(env.Outbox) > 0 && AckReminderName != ""`，**必须调用 `RegisterReminder(..., AckReminderName, ...)` 重挂重试定时器**（严格对齐 `merge_test.go:2386`！），返回 `{Cleared: false, Empty: len(env.Outbox) == 0}`。

### 3.4 `MemStateManager` 真实缓存故障复刻

在 `internal/actorrt/mem_harness.go` 中，`MemStateManager` 必须维护 `committed map[string][]byte` 与 `staged map[string][]byte`：
- `Set` 写入 `staged`；
- **`Get` 与 `Contains` 优先读取 `staged`**（模拟 `daprhost.cachedStateManager` 的内存暂存行为）！
- `Save` 失败时**不自动清空 `staged`**——只有显式调用 `Flush` 才会清空 `staged`！这样一旦 `SaveAtomic` 漏写 `sm.Flush(ctx)`，单测会立刻抓出未持久化脏读！

---

## 4. 必测 TDD 用例与验收门禁命令

1. `TestCachedStateManager_ColdOpAddSaveFailureFlushDoesNotWedgeGet`（在 `internal/daprhost/state_manager_test.go`）：冷键首次 `Set` → `Save` 报错 → `Flush` → 下次 `Contains` 返回 `false, nil`（不误报 `true` 也不卡死 `Get`）。
2. `TestSaveAtomic_FlushesStagedCacheOnSaveFailure`：在 `MemStateManager` 上注入 `FailNextSave`，断言 `SaveAtomic` 报错后再次 `LoadEnvelope` 绝不会读出失败回合的 `staged` 脏状态。
3. `TestAckOutbox_ReArmsCustomReminderOnRetryableVerdictAndUnregistersWhenEmpty`：配置 `AckReminderName: "merge-ack-retry"`，验证 `AckRetryableError` 重挂 `"merge-ack-retry"`、终态清空后注销 `"merge-ack-retry"`。
4. `TestFlushHeadOutbox_TransformOutgoingRefreshesHeadPayload`：验证配置 `TransformOutgoing` 后，后续回合状态更新后重发队首时携带最新字段值。
5. `TestSimulateDeactivate_And_WithTLATrace`：验证钝化重建零丢状态与 `-tags with_tla` NDJSON 轨迹输出。

```powershell
gofmt -w ./internal/actorspec ./internal/actorrt ./internal/daprhost
go vet ./internal/actorspec/... ./internal/actorrt/... ./internal/daprhost/...
go test -v ./internal/daprhost/... ./internal/actorspec/... ./internal/actorrt/... -count=1
go test -v -tags with_tla ./internal/actorrt/... -count=1
go test ./... -count=1
```
