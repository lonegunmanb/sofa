# 分片 129b：Track A 编译器与受控运行时完备性扩充 —— 多实例动态 ID、单调 Outbox 序号、富 DTO 透传、`Eval(eff)`、`kind=Set` + `SetPeek`、多 `PinID` 与 `gen/<name>` 发现

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [model-driven-actor-codegen-design.md](./model-driven-actor-codegen-design.md) §1–§5。
> **前置依赖**：`124`–`126`、`129`（现有 `internal/actorspec`、`internal/actorrt`、`internal/specgen` 与 `cmd/sofa-spec-gen`）。

---

## 1. 背景与唯一目标（严格隔离业务 Actor）

分片 `127`–`129` 已验证了模型驱动双端编译与跨 Actor `--compose` 联合 TLC 检验闭环，但受限于编译器 `internal/specgen` 与受控运行时 `internal/actorrt` 的若干实现缺口，`contracts/actors/merge_spec.go` 当时被标为 `//sofa:compose_only`，`ProcessRegistryActor` 的生成代码也停留在未接线的影子包 `internal/actor/process`。

**本分片的唯一目标**：**零改动任何线上业务 Actor（`internal/actor/{merge,registry,run,node,config,mcpjournal}` 业务代码一行不动）**，在 `internal/actorspec`、`internal/actorrt`、`internal/protocol`、`internal/specgen` 与 `cmd/sofa-spec-gen` 中一次性闭环以下 **8 项正交底层能力**，为分片 `129c`（`gen/merge` 上线）与分片 `129d`（`gen/registry` 上线）彻底扫清编译期、TLC 验证期与 Dapr 多实例运行期障碍：

### 1.1 受控运行时与 Outbox 基础修复（`internal/actorrt` + `internal/protocol` + `gen_go.go`）

1. **修复 Dapr 多实例无参工厂延迟 `SetID` 导致的 `ErrActorIDMismatch` 与定时器静默失效（零数据竞争）**：
   - **现状隐患**：Dapr `RegisterActorImplFactoryContext` 调用无参工厂时实例尚未被调用 `a.SetID(id)`（`a.ID() == ""`）；若 `actorrt.NewRuntime("", cfg)` 将 `r.actorID` 锁死为 `""`，后续写方法结尾执行 `FlushHeadOutbox(..., a.ID(), ...)` 会在 `boundActor` 因 `id != ""` 必现报 `actorrt.ErrActorIDMismatch`，且 `registerAckReminder` / `unregisterAckReminder` 因 `r.actorID == ""` 静默早退！
   - **精确方案（严禁在锁外 `boundActor` 无锁改写 `r.actorID` 引发 `-race` 竞争）**：
     - `actorrt.Config` 新增可选只读回调 `ActorIDFunc func() string`（生成代码或手写构造器传入 `a.ID`）；
     - `Runtime.resolveActorID(supplied string) (string, error)`：若构造期静态 `r.actorID != ""`，要求非空 `supplied == r.actorID` 并返回 `r.actorID`；若静态 `r.actorID == ""`，通过 `r.cfg.ActorIDFunc()` 读取 Dapr 已注入的当前实例 ID `liveID`（若非空 `supplied != ""` 且 `liveID != ""` 且 `supplied != liveID` 仍返回 `ErrActorIDMismatch`），并将解析出的 `effectiveID` 显式传给 `registerAckReminder(ctx, effectiveID)` 与 `unregisterAckReminder(ctx, effectiveID)`！
   - **标准导出 `AckOutbox` 方法与无 `RelayPublisher` 时的 `ClientProvider` 直调回退优先级**：
     - `gen_go.go` 为每个生成 Actor 自动生成导出方法：
       ```go
       func (a *<ActorType>) AckOutbox(ctx context.Context, req *protocol.AckOutboxReq) (*protocol.AckOutboxResp, error) {
           return a.rt.AckOutbox(ctx, &a.turnMu, a.GetStateManager(), a.ID(), default<CtrlType>(), *new(<DomainType>), req)
       }
       ```
       确保 `RelayBus` 投递结算在所有生成 Actor 上开箱即用；
     - **修复 `FlushHeadOutbox` 分支优先级（`internal/actorrt/runtime.go:183-199`）**：将 `case r.cfg.Fallback.DeliverOutbox != nil:` 置于 `case r.cfg.HasDaprClient:` **之前**！这样在只注入了 `ClientProvider` 而未注入 `RelayPublisher` 的跨包 Dapr 集成测试（如 `run_integration_test`、`node_integration_test`、`daemon_integration_test`）中，Actor 可将基于 `ClientProvider` 的 Dapr 直调投递函数注入 `Fallback.DeliverOutbox`，使回合尾与 `ReminderCall` 的 `FlushHeadOutbox` 真正完成通知投递并清出 Outbox，绝不会因 `HasDaprClient` 空返回而挂死。

2. **修复 `s.Emit` 使用 `len(nextOutbox)` 导致队首消费后 `MessageID` 回卷碰撞误删未发通知**：
   - **现状隐患**：`renderEmit` 原先硬编码 `MessageID: strconv.Itoa(len(nextOutbox))`。当 `"0"`、`"1"` 入队且 `"0"` 被 `AckOutbox` 移除后，下一条新通知会再次拿到 `"1"`；随后旧 `"1"` 的迟到/正常 Ack 会在 `actorrt.AckOutbox` 无 `break` 循环中把新旧两条 `"1"` 一并误删！
   - **精确方案**：
     - `protocol.OutboxEnvelope` 新增可选关联字段 `CorrelationID string`（`json:"correlation_id,omitempty"`）；
     - `actorrt.PersistedEnvelope[TCtrl, TDom]` 新增单调递增永不回卷的序号 `NextOutboxSeq uint64`（`json:"next_outbox_seq,omitempty"`）；
     - `gen_go.go` 在需要写 Outbox 的回合维护 `nextOutboxSeq := env0.NextOutboxSeq`，每次 `s.Emit(boundary, targetActor, targetID, targetMethod[, correlationID])` 先执行 `nextOutboxSeq++`，生成全局唯一 `MessageID: fmt.Sprintf("%s|%s|%d", a.Type(), a.ID(), nextOutboxSeq)`（若 `s.Emit` 传入了第 5 个参数则填入 `CorrelationID`，供 `TransformOutgoing` 在 `Domain` 中精确关联并动态序列化富载荷 JSON 到 `Payload`），并在 `saveEnvelope` 时一并原子持久化 `NextOutboxSeq: nextOutboxSeq`；
     - `actorrt.Runtime.AckOutbox` 在遍历 `env.Outbox` 匹配 `item.MessageID == req.MessageID` 时**至多移除第一条匹配项**（`if !cleared && item.MessageID == req.MessageID`），杜绝跨条目误删。

### 1.2 双端编译器核心原语扩充（`internal/actorspec` + `internal/specgen` + `cmd/sofa-spec-gen`）

3. **打通 `Domain` 写操作的富业务返回值透传（`actorspec.DomainResp[TResp]()`）与指针请求 `req == nil` 防 Panic 保护**：
   - 在 `internal/actorspec/markers.go` 新增编译期占位原语 `func DomainResp[TResp any]() TResp { var z TResp; return z }`；
   - 修复 `gen_go.go:renderDomainMutation`（原第 `1605` 行写死 `"_"` 丢弃返回值）：改为绑定 `sfResp<N>`；当规格 `return` 语句调用 `return actorspec.DomainResp[RespType]()` 时，Go 后端发射最近一次绑定的 `return sfResp<N>, nil`（若当前路径未调用过 `Domain` 写方法则编译期报错；TLA+ 后端对 `StageReturn` 保持空操作）；
   - **指针 `req` 空安全与业务错误哨兵边界**：
     - 当动作请求参数 `action.Req` 为指针类型（`*FooReq`）且动作体（如 `s.Require` 或参数表达式）直接解引用了 `req.<Field>` 时，`gen_go.go` 在加锁前或解引用前自动生成 `if req == nil { return nil, errors.New("<package>: request is nil") }` 防空指针 Panic；若动作体未直接访问 `req.<Field>`（如 `GetState(ctx, nil)`、`ListProcesses(ctx, nil)`、`TryDispatch(ctx, nil)` 或全交由 `DomainLogic` 处理），则原样放行 `nil` 指针传给 `a.logic.<Method>`，由 `DomainLogic` 决定允许 `nil` 或返回精确业务错误哨兵（注：`s.Require` 仅用于控制态前置不变量校验，需要返回精确错误哨兵如 `ErrWorkerNotFound`/`ErrWorkerDead` 的校验一律放在 `DomainLogic` 返回 `err`，`gen_go.go` 原样透传该 `err` 且零状态落盘！）。

4. **原生支持锁外 `Effects` 调用的结果绑定与穷举分支（`actorspec.Eval[TOut](eff.M(...))`）**：
   - 校验器 `validate.go`：识别 `actorspec.Eval[TOut](eff.M(...))` 既是 `Effects` 锁外切点（遵守 `[SPEC004]` 首行 `s.SingleFlight()`、`[SPEC005]` 禁跨切点读未 `PinID` 的旧 `ctrl` 快照、`[SPEC006]` 禁同步自回调），又是受 `[SPEC003]` 约束的枚举求值（`switch` 必须穷举 `TOut` 全部常量且禁 `default:`）；
   - **Go 后端（`gen_go.go`）**：在 `emitCut()` 落盘解锁后调用 `a.fx.M(ctx, ...)`（支持 `(TOut, error)` 双返回签名，`err != nil` 时返回零值与 `err`；兼容单返回 `TOut`），随后 `emitReload()` 重加锁加载最新信封，进入 `switch` 各分支执行 `s.BranchRequire` 防火墙与状态变更；
   - **TLA+ 后端（`gen_tla.go`）**：将切点后的 `Eval[TOut](eff.M(...))` 翻译为遍历 `TOut` 所有枚举常量的非确定性析取子路径，与 `Eval[TOut](dom.M(...))` 同构。

5. **单兵 TLA+ 后端支持无序集合 `tla:"kind=Set, elem=<Set>"` + `actorspec.SetPeek` + 多 `PinID` 与广义 `pinnedArgDomain`**：
   - `internal/actorspec/markers.go`（及 `internal/actorrt/envelope.go`）新增 `SetPeek[T cmp.Ordered](set []T) T`（Go 端对有序去重切片返回首元素 `set[0]`，空集返零值）；
   - `gen_tla.go`：
     - `resolveCtrl` 识别 `kind=Set`（兼容 `"Set"`/`"set"`）映射为 `SUBSET <ElemSet>`（`Init` 为 `{}`，无需强制声明序列专用的 `Max<Field>` 长度上界），`applyContainerOp` 实现 `OpSetAdd`（`cur \cup {val}`）与 `OpSetDel`（`cur \ {val}`），表达式翻译支持 `SetHas`（`\in`）与 `SetLen`（`Cardinality`）；
     - **支持单 `SingleFlight` 动作内多个 `PinID` 绑定**：将原先单一的 `sf_<act>_arg` 推广为按出现顺序索引的槽位列表（单 `PinID` 保持 `sf_<act>_arg`，多 `PinID` 生成 `sf_<act>_arg1`, `sf_<act>_arg2`, ...，并在 `Stage0`、`otherSFUnchanged`、`renderPath`、`TypeOK`、`Init` 中统一遍历该动作的所有 arg 槽位）；
     - **扩展 `pinnedArgDomain` 与 `Stage0` 存在量词渲染**：`pinnedArgDomain` 除 `ctrl.Seq[0]` 外，原生支持 `actorspec.SeqHead(ctrl.Queue)`、`actorspec.MapGet(ctrl.TicketClaims, ticketID)`、带有限值域的标量 `ctrl.InFlight` / `ctrl.InFlightClaim`（自动剔除 `"none"` 哨兵或取其枚举集），以及 `actorspec.SetPeek(ctrl.PendingReleases)`；当 `Stage0` 的 `pre` 阶段包含 `SetPeek(ctrl.F)` 时，在 `Stage0_<Method>` 中输出存在量词 `\E peekVar \in state.<f> :`（合取 `Cardinality(state.<f>) > 0`），确保 TLC 无未绑定标识符语法错误且穷举任意集合元素的冲刷交错！

6. **修复跨 `SingleFlight` 方法 `s.WakeSelf("OtherMethod", ...)` 的无总线同步回环 + 修复 `gen_tla.go` `Live_<Action>Progress` 硬绑首个 `Seq` 的假违例**：
   - **Go 端跨方法 `WakeSelf` 同步回环**：在 `gen_go.go` 中，`renderWakeSelf` 当目标方法就是**当前 `SingleFlight` 方法自身**时，置 `a.sfWake_<self> = true` 由同栈帧 `for` 循环继续跑并调 `a.publishWake`；当目标方法是**本 Actor 另一个 `SingleFlight` 方法**（例如 `OnTryDispatch` 占槽落盘 `"CLAIMED"` 后调 `s.WakeSelf("LaunchClaimed", ...)`，或调 `s.WakeSelf("SweepReleases", ...)`）时，若 `a.rt.Config().RelayPublisher != nil` 则走异步 `PublishWake`，**若 `RelayPublisher == nil`（无消息总线的同步模式 / 内存单测）则在释放 `a.turnMu` 后的尾钩子按方法名同步触发目标 `SingleFlight` 方法**，彻底杜绝同步单测下跨方法 `WakeSelf` 静默丢唤醒！
   - **TLA+ 端 `renderLiveness` 精准业务前件修复（严禁混入 `wakePrecondition`！）**：修复 `gen_tla.go:2026` 硬编码把所有 `SingleFlight` 动作的 `Live_<Action>Progress` 触发条件绑在第一个 `Seq` 字段（`Len(state.queue) > 0`）上的缺陷（否则当 `Queue` 非空但 `PendingReleases == {}` 时，`Live_SweepReleasesProgress` 100% 触发 TLC 假违例）。改为**仅以该 `SingleFlight` 动作自身的业务状态前置守卫 `preGuards`（若含 `SetPeek(ctrl.F)` 则合取集合非空条件 `Cardinality(state.<f>) > 0`；当 `preGuards` 为空时退回首个 `Seq` 非空或 `TRUE`）作为 `Live_<Action>Progress` 的蕴含前件，严禁将 `wakePrecondition`（`sf_<act>_wake = TRUE` 或 `reminders`）放进蕴含前件**——否则一旦某分支漏写 `s.WakeSelf`，饿死状态下前件恒为 `FALSE` 会使活性公式退化为空洞恒真（Vacuously True），导致负向对照门禁 `TestFormal_NegativeControlMissingWakeSelfCaughtByTLC` 失效！

7. **标准化的 `DispatchReminder` 多路路由生成**：
   - 为所有带 `//sofa:rpc ... reminder=<reminder-name>` 的动作在 `*_actor.gen.go` 中自动生成 `DispatchReminder(ctx context.Context, reminderName string, raw []byte) (bool, error)`，按 `reminderName` 精确路由至对应导出方法（自动处理 `actorrt.ReminderEnvelope` 的 `Epoch` 解码或零值指针请求 `&Req{}` 构造），手写 `ReminderCall` 仅需数行即可桥接全部业务定时器与 `FlushHeadOutbox`。

8. **`cmd/sofa-spec-gen` 支持 `internal/actor/gen/<name>` 双轨包目录自动发现**：
   - 扩展 `cmd/sofa-spec-gen/main.go` 的 `resolveActorGoPackage`：同时扫描 `internal/actor/<entry>` 与 `internal/actor/gen/<entry>`，使 `--verify --check-lock` 零歧义定位到 `internal/actor/gen/{merge,registry}` 执行 `*.gen.go` 漂移门禁；补充 `hookspurity` 单测锁定 `internal/actor/gen/<name>/domain` 纯度扫描覆盖。

---

## 2. 精确修改文件清单（零业务 Actor 改动）

| 操作 | 相对路径 | 职责说明 |
| :---: | :--- | :--- |
| Modify | `internal/protocol/handoff.go` | `OutboxEnvelope` 增加可选 `CorrelationID string` 字段 |
| Modify | `internal/actorrt/envelope.go`、`runtime.go`、`*_test.go` | `PersistedEnvelope.NextOutboxSeq`、`SetPeek`、`Config.ActorIDFunc` 动态多实例 ID 解析（无锁无竞争）、`AckOutbox` 单条精确清除 |
| Modify | `internal/actorspec/markers.go`、`markers_test.go` | 新增 `DomainResp[TResp any]() TResp`、`SetPeek[T cmp.Ordered](set []T) T` |
| Modify | `internal/specgen/ir.go`、`parser.go`、`validate.go` | 解析校验 `DomainResp`、`Eval[TOut](eff.M(...))`、`kind=Set`、`SetPeek`、5 参数 `s.Emit` |
| Modify | `internal/specgen/gen_go.go` | `ActorIDFunc: a.ID` 绑定、导出 `AckOutbox`、`NextOutboxSeq` + `CorrelationID` 生成、`sfResp<N>`/`DomainResp`、指针 `req == nil` 防护、`Eval(eff)` 切点、跨方法 `WakeSelf` 无总线同步回环、`DispatchReminder` |
| Modify | `internal/specgen/gen_tla.go` | `Eval(eff)` 分支、`kind=Set` + `SetPeek`（含 `Stage0` `\E` 量词）、多 `PinID` 参数槽、广义 `pinnedArgDomain`、`Live_<Action>Progress` 自身启用前件修复 |
| Modify | `cmd/sofa-spec-gen/main.go`（及测试） | `resolveActorGoPackage` 扩展扫描 `internal/actor/gen/*` |
| Modify | `internal/specgen/*_test.go`、`tools/linters/hookspurity/analyzer_test.go` | 覆盖全部 8 项能力的正反例单测、多实例延迟 `SetID` + Outbox 序号不碰撞单测、`gen/foo/domain` 纯度单测，以及 `kind=Set` + `Eval(eff)` + 多 `SingleFlight` 的容器化 TLC 正负向对照测试（`//go:build formal`） |

---

## 3. 强制验收门禁命令

```powershell
# 1. 格式与静态检查
gofmt -w ./internal/protocol ./internal/actorspec ./internal/actorrt ./internal/specgen ./cmd/sofa-spec-gen ./tools/linters/hookspurity
go vet ./...

# 2. 运行时、编译器、纯度检查器与全仓 Tier 1 单测（含 -race 竞态检测）
go test -v -race ./internal/protocol/... ./internal/actorspec/... ./internal/actorrt/... ./internal/specgen/... ./cmd/sofa-spec-gen/... ./tools/linters/hookspurity/... -count=1
go test ./... -count=1

# 3. 存量形式化模型零破坏校验（若有容器环境则跑完整 TLC + 负向对照测试）
go run ./cmd/sofa-spec-gen --spec contracts/actors/registry_spec.go --check
./scripts/verify-tla.ps1
```
