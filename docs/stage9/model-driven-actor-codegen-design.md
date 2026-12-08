# sofa 模型驱动 Actor 双端代码生成、纯度门禁与跨组件形式化联调总体架构规格书

## 1. 架构目标与设计哲学

本规格书定义 `sofa` 控制面 Dapr Actor 的**受限原生 Go 语法双端同构编译体系（Model-Driven Dual Codegen）**。核心目标是在不引入任何运行时反射/状态机解释器黑盒、不重写复杂业务算法的前提下，彻底根除“TLA+ 形式化模型与线上 Go 生产代码的语义漂移（Model-Code Drift）”。

通过一份合法、受 `gopls` 补全与 `go/types` 类型检查保护的原生 Go 规格文件（`contracts/actors/*_spec.go`），编译器 `cmd/sofa-spec-gen` 从**同一棵 Go AST** 同时编译输出两套目标产物：

1. **面向人类阅读与生产运行的普通风格 Go 代码（`*_actor.gen.go` + `domain_iface.gen.go`）**：展开为平铺直叙的原生 `if` 守卫、`switch` 分支、结构体字段赋值、单栈帧 `SingleFlight` 进程内锁切点控制，以及基于 `internal/actorrt` 的 **`Control + Domain + Outbox` 单键单次 `Save` 原子提交（失败强制 `Flush`）**，支持直观的单步断点调试。
2. **面向形式化检验的标准 TLA+ 规约（`*.tla` + `*.cfg`）**：提取控制态演进、多分支非确定性析取（`\/`）、`SingleFlight` 跨切点子动作（含显式 `sf_wake` 唤醒位）、队首有序消费型 `outbox`/`network` 与 `reminders`，交由容器化官方 TLC 模型检验器穷举并发交错，数学级证明安全性（Safety）与活性（Liveness）。

### 1.1 锁语义与形式化完备性边界（`a.turnMu` vs `daprd` 回合锁）

- 在生产与 Stage 7 架构中，高频入口（`EnqueueCandidate`、`ReportCandidateResult`、`CancelByRun`、`OnWorkerDead`、`AckOutbox`）均为毫秒级单步原子跃迁，通过 `PublishWake` 异步唤醒后台 `s.SingleFlight()` 编排方法（如 `MergeActor.TryDispatch`）。
- **`TryDispatch` 保持在单次 `HandleWake` RPC 调用栈帧内跑完多阶段切点**：
  1. 切点间释放**进程内 `a.turnMu` 状态锁**（不拆分为跨回合 `Resume` RPC）：确保从 `ConfigActor` 解出的明文 `resolvedEnv` / `secretKeys` 仅驻留 Go 函数局部变量栈帧、绝不落盘或挂在接收者字段上；`relay.InMemoryBus.WaitIdle()` 自然覆盖完整派发周期；进程崩溃重启后内存栈帧自然消失并由持久化 Reminder 从 `"IDLE"` 安全重跑，绝不卡死持久化 `PC`。
  2. 线上非重入 `daprd`（及 `relay.NewTurnLockedInvoker`）在 `TryDispatch` 返回前仍持有边车级 Actor 回合锁（由编译期规则 **`[SPEC006]`** 严禁 `Effects` 同步回调本 Actor 自身以消除非重入自死锁）。
  3. TLA+ 在 `WAIT_*` 切点允许外部动作交错的状态轨迹集 $B_{\text{TLA}}$，既是进程内直调并发测试的**精确同构模型**，又是线上 `daprd` 串行化回合轨迹集 $B_{\text{daprd}}$ 的**严格安全性超集（$B_{\text{daprd}} \subseteq B_{\text{TLA}}$，Sound Over-Approximation）**——超集安全性不变量全绿，线上子集必然安全。

---

## 2. 全量目录与包边界总表

下游 Agent 必须严格按以下路径创建或修改文件，**严禁自创目录名（严禁把 `internal/actor/` 错写成复数 `internal/actors/`）**：

| 相对文件路径 | Go 包名 | 所属切片 | 职责边界说明 |
| :--- | :--- | :---: | :--- |
| `tools/linters/hookspurity/analyzer.go` | `hookspurity` | `122` | 扫描 `internal/actor/*/domain` 的 `HP001`–`HP005` `go/analysis` 检查器 |
| `tools/linters/hookspurity/analyzer_test.go` | `hookspurity_test` | `122` | 基于 `analysistest.Run` 的五条规则正反例单测 |
| `tools/linters/hookspurity/testdata/src/...` | 测试夹具 | `122` | 纯度检查器测试夹具源码树 |
| `cmd/hookspurity/main.go` | `main` | `122` | `singlechecker.Main(hookspurity.Analyzer)` 独立门禁 CLI |
| `internal/actorspec/markers.go` | `actorspec` | `123` | 仅供 `contracts/actors` 导入的编译期标记接口、`PinID` 与容器/逻辑原语 |
| `internal/actorrt/envelope.go` | `actorrt` | `123` | `PersistedEnvelope[TCtrl, TDom]`、`ReminderEnvelope`、错误哨兵、`SortedKeys` 与容器纯函数 |
| `internal/actorrt/runtime.go` | `actorrt` | `123` | `Runtime[TCtrl, TDom]`：`LoadEnvelope`、`SaveAtomic`（失败强制 `sm.Flush`）、可配 `AckOutbox`、`TransformOutgoing` 与同步回环 |
| `internal/daprhost/state_manager.go` | `daprhost` | `123` | 修复 `cachedStateManager.Flush` 在冷键 `opAdd`（`rawBytes == nil`）失败冲洗时的残留问题 |
| `internal/actorrt/mem_harness.go` | `actorrt` | `123` | 免 `daprd` 内存测试底座（复刻未 `Flush` 脏读拦截、`SimulateDeactivate`、乱序投递、手动触发 Reminder） |
| `internal/actorrt/trace_nop.go` / `trace_tla.go` | `actorrt` | `123` | 默认零开销空追踪函数 / `-tags with_tla` NDJSON 状态跃迁轨迹输出器 |
| `internal/specgen/ir.go` | `specgen` | `124` | 规格编译器中间表示（IR）：`ActorSpecIR`、`ModelBoundIR`、`RPCMethodBinding`、`ActionIR`、`StageIR` |
| `internal/specgen/parser.go` | `specgen` | `124` | 基于 `golang.org/x/tools/go/packages` 解析 `//sofa:rpc`、`//tla:bound`、`tla` Tag 与 `Domain`/`Effects` 接口 |
| `internal/specgen/validate.go` | `specgen` | `124` | `[SPEC001]`–`[SPEC007]` 静态校验（有界 `range`、`switch` 穷尽性、切点快照安全、禁自回调、禁业务守卫引用模型小常数） |
| `internal/specgen/gen_go.go` | `specgen` | `125` | 生成 `domain_iface.gen.go` 与指针签名 `*_actor.gen.go`（`nextCtrl` 链式容器更新、`SortedKeys` 遍历、单栈帧 `SingleFlight`） |
| `internal/specgen/gen_tla.go` | `specgen` | `126` | 生成单 Actor `*.tla`/`.cfg`（显式 `sf_wake`、队首消费型 `outbox`、环境集合判空零 ABA 世代归约、函数推导 `range`、`WF_vars`） |
| `internal/tlcrunner/runner.go`、`smart.go` | `tlcrunner` | `126`, `129` | 向上查找 `go.mod` 定位仓库根路径，管理 `proofs.lock.json` 内容指纹与 Actor 交互影响图智能增量 TLC 执行 |
| `scripts/fetch-tla2tools.*` + `scripts/verify-tla.*` | 脚本 | `126`, `129` | `tla2tools.jar` 拉取校验与本地（`--update-lock`）/ CI（`--check-lock --base-ref`）智能增量模型检验入口 |
| `contracts/actors/merge_spec.go` | `actors` | `127`, `129c` | M1：`MergeActor` 时序规格（移除 `//sofa:compose_only`，`DispatchPhase` 两阶段单切点 + `kind=Set` `PendingReleases` + `SetPeek` 补偿释放） |
| `internal/actor/gen/merge/domain/*.go` + `*.gen.go` + `effects.go` | `domain` / `merge` | `129c` | M1 渐进双轨生产版：老包 `internal/actor/merge` 保留不动提供共享协议 DTO，生成代码落入 `gen/merge` 并在 `server_cmd.go` 硬接线接管线上 |
| `contracts/actors/registry_spec.go` | `actors` | `128`, `129d` | M2a：`ProcessRegistryActor` 多机规格（`WorkerMaxSlots`、`DEAD` 禁重注册、`OnReportSuspect`、排空活性、富 DTO `DomainResp`） |
| `internal/actor/gen/registry/domain/*.go` + `*.gen.go` + `effects.go` | `domain` / `registry` | `129d` | M2a 渐进双轨生产版：删除孤立影子包 `internal/actor/process`，老包 `internal/actor/registry` 保留不动提供共享协议 DTO，生成代码落入 `gen/registry` 并在 `server_cmd.go` 硬接线接管线上 |
| `internal/specgen/gen_compose.go` + `contracts/actors/merge_registry_compose.go` | `specgen` / `actors` | `129` | M2b：双步在途 RPC 通道 + 消费型 Outbox 跨组件联合编译与 `MergeRegistryCluster.tla` 验证 |
| `verification/tla/generated/*`（含 `proofs.lock.json`） | TLA+ / JSON | `127`–`129` | 生成并提交入库的 `Merge.tla`/`.cfg`、`ProcessRegistry.tla`/`.cfg`、`MergeRegistryCluster.tla`/`.cfg` 及确定性证明指纹账本 `proofs.lock.json` |

---

## 3. 原生语法规格契约（`internal/actorspec` 与 `contracts/actors`）

### 3.1 `internal/actorspec/markers.go` 标准签名（全切片统一精确类型约束）

```go
package actorspec

import (
	"cmp"
	"time"
)

// Domain 标记锁内同步纯内存计算接口（不释放 a.turnMu，实现包必须通过 hookspurity 检查）。
type Domain interface{ IsActorDomain() }

// Effects 标记释放进程内 a.turnMu 后在当前调用栈帧内执行的外部慢速 I/O 接口：
// 1) 若此前对 ctrl / domain / outbox 有未提交脏修改，编译器在释放 a.turnMu 前自动插入 SaveAtomic；
// 2) 释放 a.turnMu，在当前栈帧执行外部 Effects 方法；
// 3) 重新获取 a.turnMu 并自动调用 LoadEnvelope 刷新最新 ctrl 与 domain。
type Effects interface{ IsActorEffects() }

type Ctx struct{}

func (c *Ctx) Require(cond bool)                                                    {}
func (c *Ctx) BranchRequire(cond bool)                                              {}
func (c *Ctx) SingleFlight()                                                        {}
func (c *Ctx) Emit(boundary, targetActor, targetID, targetMethod string, kv ...any) {}
func (c *Ctx) WakeSelf(targetMethod, reason string)                                 {}
func (c *Ctx) ScheduleReminder(name string, ttl time.Duration, bind ...any)         {}
func (c *Ctx) CancelReminder(name string)                                           {}

// Eval 标记调用 Domain 或 Effects 接口方法并提取有限分支枚举 TOut（强制 switch 100% 完备覆盖）。
// 末尾的 ...error 仅用于同时接受单返回 M(...) TOut 与边界双返回 M(...) (TOut, error)：
// Go 不允许多返回值展开进非可变参数，这是保留唯一标记原语的写法（分片 129b）。
func Eval[TOut comparable](call TOut, err ...error) TOut { return call }

// DomainResp 声明动作直接透传最近一次 Domain 写方法返回的富业务响应结构体 TResp（分片 129b）。
func DomainResp[TResp any]() TResp { var z TResp; return z }

// PinID 显式钉住跨 Effects 切点保持不变的业务主键标量（如队首提取的 ticketID / claimKey），与可变状态快照区分。
func PinID[T comparable](id T) T { return id }

// 1) 无序有限集合原语（统一约束 T cmp.Ordered，底层排序去重 []T <-> TLA+ SUBSET Domain）
func SetHas[T cmp.Ordered](set []T, item T) bool { return false }
func SetLen[T cmp.Ordered](set []T) int          { return 0 }
func SetPeek[T cmp.Ordered](set []T) T           { var z T; return z }
func SetAdd[T cmp.Ordered](set *[]T, item T)     {}
func SetDel[T cmp.Ordered](set *[]T, item T)     {}

// 2) 有序 FIFO 序列原语（底层 []T <-> TLA+ BoundedSeq(Domain, MaxLen)）
func SeqLen[T comparable](seq []T) int             { return 0 }
func SeqHas[T comparable](seq []T, item T) bool    { return false }
func SeqHead[T comparable](seq []T) T              { var z T; return z }
func SeqTail[T comparable](seq []T) []T            { return nil }
func SeqAppend[T comparable](seq []T, item T) []T  { return nil }
func SeqPrepend[T comparable](item T, seq []T) []T { return nil }
func SeqRemove[T comparable](seq []T, item T) []T  { return nil }

// 3) 有限域映射原语（底层 map[K]V <-> TLA+ [KeySet -> ValDomain]）
func MapGet[K cmp.Ordered, V any](m map[K]V, key K) V      { var z V; return z }
func MapSet[K cmp.Ordered, V any](m *map[K]V, key K, val V) {}

// 4) 逻辑谓词辅助原语（用于 Inv_* 与 Live_*）
func Implies(lhs, rhs bool) bool { return !lhs || rhs }
func OutboxEmpty() bool          { return true }
```

### 3.2 规格指令注释与方法签名映射约定

1. **文件头元数据与 TLA+ 专用有界指令**：
   ```go
   //sofa:actor name=MergeActor type="MergeActor" package=merge domain_type=MergeDomain
   //tla:model_set Tickets = {t1, t2}
   //tla:bound MaxEpoch = 2
   ```
   - `//tla:bound Name = Int` **仅由 `gen_tla.go` 读取用于限定 TLA+ 整数状态域上界**，在规格 Go 代码中不声明为业务常量，更严禁出现在 `s.Require` / `s.BranchRequire` 中（违反由 `[SPEC007]` 报错）。
2. **精确对外 RPC 方法名与指针签名绑定（`//sofa:rpc`）**：
   - 每个规格动作函数上方通过 `//sofa:rpc` 显式声明生产 Actor 导出的方法名及请求/响应指针类型（避免把 `OnWorkerDead` 误剥 `"On"` 前缀变成 `WorkerDead`，也精确保留现有 `(*Req) (*Resp, error)` 指针签名）：
     ```go
     //sofa:rpc method=EnqueueCandidate req=*EnqueueCandidateReq resp=*EnqueueCandidateResp
     func OnEnqueueCandidate(s *actorspec.Ctx, ctrl *MergeCtrl, req SpecEnqueueReq, biz MergeDomainLogic) { ... }

     //sofa:rpc method=OnWorkerDead req=*registry.WorkerDeadNotification resp=*OnWorkerDeadResp
     func OnWorkerDead(s *actorspec.Ctx, ctrl *MergeCtrl, req SpecWorkerDeadReq, biz MergeDomainLogic) { ... }

     //sofa:rpc method=TryDispatch req=*TryDispatchReq resp=*TryDispatchResp coalesced_resp= coalescedTryDispatchResp
     func OnTryDispatch(s *actorspec.Ctx, ctrl *MergeCtrl, req SpecTryDispatchReq, biz MergeDomainLogic, ext MergeEffects) { ... }
     ```

### 3.3 受限 Go AST 双端同构映射规则

| 规格 Go 写法 | 生成的生产 Go 代码（`*_actor.gen.go`） | 生成的 TLA+ 表达式 / 动作（`*.tla`） | 编译期静态校验 |
| :--- | :--- | :--- | :--- |
| `s.Require(E)` | `if !(E_go) { a.turnMu.Unlock(); return nil, actorrt.ErrGuardRejected }` | 动作顶层合取前置条件 `E_tla` | 禁含 `//tla:bound` 模型上界（`[SPEC007]`） |
| `switch actorspec.Eval(biz.M(...))` | `nextDom, out, resp, err := a.biz.M(prevCtrl, domCopy, req)` + `switch out` | 析取子动作 `Action_C1(m) \/ Action_C2(m)` | `case` 必须 100% 穷尽 `TOut` 全部枚举常量（`[SPEC003]`） |
| `s.BranchRequire(E)` | 分支首行 `if !(E_go) { a.turnMu.Unlock(); return nil, actorrt.ErrBranchContractViolation }` | 合取入分支前置谓词 `E_tla` | 禁含 `//tla:bound` 模型上界 |
| 标量赋值 vs 容器连续写（`SetAdd`/`MapSet`/`Seq*`） | 标量右值读阶段入口快照 `prevCtrl`；容器修改在 `nextCtrl.<F>` 上链式累积（`nextCtrl.M = actorrt.MapSet(nextCtrl.M, k, v)`），同分支多次写绝不互相覆盖 | `[state EXCEPT !.f = ...]` | 防止第二次 `MapSet` 读旧 `prevCtrl` 冲掉第一次写入 |
| 无嵌套有界遍历 `for k, v := range ctrl.M` | `for _, k := range actorrt.SortedKeys(nextCtrl.M)`（按键排序保证 `Outbox` 顺序确定） | 函数推导 `[k \in KeyDom |-> IF ... THEN ... ELSE state.m[k]]`（**严禁**生成恒假 `\A k : state' = ...`） | 仅允许单层遍历 `ctrl` 映射/序列字段（`[SPEC001]`） |
| `out := ext.M(arg)`（`Effects` 调用） | 若脏则先 `SaveAtomic` → 解 `a.turnMu` → 栈帧内调 `a.ext.M(ctx, ...)` → 重加 `a.turnMu` + `LoadEnvelope` | 切分为 `PC="IDLE" -> PC="WAIT_1"` 与 `PC="WAIT_1" -> ...` | 必须标 `s.SingleFlight()`（`[SPEC004]`）、禁跨切点读旧 `ctrl`（`[SPEC005]`）、禁同步自回调（`[SPEC006]`） |
| `s.WakeSelf("TryDispatch", reason)` | 落盘解锁后调 `a.rt.PublishWake`（或置位同进程 `sfWake`） | `sf_try_dispatch_wake' = TRUE`（驱动 `Stage 0` 启动） | 消除漏写 `WakeSelf` 时的 TLC 活性假阳性 |

---

## 4. 受控运行时底座（`internal/actorrt`）与 `daprhost` 协同契约

```go
package actorrt

import "github.com/lonegunmanb/sofa/internal/protocol"

const KeyActorEnvelope = "sofa:actor:envelope"

type PersistedEnvelope[TCtrl any, TDom any] struct {
	Control       TCtrl                     `json:"control"`
	Domain        TDom                      `json:"domain"`
	Outbox        []protocol.OutboxEnvelope `json:"outbox,omitempty"`
	NextOutboxSeq uint64                    `json:"next_outbox_seq,omitempty"`
}
```

1. **单键单次 `Save` + 失败强制 `sm.Flush(ctx)`**：
   - `SaveAtomic` 执行 `sm.Set(ctx, KeyActorEnvelope, nextEnv)` 与 `sm.Save(ctx)`；**任一步返回非 `nil` 错误时，立即调用 `sm.Flush(ctx)`** 丢弃 `daprhost.cachedStateManager` 中暂存的脏 `entry.value`；
   - 同步修复 `internal/daprhost/state_manager.go` 的 `Flush`：当 `entry.kind == opAdd && len(entry.rawBytes) == 0` 时执行 `delete(s.entries, stateName)`（不写入 `s.absent`），防止冷键首次保存失败冲洗后永久报 `"state is not loaded"`。
2. **可定制队首 Outbox 投递与结算**：
   - `RuntimeConfig` 支持按 Actor 配置 `AckReminderName`（例如 `MergeActor` 设为 `"merge-ack-retry"`，`ProcessRegistryActor` 设为空并由 `"process-liveness-probe"` 周期触发 `FlushHeadOutbox`）；
   - `AckOutbox` 收到终态 Verdict 时按 `MessageID` 移除条目并续投剩余队首（空则注销 `AckReminderName`）；收到 `protocol.AckRetryableError` 时**重挂 `AckReminderName` 重试定时器**；
   - 支持可选钩子 `TransformOutgoing func(ctrl TCtrl, dom TDom, env protocol.OutboxEnvelope) protocol.OutboxEnvelope`，在每次（含重试）向 `RelayPublisher` 或 `Fallback` 发出前动态刷新同世代字段（如 `MergeActor` 同 `MergeEpoch` 下刷新 `LatestTargetSHA`）。

---

## 5. 容器化 TLC 检验、入库指纹智能增量引擎、零 ABA 归约与 `--compose` 联调

1. **仓库根路径自动定位与容器隔离**：`internal/tlcrunner`（`//go:build formal`）从工作目录向上查找 `go.mod` 解析仓库根绝对路径，统一将 `<repoRoot>/tools/tla/tla2tools.jar` 只读挂载至容器 `eclipse-temurin:21-jre-alpine` 的 **`/opt/tla/tla2tools.jar`**，兼容从根目录或任意子包运行 `go test -tags formal`。
2. **入库证明指纹账本（`verification/tla/generated/proofs.lock.json`）与关联协议智能增量触发**：
   - **确定性跨平台指纹（必须入库 Git）**：每个模型（单兵或 `--compose` 联合协议）的指纹定义为 `sha256(normalizeLF(Model.tla) + "\n---CFG---\n" + normalizeLF(Model.cfg))`（强制将 `\r\n` 归一化为 `\n` 后哈希，彻底消除 Windows `core.autocrlf` 与 Linux CI 的换行符哈希差异；账本中严禁写入当前壁钟时间戳以保持 100% 幂等无噪声 diff）：
     ```json
     {
       "schema_version": 1,
       "tla2tools_sha256": "<pinned-jar-sha256>",
       "models": {
         "Merge": {
           "kind": "single",
           "actors": ["MergeActor"],
           "source_specs": ["contracts/actors/merge_spec.go"],
           "tla_file": "verification/tla/generated/Merge.tla",
           "cfg_file": "verification/tla/generated/Merge.cfg",
           "artifact_sha256": "<hex>",
           "distinct_states": 14820
         },
         "MergeRegistryCluster": {
           "kind": "compose",
           "actors": ["MergeActor", "ProcessRegistryActor"],
           "source_specs": [
             "contracts/actors/merge_registry_compose.go",
             "contracts/actors/merge_spec.go",
             "contracts/actors/registry_spec.go"
           ],
           "tla_file": "verification/tla/generated/MergeRegistryCluster.tla",
           "cfg_file": "verification/tla/generated/MergeRegistryCluster.cfg",
           "artifact_sha256": "<hex>",
           "distinct_states": 89310
         }
       }
     }
     ```
   - **三步自动增量判定流水线**：
     1. **0.5 秒全量重生成与防绕过漂移门禁**：无论改了什么文件，验证入口第一步永远先调用 `sofa-spec-gen` 重生成所有 `.gen.go` 与 `.tla`/`.cfg` 并校验 `.gen.go` 零手改漂移；若开发者仅调整了 `domain/` 内部纯算法（如 `wontonsched` 打分权重），状态机契约未变，生成的 `.tla`/`.cfg` 指纹与 `proofs.lock.json` 完全一致，**0 秒跳过全部 TLC 容器调用**；
     2. **Actor 交互依赖图自动传染（谁变了 → 验自己 + 所有交互协议）**：当某 Actor $A$（如 `MergeActor`）的规格发生行为变更，重生成后不仅 $A$ 自身的单兵模型（`Merge.tla`）指纹改变，所有在 `//sofa:compose` 中引用了 $A$ 的联合交互协议模型（如 `MergeRegistryCluster.tla`）也会因重生成与依赖图传播被自动标记为 `NEEDS_VERIFY`，而无关 Actor（如 `ProcessRegistry.tla` 单兵模型）指纹不变，自动 `CACHED (SKIP)`；
     3. **本地 `--update-lock` 与 CI `--check-lock --base-ref` 双模防伪**：本地开发跑通受影响子集后自动更新 `proofs.lock.json` 并随代码提交；CI 首先在 0.5 秒内校验工作区生成的 `.tla`/`.cfg` 指纹与入库 `proofs.lock.json` 100% 吻合（漏跑本地验证直接秒挂），随后读取 `--base-ref origin/main` 的历史 `proofs.lock.json`（及 Git 变更的 Actor 集合）展开交互依赖图，**仅对本次 PR 中行为真发生变化的模型子集在 CI 容器中真实重跑一次 TLC**，既杜绝手工伪造指纹，又避免全量空跑。
3. **TLA+ 端联合环境集合判空的零 ABA 世代归约**：
   - 生产 Go 代码中 `ProbeNonce`、`LatestEpoch`、`DrainEpoch` 等 `uint64` 字段只增不减；
   - 在 `gen_tla.go` 生成的 `.tla` 中，探测信道 `probes` 与消息信道 `network` 在消费时移除对应报文，限定单 Worker 在途未消费探测上界 `MaxInFlightProbes = 1`、`MaxNonce = 3`；**仅当 `state.worker_status[w] \in {"NONE", "HEALTHY"} /\ ~(\E p \in probes : p.worker = w)` 时**，TLA+ 将 `probe_nonce[w]` 归约为 `0`（同理仅当 `drain_phase = "IDLE" /\ ~(\E r \in reminders : r.name = "drain-ttl")` 时将 `drain_epoch` 归约为 `0`），100% 杜绝伪 ABA 与 `TypeOK` 溢出。
4. **`--compose` 真实在途通道联合建模**：
   - `cmd/sofa-spec-gen --compose` 将跨组件 `Effects` RPC 建模为两步请求/响应在途通道（而非单步原子 `/\` 合取），真实保留“调度中心刚批出租约、响应回传途中机器瞬间 `DEAD`”以及“锁外 `ReleaseClaim` 瞬时失败落入 `PendingReleases` 重试”的完整并发交错，配合队首有序消费型 `outbox -> network -> AckOutbox` 闭环验证跨组件全局安全性与无泄漏活性。
