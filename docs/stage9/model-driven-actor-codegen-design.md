# sofa 模型驱动 Actor 双端代码生成、纯度门禁与跨组件形式化联调总体架构规格书

## 1. 架构目标与设计哲学

本规格书定义 `sofa` 控制面 Dapr Actor 的**受限原生 Go 语法双端同构编译体系（Model-Driven Dual Codegen）**。核心目标是在不引入任何运行时反射/状态机解释器黑盒、不重写复杂业务算法的前提下，彻底根除“TLA+ 形式化模型与线上 Go 生产代码的语义漂移（Model-Code Drift）”。

通过一份合法、受 `gopls` 补全与 `go/types` 类型检查保护的原生 Go 规格文件（`contracts/actors/*_spec.go`），编译器 `cmd/sofa-spec-gen` 从**同一棵 Go AST** 同时编译输出两套严格同构的目标产物：

1. **面向人类阅读与生产运行的普通风格 Go 代码（`*_actor.gen.go` + `domain_iface.gen.go`）**：展开为平铺直叙的原生 `if` 守卫、`switch` 分支、结构体字段赋值、锁外 `Effects` 切点重入控制，以及基于 `internal/actorrt` 的 **`Control + Domain + Outbox` 单键单次 `Save` 原子提交**，支持直观的单步断点调试。
2. **面向形式化检验的标准 TLA+ 规约（`*.tla` + `*.cfg`）**：提取控制态演进、多分支非确定性析取（`\/`）、`SingleFlight` 跨锁切点子动作、无序可重投 `network` 集合、持久化 `outbox` 与 `reminders`，交由容器化官方 TLC 模型检验器穷举并发交错，数学级证明安全性（Safety）与活性（Liveness）。

存量复杂 Actor 的迁移采用 **“生成时序外壳（Generated Shell）+ 纯领域逻辑（`Domain`）+ 薄外部副作用适配器（`Effects`）”** 三明治分层：
- **时序与并发骨架（`Control`）**：由 `*_spec.go` 建模并参与 TLC 穷举；
- **重度业务数据结构与算法（`Domain`）**：如 `CandidateTicket` 详情、`wontonsched` 多维打分、GPU/MIG 拓扑账本，原封不动保留在 `internal/actor/<name>/domain/`，由静态纯度检查器 `hookspurity` 在编译期锁死零 I/O、零锁、零时钟、零可变接收者字段；
- **跨网络慢速调用（`Effects`）**：如 `ConfigResolver`、`ClaimSlot`、`RunMergeCandidate`、`ProbeDispatcher`，通过薄适配器注入生成外壳，在锁外安全执行。

---

## 2. 全量目录与包边界总表

下游 Agent 必须严格按以下路径创建或修改文件，**严禁自创目录名（尤其严禁把 `internal/actor/` 错写成复数 `internal/actors/`）**：

| 相对文件路径 | Go 包名 | 所属切片 | 职责边界说明 |
| :--- | :--- | :---: | :--- |
| `tools/linters/hookspurity/analyzer.go` | `hookspurity` | `122` | 扫描 `internal/actor/*/domain` 的 `HP001`–`HP005` `go/analysis` 检查器 |
| `tools/linters/hookspurity/analyzer_test.go` | `hookspurity_test` | `122` | 基于 `analysistest.Run` 的五条规则正反例单测 |
| `tools/linters/hookspurity/testdata/src/...` | 测试夹具 | `122` | 纯度检查器测试夹具源码树 |
| `cmd/hookspurity/main.go` | `main` | `122` | `singlechecker.Main(hookspurity.Analyzer)` 独立门禁 CLI |
| `internal/actorspec/markers.go` | `actorspec` | `123` | 仅供 `contracts/actors` 导入的编译期标记接口与容器/逻辑辅助函数 |
| `internal/actorrt/envelope.go` | `actorrt` | `123` | `PersistedEnvelope[TCtrl, TDom]`、`ReminderEnvelope`、错误哨兵与集合/序列运行时辅助函数 |
| `internal/actorrt/runtime.go` | `actorrt` | `123` | `Runtime[TCtrl, TDom]`：`LoadEnvelope`、`SaveAtomic`、`CloneDomain`、`AckOutbox`、`relay.Publisher` 投递与同步回环 |
| `internal/actorrt/mem_harness.go` | `actorrt` | `123` | 免 `daprd` 内存确定性测试底座（钝化清空内存、乱序投递、手动触发 Reminder） |
| `internal/actorrt/trace_nop.go` | `actorrt` | `123` | 默认构建（`!with_tla`）下的零开销空内联追踪函数 |
| `internal/actorrt/trace_tla.go` | `actorrt` | `123` | 测试构建（`with_tla`）下的 NDJSON 状态跃迁轨迹输出器 |
| `internal/specgen/ir.go` | `specgen` | `124` | 规格编译器中间表示（IR）：`ActorSpecIR`、`FieldIR`、`ActionIR`、`StepBlockIR`、`ExprIR` |
| `internal/specgen/parser.go` | `specgen` | `124` | 基于 `golang.org/x/tools/go/packages` 加载 AST、`tla` Tag 与 `Domain`/`Effects` 接口方法 |
| `internal/specgen/validate.go` | `specgen` | `124` | 受限 AST 白名单、`switch` 枚举完备性、`SingleFlight` 与跨 `Effects` 切点快照逃逸静态检查 |
| `internal/specgen/gen_go.go` | `specgen` | `125` | 生成 `domain_iface.gen.go` 与平铺直叙的 `*_actor.gen.go`（含 `SingleFlight` 多段切点代码） |
| `internal/specgen/gen_tla.go` | `specgen` | `126` | 生成单 Actor 标准 `*.tla` 与 `*.cfg`（含 `EXCEPT`、`UNCHANGED`、环境动作与 `WF_vars`） |
| `internal/specgen/gen_compose.go` | `specgen` | `129` | 多规格联合分簇编译（`--compose`），闭合跨 Actor `Effects` RPC 与 `Outbox` 路由 |
| `cmd/sofa-spec-gen/main.go` | `main` | `124`–`129` | 双端代码生成 CLI（支持 `--check`、`--spec`/`--go-out`/`--tla-out` 与 `--compose`） |
| `internal/tlcrunner/runner.go` | `tlcrunner` | `126` | 封装 Podman/Docker 运行 `eclipse-temurin:21-jre-alpine` 官方 `tlc2.TLC` 的测试执行器 |
| `tools/tla/README.md` + `scripts/verify-tla.*` | 脚本/工具 | `126` | `tla2tools.jar` 获取校验脚本与本地/CI 一键容器化模型检验入口 |
| `contracts/actors/merge_spec.go` | `actors` | `127` | M1：`MergeActor` 原生 Go 时序规格、安全与活性断言 |
| `internal/actor/merge/domain/*.go` | `domain` | `127` | M1：剥离 Dapr 后的合并队列纯领域逻辑（通过 `hookspurity`） |
| `internal/actor/merge/*.gen.go` + `effects.go` | `merge` | `127` | M1：生成的 `MergeActor` 生产外壳 + 薄外部适配器与 `NewMergeActor(Options)` 兼容包装 |
| `contracts/actors/registry_spec.go` | `actors` | `128` | M2a：`ProcessRegistryActor` 原生 Go 时序规格、多机状态账本与排空活性断言 |
| `internal/actor/registry/domain/*.go` | `domain` | `128` | M2a：封装 `wontonsched` 与设备/槽位账本的纯领域实现（通过 `hookspurity`） |
| `internal/actor/registry/*.gen.go` + `effects.go` | `registry` | `128` | M2a：生成的 `ProcessRegistryActor` 生产外壳 + 探测派发适配器与 `NewProcessRegistryActor(Options)` 包装 |
| `contracts/actors/merge_registry_compose.go` | `actors` | `129` | M2b：`MergeActor` ⨯ `ProcessRegistryActor` 跨组件绑定规格与全局不变量 |
| `verification/tla/generated/*` | TLA+ | `127`–`129` | 生成的 `Merge.tla`/`.cfg`、`ProcessRegistry.tla`/`.cfg` 与 `MergeRegistryCluster.tla`/`.cfg` |

---

## 3. 原生语法规格契约（`internal/actorspec` 与 `contracts/actors`）

### 3.1 `internal/actorspec/markers.go` 标准签名

```go
package actorspec

import "time"

// Domain 标记锁内同步纯内存计算接口（不释放 Actor 锁，实现包必须通过 hookspurity 检查）。
type Domain interface{ IsActorDomain() }

// Effects 标记锁外慢速外部 I/O 接口。
// 规格函数内每次调用 Effects 接口方法均构成一个编译期“松锁切点（Cut-Point）”：
// 1) 若此前对 ctrl / domain / outbox 有未提交修改，编译器自动在解锁前插入 SaveAtomic；
// 2) 释放 Actor 回合锁，在锁外调用外部 Effects 实现；
// 3) 重新获取 Actor 回合锁并自动调用 LoadEnvelope 刷新最新 ctrl 与 domain。
type Effects interface{ IsActorEffects() }

// Ctx 仅在规格函数中作为编译期 AST 锚点使用，不在生产运行时实例化。
type Ctx struct{}

func (c *Ctx) Require(cond bool)                                            {}
func (c *Ctx) BranchRequire(cond bool)                                      {}
func (c *Ctx) SingleFlight()                                                {}
func (c *Ctx) Emit(boundary, targetActor, targetID, targetMethod string, kv ...any) {}
func (c *Ctx) WakeSelf(targetMethod, reason string)                         {}
func (c *Ctx) ScheduleReminder(name string, ttl time.Duration, bind ...any) {}
func (c *Ctx) CancelReminder(name string)                                   {}

// Eval 标记调用 Domain 接口方法并提取有限分支枚举 TOut（用于 switch 完备性检查）。
func Eval[TOut comparable](call TOut) TOut { return call }

// 1) 无序有限集合原语（底层 Go []T 排序去重切片 <-> TLA+ SUBSET Domain）
func SetHas[T comparable](set []T, item T) bool { return false }
func SetLen[T comparable](set []T) int          { return 0 }
func SetAdd[T comparable](set *[]T, item T)     {}
func SetDel[T comparable](set *[]T, item T)     {}

// 2) 有序 FIFO 序列原语（底层 Go []T 切片 <-> TLA+ BoundedSeq(Domain, MaxLen)）
func SeqLen[T comparable](seq []T) int                    { return 0 }
func SeqHas[T comparable](seq []T, item T) bool           { return false }
func SeqHead[T comparable](seq []T) T                     { var z T; return z }
func SeqTail[T comparable](seq []T) []T                   { return nil }
func SeqAppend[T comparable](seq []T, item T) []T         { return nil }
func SeqPrepend[T comparable](item T, seq []T) []T        { return nil }
func SeqRemove[T comparable](seq []T, item T) []T         { return nil }

// 3) 有限域映射原语（底层 Go map[K]V <-> TLA+ [KeySet -> ValDomain]）
func MapGet[K comparable, V any](m map[K]V, key K) V      { var z V; return z }
func MapSet[K comparable, V any](m *map[K]V, key K, val V) {}

// 4) 逻辑谓词辅助原语（用于 Inv_* 与 Live_*）
func Implies(lhs, rhs bool) bool { return !lhs || rhs }
func OutboxEmpty() bool          { return true }
```

### 3.2 规格函数类别与命名约定

每个 `contracts/actors/<name>_spec.go` 通过文件级指令注释声明元数据：
```go
//sofa:actor name=MergeActor type="MergeActor" package=merge domain_type=MergeDomain
//tla:model_set Tickets = {t1, t2}
//tla:model_set Leases  = {l1, l2}
```
支持五类顶层规格函数：
1. **常规命令动作（单步原子跃迁）**：`func On<MethodName>(s *actorspec.Ctx, ctrl *<Ctrl>, req <Req>, biz <DomainIface>)`（可选第 5 参数 `ext <EffectsIface>` 仅允许在函数末尾落盘后执行尾调用通知/释放，不得在函数中间跨切点改状态）。
2. **单飞多阶段编排动作（含跨锁 `Effects` 切点）**：函数首行调用 `s.SingleFlight()`，签名为 `func On<MethodName>(s *actorspec.Ctx, ctrl *<Ctrl>, req <Req>, biz <DomainIface>, ext <EffectsIface>)`。同一 Actor 实例同一时刻最多运行 1 个该动作协程（重入请求置 `wakePending = true` 并在当前轮结束后自动重跑一轮）。
3. **定时器动作**：`func OnReminder_<RemName>(s *actorspec.Ctx, ctrl *<Ctrl>, rem <RemBoundType>, biz <DomainIface>)`（同样支持 `s.WakeSelf` 或触发 `SingleFlight` 动作）。
4. **只读查询动作**：`func Query_<MethodName>(ctrl <Ctrl>, biz <DomainIface>)` —— 生成代码仅加读/回合锁执行 `LoadEnvelope` 并调用 `biz.Query<MethodName>(env.Control, cloneDomain(env.Domain), req)`，零写盘，在 TLA+ 中因不改变任何状态自动忽略。
5. **安全性不变量与活性属性**：`func Inv_<Name>(ctrl <Ctrl>) bool` 与 `func Live_<Name>(ctrl <Ctrl>) bool`（在 TLA+ 中映射为 `INVARIANT` 与带 `WF_vars` 的 `PROPERTY` `P ~> Q`）。

### 3.3 受限 Go AST 双端同构映射规则

| 规格 Go 写法 | 生成的生产 Go 代码（`*_actor.gen.go`） | 生成的 TLA+ 表达式 / 动作（`*.tla`） | 编译期静态校验 |
| :--- | :--- | :--- | :--- |
| `s.Require(E)` | `if !(E_go) { return zeroResp, actorrt.ErrGuardRejected }` | 动作顶层合取前置条件 `E_tla` | 必须位于任何状态赋值、`biz` 或 `ext` 调用之前 |
| `switch actorspec.Eval(biz.M(...)) { case C1: ... }` | `nextDom, out, resp, err := a.biz.M(env.Control, domCopy, req)` + `switch out { ... }` | 析取子动作 `Action_C1(m) \/ Action_C2(m)` | `case` 必须 100% 穷尽 `TOut` 同包全部常量 |
| `s.BranchRequire(E)` | 分支首行 `if !(E_go) { return zeroResp, actorrt.ErrBranchContractViolation }` | 合取入该分支子动作前置谓词 `E_tla` | 仅允许出现在 `switch` 的 `case` 首部 |
| `out := ext.M(arg)`（`ext` 实现 `actorspec.Effects`） | 若脏则先 `SaveAtomic` → 解锁调 `a.ext.M(ctx, arg)` → 重加锁 `LoadEnvelope` 刷新 `env` | 将函数按切点拆分为 `PC="IDLE" -> PC="WAIT_1"` 与 `PC="WAIT_1" -> ...` 子动作 | 非尾调用必须声明 `s.SingleFlight()`；严禁切点后读取切点前缓存的 `ctrl` 字段快照 |
| `actorspec.SeqHead(ctrl.Q)` / `SeqTail` / `SeqPrepend` / `SeqAppend` | `actorrt.SeqHead(env.Control.Q)` 等泛型纯切片函数 | `Head(state.q)` / `Tail(state.q)` / `<<x>> \o state.q` / `Append(state.q, x)` | `tla` Tag 必须声明 `max_len=K` 有界长度 |
| `actorspec.MapGet(ctrl.M, k)` / `MapSet(&ctrl.M, k, v)` | `env.Control.M[k]` / `actorrt.MapSet(&nextCtrl.M, k, v)` | `state.m[k]` / `[state.m EXCEPT ![k] = v]` | `K`、`V` 均为有限域标量 |
| `s.Emit(boundary, dstType, dstID, dstMethod, ...)` | 构造确定性 `MessageID` 的 `protocol.OutboxEnvelope` 追加至 `nextEnv.Outbox` | `outbox' = Append(outbox, [...])` | `SaveAtomic` 成功后自动触发队首 `PublishOutbox` |

---

## 4. 受控运行时底座（`internal/actorrt`）与既有 `relay` 总线融合

### 4.1 单键同框持久化信封

```go
package actorrt

import "github.com/lonegunmanb/sofa/internal/protocol"

const KeyActorEnvelope = "sofa:actor:envelope"

type PersistedEnvelope[TCtrl any, TDom any] struct {
	Control TCtrl                     `json:"control"`
	Domain  TDom                      `json:"domain"`
	Outbox  []protocol.OutboxEnvelope `json:"outbox,omitempty"`
}
```

- **一刀切单键单次提交**：每次状态变更仅调用 `sm.Set(ctx, KeyActorEnvelope, nextEnv)` + `sm.Save(ctx)` 一次原子落盘，不维护旧格式转换逻辑。
- **防脏内存隔离**：进入任何 `biz` 方法前，若 `TDom` 实现 `Clone() TDom` 则调用 `.Clone()`，否则通过 JSON 编解码生成独立副本；一旦 `biz` 返回 `err != nil` 或违反 `BranchRequire`，直接丢弃副本返回错误。
- **队首有序 Outbox 与测试回环**：
  - 生成的 Actor 默认实现 `AckOutbox(ctx context.Context, req *protocol.AckOutboxReq) (*protocol.AckOutboxResp, error)`：仅当队首 `Outbox[0].MessageID == req.MessageID` 且 `Verdict` 为终态（`AckAccepted` / `AckDuplicateNoOp` / `AckStaleOrDeleted`）时弹出队首；若剩余非空则立即向 `relay.Publisher` 投递新队首，若为空则注销 `ack-retry` Reminder。
  - 当单测未注入 `RelayPublisher` 且未注入 Dapr `ClientProvider` 时，允许通过 `FallbackDeliver` 同步回环回调直接消费队首 `Outbox` 与 `Wake`，使规格层零分支兼容全部内存单测。

---

## 5. 容器化 TLC 检验与双试点 + `--compose` 闭环

1. **零本地 Java 依赖**：`scripts/verify-tla.ps1` / `scripts/verify-tla.sh` 与 `internal/tlcrunner`（仅在 `//go:build formal` 下编译）自动检测 `podman` 或 `docker`，启动 `eclipse-temurin:21-jre-alpine` 只读挂载 `tools/tla/tla2tools.jar` 与 `verification/tla/` 执行 `java -XX:+UseParallelGC -cp /tla/tla2tools.jar tlc2.TLC -deadlock -workers auto`。
2. **M1 `MergeActor` 验证目标**：证明在任意并发 `Enqueue`、`CancelByRun`、`OnWorkerDead`、`ReportCandidateResult` 与三阶段 `TryDispatch` 交错下：
   - 严格单飞（`InFlight != "none"` 时绝无第二个候选分支进入 Worker）；
   - 派发拒收或 Worker 宕机时票据退回队首且 FIFO 顺序不乱；
   - 抢槽期间被 `CancelByRun` 取消的租约必定释放或进入 `PendingReleases`，零租约泄漏。
3. **M2 `ProcessRegistryActor` + `--compose` 联合验证目标**：
   - 单组件证明：多机器池下 `UsedSlots[w] <= MaxSlots`（零超卖）、过期 `ProbeNonce` 绝不误杀已恢复机器、`ActiveDrain == "RESERVED"` 在超时或任务释放后必然回到 `"IDLE"`（`Live_DrainEventuallyClears` 活性无死锁）；
   - `--compose` 跨组件联合证明：`MergeActor` 借/还槽位与 `ProcessRegistryActor` 机器宕机发 `OnWorkerDead` 全交错下，两边租约持有关系在所有稳态下严格一致（无悬空死租约、无双重归属）。
