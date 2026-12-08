# 分片 129b：Track A 编译器完备性扩充 —— 写操作富 DTO 透传、`Eval(eff.M(...))`、`kind=Set` + `SetPeek`、`DispatchReminder` 与 `internal/actor/gen/<name>` 发现支持

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [model-driven-actor-codegen-design.md](./model-driven-actor-codegen-design.md) §1–§5。
> **前置依赖**：`124`–`126`、`129`（现有 `internal/actorspec`、`internal/specgen` 与 `cmd/sofa-spec-gen`）。

---

## 1. 背景与唯一目标（严格隔离业务 Actor）

分片 `127`–`129` 已验证了模型驱动双端编译与跨 Actor `--compose` 联合 TLC 检验闭环，但受限于编译器 `internal/specgen` 的 4 项原语缺口，`contracts/actors/merge_spec.go` 当时被标为 `//sofa:compose_only`，`ProcessRegistryActor` 的生成代码也停留在未接线的影子包 `internal/actor/process`。

**本分片的唯一目标**：**零改动任何线上业务 Actor（`internal/actor/*` 业务代码一行不动）**，仅对 `internal/actorspec`、`internal/specgen` 与 `cmd/sofa-spec-gen` 做 5 项最小正交扩充，为分片 `129c`（`MergeActor` 生成版上线）与分片 `129d`（`ProcessRegistryActor` 生成版合流上线）扫清全部编译器障碍：

1. **打通 `Domain` 写操作的富业务返回值透传（`actorspec.DomainResp[TResp]()`）**：
   - 修复 `internal/specgen/gen_go.go` 的 `renderDomainMutation`（原第 `1605` 行硬编码 `binds = append(binds, "_", errVar)` 丢弃业务返回值的问题），改为绑定 `sfResp<N>`；
   - 在 `internal/actorspec/markers.go` 新增编译期占位原语 `func DomainResp[TResp any]() TResp { var z TResp; return z }`；
   - 当规格动作的 `return` 语句使用 `return actorspec.DomainResp[*EnqueueCandidateResp]()` 时：
     - **Go 后端**：直接发射 `return sfResp<N>, nil`（若同一分支内经历多次 `Domain` 调用，取最近一次绑定的 `sfResp<N>`；若当前分支未执行任何 `Domain` 写调用就调用 `DomainResp`，编译器静态报错拒绝生成）；
     - **TLA+ 后端**：`StageReturn` 原生视为空操作（TLA+ 不建模 RPC 返回体 DTO），保持零状态膨胀。
2. **原生支持锁外 `Effects` 调用的结果绑定与穷举分支（`actorspec.Eval[TOut](eff.M(...))`）**：
   - 校验器 `internal/specgen/validate.go`（`[SPEC003]`、`[SPEC004]`、`[SPEC005]`）：识别 `actorspec.Eval[TOut](eff.<Method>(...))` 既是 `Effects` 锁外切点（强制要求动作首行声明 `s.SingleFlight()`，切点后禁止读取切点前未 `PinID` 的 `ctrl` 快照），又是受 `[SPEC003]` 约束的有限枚举求值（后续 `switch` 必须 100% 穷举 `TOut` 的全部常量且禁用 `default:`）；
   - **Go 后端（`gen_go.go`）**：识别 `outcome := actorspec.Eval[TOut](eff.M(...))`（或直接 `switch actorspec.Eval[TOut](eff.M(...))`），在 `emitCut()` 落盘并释放 `a.turnMu` 后，在当前栈帧调用 `a.fx.M(ctx, ...)`（支持 `(TOut, error)` 双返回签名，若 `err != nil` 直接返回零值与 `err`；兼容单返回 `TOut` 签名），随后 `emitReload()` 重新加锁读取最新 `PersistedEnvelope`，再进入 `switch` 各分支的 `s.BranchRequire` 防火墙与状态变更；
   - **TLA+ 后端（`gen_tla.go`）**：将 `actorspec.Eval[TOut](eff.M(...))` 翻译为切点后的枚举非确定性析取分支（遍历 `TOut` 的所有枚举常量生成子路径），与 `Eval[TOut](dom.M(...))` 完全同构，彻底消除 `identifier "outcome" is not bound in the TLA+ model`。
3. **单兵 TLA+ 后端原生支持无序有限集合 `tla:"kind=Set, elem=<Set>"` 与取元素原语 `actorspec.SetPeek`**：
   - 在 `internal/actorspec/markers.go` 新增 `func SetPeek[T cmp.Ordered](set []T) T`（Go 端对有序去重切片返回 `set[0]`，空切片返回零值）；
   - **校验器（`validate.go`）**：
     - 识别 `tla:"kind=Set, elem=<ModelSet>"` 的 `[]string` 控制态字段为集合容器（无须强制声明序列专用的 `//tla:bound Max<Field>` 长度上界，因为幂等子集 `SUBSET <ModelSet>` 天然有界且无重复越界风险；若显式声明了 `Max<Field>` 亦兼容）；
     - `pinnedSnapshot` / `[SPEC005]` 支持 `claim := actorspec.PinID(actorspec.SetPeek(ctrl.PendingReleases))` 跨 `Effects` 切点安全钉住待释放元素 ID；
   - **Go 后端（`gen_go.go`）**：`SetAdd` / `SetDel` 继续复用 `actorrt` 排序去重切片链式写入 `nextCtrl`；`SetPeek(ctrl.F)` 编译为确定性读取首元素辅助调用；
   - **TLA+ 后端（`gen_tla.go`）**：
     - `resolveCtrl` 识别 `attrs["kind"] == "Set"`（大小写不敏感兼容 `"Set"` / `"set"`）时设置 `c.Kind = "Set"`，在 `TypeOK` 中生成 `state.<field> \in SUBSET <ElemSet>`，在 `Init` 中生成 `{}`；
     - `applyContainerOp` 实现 `OpSetAdd`（`cur \cup {val}`）与 `OpSetDel`（`cur \ {val}`），`SetHas(ctrl.F, x)` 翻译为 `(x \in cur)`，`SetLen(ctrl.F)` 翻译为 `Cardinality(cur)`；
     - `actorspec.SetPeek(ctrl.F)` 在赋值绑定（如 `x := actorspec.PinID(actorspec.SetPeek(ctrl.PendingReleases))`）中引入存在量词绑定 `sc.binders.bind(varName, c.ElemSet)` 并自动追加前置守卫 `(varName \in cur)`（配合动作顶层 `s.Require(actorspec.SetLen(ctrl.PendingReleases) > 0)`，在 TLC 中以 Sound Over-Approximation 覆盖任意待释放元素的单步外部 I/O 冲刷）。
4. **标准化的 `DispatchReminder` 多路路由生成**：
   - 当 Actor 规格中存在一个或多个带 `//sofa:rpc ... reminder=<reminder-name>` 绑定的动作时，`gen_go.go` 自动在 `*_actor.gen.go` 中生成标准分发方法：
     ```go
     func (a *<ActorType>) DispatchReminder(ctx context.Context, reminderName string, raw []byte) (bool, error)
     ```
     按精确 `reminderName` 路由至对应生成的导出方法（若请求结构体含 `Epoch uint64` 且 `raw` 可解码 `actorrt.ReminderEnvelope` 则填入 `Epoch`，无参或指针空请求自动构造零值指针 `&Req{}` 调用），命中返回 `(true, err)`，未命中任何规格声明的 `reminder` 返回 `(false, nil)`（便于手写适配层 `ReminderCall` 仅用数行代码桥接 Dapr Reminder 与 `FlushHeadOutbox`）。
5. **`cmd/sofa-spec-gen` 支持 `internal/actor/gen/<name>` 渐进式双轨包目录自动发现**：
   - 更新 `cmd/sofa-spec-gen/main.go` 的 `resolveActorGoPackage`：除扫描 `internal/actor/<entry>` 外，同步扫描 `internal/actor/gen/<entry>`！当某规格生成代码落入 `internal/actor/gen/merge`（`package merge`）或 `internal/actor/gen/registry`（`package registry`）而老手写包 `internal/actor/merge` / `internal/actor/registry` 不含 `*.gen.go` 时，`sofa-spec-gen --verify --check-lock` 能零歧义精准定位到 `internal/actor/gen/<name>` 执行手改漂移校验与指纹账本记录。
   - **同时确认 `hookspurity` 路径覆盖**：`tools/linters/hookspurity/analyzer.go` 的 `isTargetDomainPkg` 采用 `strings.Contains(path, "/internal/actor/") && strings.HasSuffix(path, "/domain")`，天然覆盖 `internal/actor/gen/<name>/domain`，本分片需补充一条单测显式锁定该保证。

---

## 2. 精确修改文件清单（零业务 Actor 改动）

| 操作 | 相对路径 | 职责说明 |
| :---: | :--- | :--- |
| Modify | `internal/actorspec/markers.go`、`markers_test.go` | 新增 `DomainResp[TResp any]() TResp` 与 `SetPeek[T cmp.Ordered](set []T) T` 及单测 |
| Modify | `internal/actorrt/envelope.go`（或容器辅助文件） | 补齐 `SetPeek[T cmp.Ordered](set []T) T` 运行时纯函数供生成代码调用（若需） |
| Modify | `internal/specgen/ir.go`、`parser.go`、`validate.go` | 解析并校验 `DomainResp`、`Eval[TOut](eff.M(...))`、`kind=Set`、`SetPeek` |
| Modify | `internal/specgen/gen_go.go` | `sfResp<N>` 绑定与 `DomainResp` 返回发射、`Eval(eff.M(...))` `(TOut, error)` 切点生成、`SetPeek` 生成、`DispatchReminder` 生成 |
| Modify | `internal/specgen/gen_tla.go` | `Eval(eff.M(...))` 非确定性分支、`kind=Set`（`SUBSET` / `\cup` / `\` / `Cardinality` / `\in`）与 `SetPeek` 存在量词绑定 |
| Modify | `cmd/sofa-spec-gen/main.go`（及测试） | `resolveActorGoPackage` 扩展扫描 `internal/actor/gen/*` |
| Modify | `internal/specgen/*_test.go`、`tools/linters/hookspurity/analyzer_test.go` | 覆盖全部 5 项能力的正反例编译器单测、`gen/foo/domain` 纯度扫描单测，以及 `kind=Set` + `Eval(eff)` + `SetPeek` 的容器化 TLC 负向变异对照测试（`//go:build formal`） |

---

## 3. 强制验收门禁命令

```powershell
# 1. 格式与静态检查
gofmt -w ./internal/actorspec ./internal/actorrt ./internal/specgen ./cmd/sofa-spec-gen ./tools/linters/hookspurity
go vet ./...

# 2. 编译器、纯度检查器与全仓 Tier 1 单测（含竞态检测）
go test -v -race ./internal/actorspec/... ./internal/actorrt/... ./internal/specgen/... ./cmd/sofa-spec-gen/... ./tools/linters/hookspurity/... -count=1
go test ./... -count=1

# 3. 存量形式化模型零破坏校验（若有容器环境则跑完整 TLC + 负向对照测试）
go run ./cmd/sofa-spec-gen --spec contracts/actors/registry_spec.go --check
./scripts/verify-tla.ps1
```
