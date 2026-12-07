# 分片 124：`internal/specgen` 前端 AST 解析器、受限语法校验与中间表示（IR）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [model-driven-actor-codegen-design.md](./model-driven-actor-codegen-design.md) §3。
> **前置依赖**：`123`（依赖 `internal/actorspec` 的标记接口与原语定义）。

---

## 1. 目标与架构减负设计

本分片**专门负责编译器前端**：
1. 使用 `golang.org/x/tools/go/packages` 加载任意规格文件，做完 **`[SPEC001]`–`[SPEC007]` 全部静态合法性校验**；
2. 将 Go AST 与指令注释（`//sofa:actor`、`//sofa:rpc`、`//tla:model_set`、`//tla:bound`）降维翻译成强类型中间表示 **`ActorSpecIR`**（定义在 `internal/specgen/ir.go`），使后续分片 `125`（生成 Go）与 `126`（生成 TLA+）完全无需触碰 `go/types`；
3. 提供 `cmd/sofa-spec-gen --spec <file> --check` 静态检查模式。

---

## 2. 精确文件清单

| 操作 | 相对路径 | 包名 | 职责说明 |
| :---: | :--- | :--- | :--- |
| Create | `internal/specgen/ir.go` | `specgen` | 定义完整中间表示结构体（`ActorSpecIR`、`ModelSetIR`、`ModelBoundIR`、`RPCBindingIR`、`CtrlFieldIR`、`ActionIR`、`StageIR`、`RangeStmtIR`、`ExprIR`） |
| Create | `internal/specgen/parser.go` | `specgen` | 使用 `packages.Load` 解析指令注释、结构体 `tla:"..."` Tag、`Domain`/`Effects` 接口签名与顶层函数 |
| Create | `internal/specgen/validate.go` | `specgen` | 实现 `[SPEC001]`–`[SPEC007]` 七条静态校验规则（报错精确到 `file:line:col`） |
| Create | `internal/specgen/parser_validate_test.go` | `specgen_test` | 覆盖合法规格 IR 快照断言与全部七类非法规格编译期精准拦截单测 |
| Create | `cmd/sofa-spec-gen/main.go` | `main` | CLI 骨架：解析 `--spec`、`--check`（预留 `--go-out`、`--tla-out`、`--compose` 参数） |

---

## 3. 保姆级实现细则

### 3.1 `packages.Config` 固定加载参数

在 `parser.go` 中加载规格包时必须开启：
```go
cfg := &packages.Config{
    Mode: packages.NeedName |
        packages.NeedFiles |
        packages.NeedCompiledGoFiles |
        packages.NeedImports |
        packages.NeedTypes |
        packages.NeedTypesSizes |
        packages.NeedSyntax |
        packages.NeedTypesInfo,
    Dir: workDir,
}
```
若 `pkg.Errors` 非空，直接格式化第一个 Go 编译错误退出。

### 3.2 指令注释解析规则（解决指针签名、方法名误剥离与模型小常数隔离！）

1. **`//sofa:rpc` 方法绑定指令（必填于每个 `On<Name>` 与 `Query_<Name>` 上方）**：
   - 格式：`//sofa:rpc method=<ExportedName> req=<GoType> resp=<GoType> [coalesced_resp=<HelperFuncName>] [retry_reminder=<RemName>]`
   - 作用：
     - **严禁机械剥离 `"On"` 前缀推导导出方法名**！例如 `OnWorkerDead` 绑定 `method=OnWorkerDead`，生成代码导出的方法名就是精确的 `OnWorkerDead`；而 `OnEnqueueCandidate` 绑定 `method=EnqueueCandidate`；
     - 精确携带生产环境的指针入参与指针出参类型（如 `req=*EnqueueCandidateReq resp=*EnqueueCandidateResp`、`Query_GetState` 的 `req=*GetMergeStateReq resp=*GetMergeStateResp`）；
     - 对 `s.SingleFlight()` 动作，通过 `coalesced_resp=coalescedTryDispatchResp` 指定重入合并时的非零返回值构造函数（使 `MergeActor.TryDispatch` 重入时精确返回 `&TryDispatchResp{Dispatched: true}, nil`）。
2. **`//tla:bound <BoundName> = <PositiveInt>` 模型专用上界指令**：
   - 存入 `ActorSpecIR.ModelBounds`（仅由分片 `126` 的 `gen_tla.go` 消费！）；
   - 不在规格 Go 代码中声明为 Go `const`，更不允许出现在 Go 逻辑判断中（见 `[SPEC007]`）。
3. **`Domain` 与 `Effects` 接口识别**：
   - 统一使用 `types.Implements(paramType, domainMarker)` 与 `types.Implements(paramType, effectsMarker)` 识别，严禁靠参数名硬猜。
4. **`*Ctrl` 结构体 `tla:"..."` Tag 括号感知切分**：
   - 编写 `splitTLATag(raw string) (map[string]string, error)`，维护花括号 `{}` 与方括号 `[]` 深度 `depth`，仅在 `depth == 0` 处按逗号 `,` 切分键值对！

### 3.3 七条硬核静态校验规则（`validate.go` 逐条实现）

所有错误格式统一为 `%s:%d:%d: [SPEC00X] <message>`：

1. **`[SPEC001]` 受限 AST 节点白名单与单层有界 `for ... range` 放行**：
   - **严禁出现**：三段式/无限 `*ast.ForStmt`（`for {}` / `for i := 0; ...`）、`*ast.GoStmt`、`*ast.DeferStmt`、`*ast.FuncLit`（闭包）、`*ast.SendStmt`、`*ast.SelectStmt`、`*ast.BranchStmt`（`goto`/`break`/`continue`）。
   - **受限有界 `*ast.RangeStmt` 放行规则**（专门用于批量清租约、批量撤单）：
     - `RangeStmt.X` **必须**直接是 `ctrl.<MapField>` 或 `ctrl.<SeqField>`；
     - **严禁嵌套 `RangeStmt`**（循环体内不得再含 `RangeStmt`），循环体内不得调用 `Effects` 慢接口（仅允许条件判断、修改 `ctrl` 容器字段、`s.Emit` 与纯 `Domain` 辅助）；违者报 `[SPEC001]`。
2. **`[SPEC002]` `s.Require(...)` 与 `s.BranchRequire(...)` 位置约束**：
   - `s.Require(...)` 必须位于函数顶层且早于一切状态修改、`Domain` 调用与 `Effects` 调用；`s.BranchRequire(...)` 仅允许位于 `switch` 的 `case` 分支最开头。
3. **`[SPEC003]` `switch actorspec.Eval[TOut](...)` 枚举 100% 完备性检查**：
   - `case` 子句必须 100% 覆盖同包 `TOut` 定义的全部枚举常量，且**严禁在规格 `switch` 中写 `default:`** 跳过分支，漏任何一个常量立即报错列出缺失项。
4. **`[SPEC004]` `Effects` 切点与 `s.SingleFlight()` 约束**：
   - 若函数在调用 `Effects` 方法之后仍读取/修改 `ctrl`、调用 `Domain`、调用第二个 `Effects` 或调度 Reminder，函数首行必须声明 `s.SingleFlight()`；未声明 `s.SingleFlight()` 的普通命令仅允许在所有状态落盘动作结束后的函数最末尾执行不改变 `ctrl` 的尾调用（若尾调用失败需记账重试，则通过返回值在单步辅助分支记录或交由后台动作处理）。
5. **`[SPEC005]` 跨 `Effects` 切点的过期 `ctrl` 快照逃逸拦截（配 `actorspec.PinID`）**：
   - 切点前直接从 `ctrl.<Field>` 赋给局部变量的表达式标记为 `taintedCtrlSnapshot`（**唯一例外**：显式包裹了 `actorspec.PinID(...)` 提取的不变业务主键 ID 如 `ticketID := actorspec.PinID(actorspec.SeqHead(ctrl.Queue))` 不打污点标记）；
   - 跨过任意 `Effects` 调用切点后引用 `taintedCtrlSnapshot` 变量立即报 `[SPEC005]`！
6. **`[SPEC006]` 禁止 `SingleFlight` 内 `Effects` 同步回调本 Actor 自身（防 `daprd` 非重入自死锁！）**：
   - 检查 `Effects` 接口方法上的目标注释（如 `//tla:rpc target=<ActorName>.<Method>`）：若 `<ActorName>` 等于当前规格自身的 `ActorSpecIR.Name`，立即报错：
     `[SPEC006] Effects method %q targets the owning actor %q synchronously inside SingleFlight, which deadlocks non-reentrant daprd turn locks; use s.WakeSelf instead`。
7. **`[SPEC007]` 严禁业务守卫引用模型专用有界常数（防生产环境阈值熔断！）**：
   - 检查所有表达式中的标识符：凡名称命中 `//tla:bound` 定义的模型上界名称（或任何名字以 `MaxEpoch`/`MaxNonce`/`MaxDrainEpoch`/`MaxQueue` 命名的模型边界符号出现在 `s.Require` / `s.BranchRequire` / `if` 中），立即报错：
     `[SPEC007] model bound %q must only appear in struct tla tags or //tla:bound directives, never in executable Go guards`！

---

## 4. 必测 TDD 用例与验收门禁命令

1. `TestParser_ValidDirectivesBoundedRangeAndSingleFlight`：验证 `//sofa:rpc`（含 `OnWorkerDead` 不丢 `"On"`）、`//tla:bound`、括号内含逗号的 `tla` Tag、单层 `for k, v := range ctrl.Leases` 解析出的 `ActorSpecIR` 100% 准确。
2. `TestValidate_InfiniteLoopAndNestedRangeRejected`：`for {}` 与嵌套 `range` 均报 `[SPEC001]`。
3. `TestValidate_NonExhaustiveOutcomeSwitchRejected`：漏枚举常量或写 `default:` 报 `[SPEC003]`。
4. `TestValidate_MidEffectsWithoutSingleFlightAndStaleSnapshotRejected`：分别覆盖 `[SPEC004]` 与 `[SPEC005]`（同时验证 `actorspec.PinID` 放行）。
5. `TestValidate_SelfCallbackEffectRejected`：覆盖 `[SPEC006]`。
6. `TestValidate_ModelBoundInGuardRejected`：在 `BranchRequire` 中写模型上界触发 `[SPEC007]`。

```powershell
gofmt -w ./internal/specgen ./cmd/sofa-spec-gen
go vet ./internal/specgen/... ./cmd/sofa-spec-gen/...
go test -v ./internal/specgen/... ./cmd/sofa-spec-gen/... -count=1
go test ./... -count=1
```
