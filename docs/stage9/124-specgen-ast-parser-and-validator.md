# 分片 124：`internal/specgen` 前端 AST 解析器、受限语法校验与中间表示（IR）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [model-driven-actor-codegen-design.md](./model-driven-actor-codegen-design.md) §3。
> **前置依赖**：`123`（依赖 `internal/actorspec` 的标记接口与原语定义）。

---

## 1. 目标与架构减负设计（为什么单独拆出本切片）

为了避免下游开发在同一个切片里混写复杂的 `go/types` 类型推导与字符串拼接代码生成，本分片**专门负责编译器前端**：
1. 使用 `golang.org/x/tools/go/packages` 加载任意规格文件，做完**全部静态合法性校验**；
2. 将 Go AST 降维翻译成干净、无 `ast.Node` 残留的强类型中间表示 **`ActorSpecIR`**（定义在 `internal/specgen/ir.go`），后续分片 `125`（生成 Go）与 `126`（生成 TLA+）只需消费 `ActorSpecIR`，无需再碰 `go/types`！
3. 提供 `cmd/sofa-spec-gen --spec <file> --check` 模式，仅执行解析与静态校验。

---

## 2. 精确文件清单

| 操作 | 相对路径 | 包名 | 职责说明 |
| :---: | :--- | :--- | :--- |
| Create | `internal/specgen/ir.go` | `specgen` | 定义完整中间表示结构体（`ActorSpecIR`、`ModelSetIR`、`ConstIR`、`CtrlFieldIR`、`OutcomeEnumIR`、`ActionIR`、`StageIR`、`BranchIR`、`StmtIR`、`ExprIR`） |
| Create | `internal/specgen/parser.go` | `specgen` | 使用 `packages.Load` 解析指令注释、结构体 `tla:"..."` Tag、`Domain`/`Effects` 接口签名与顶层函数 |
| Create | `internal/specgen/validate.go` | `specgen` | 实现受限 AST 白名单、`switch Eval` 枚举 100% 穷尽性、`s.SingleFlight()` 切点规则与跨切点快照逃逸报错（精确到 `file:line:col`） |
| Create | `internal/specgen/parser_validate_test.go` | `specgen_test` | 覆盖合法规格 IR 快照断言与全部 8 类非法规格编译期精准拦截单测 |
| Create | `cmd/sofa-spec-gen/main.go` | `main` | CLI 骨架：解析 `--spec`、`--check`（预留 `--go-out`、`--tla-out`、`--compose` 参数） |

---

## 3. 保姆级实现细则

### 3.1 `packages.Config` 固定加载参数（防类型信息缺失）

在 `parser.go` 中加载规格文件所在包时，必须开启以下 Mode 位：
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
若 `packages.Load` 返回的 `pkg.Errors` 非空，直接格式化第一个编译错误返回（天然复用 Go 编译器做基础语法与类型检查！）。

### 3.2 `Domain` 与 `Effects` 接口的 100% 精确识别算法（严禁靠参数名硬猜！）

1. 在 `pkg.Imports` 中找到 `"github.com/lonegunmanb/sofa/internal/actorspec"` 包对象 `specPkg`；
2. 取出两个标记接口底层类型：
   - `domainMarker := specPkg.Types.Scope().Lookup("Domain").Type().Underlying().(*types.Interface)`
   - `effectsMarker := specPkg.Types.Scope().Lookup("Effects").Type().Underlying().(*types.Interface)`
3. 对规格函数签名中的接口参数类型 `paramType`：
   - `types.Implements(paramType, domainMarker)` → 标记为 **`RoleDomain`（锁内同步纯计算）**；
   - `types.Implements(paramType, effectsMarker)` → 标记为 **`RoleEffects`（锁外慢速 I/O 切点）**；
   - 否则报编译期错误：`spec parameter %q (%s) must embed actorspec.Domain or actorspec.Effects`。

### 3.3 控制态结构体 `*Ctrl` 与 `tla:"..."` Tag 解析规则

`*Ctrl` 结构体的**每一个字段**都必须携带 `tla:"..."` Tag（使用 `reflect.StructTag(rawTag).Get("tla")` 提取后按 `,` 切分键值，注意括号/花括号 `{...}` 内的逗号不能切开！编写 20 行括号深度感知的 `splitTLATag` 函数）：
- 必填键：`domain=<TLA集合表达式>`、`init=<TLA初始值表达式>`；
- 当字段为有序序列（用于 `Seq*` 操作）时，必填附加键：`kind=seq,max_len=<正整数>`；
- 当字段为切片集合（用于 `Set*` 操作）时，默认 `kind=set`；
- 当字段为 `map[K]V` 时，默认 `kind=map`；
- 缺 `tla` Tag、`domain` 或 `init` 任一项时，直接携带字段 `file:line:col` 报错阻断！

### 3.4 五条硬核静态校验规则（`validate.go` 逐条实现）

所有错误格式统一为 `%s:%d:%d: [SPEC00X] <message>`（通过 `pkg.Fset.Position(node.Pos())` 获取精确行列号）：

1. **`[SPEC001]` 受限 AST 节点白名单**：
   - 规格函数体内**严禁出现**：`*ast.ForStmt`、`*ast.RangeStmt`、`*ast.GoStmt`、`*ast.DeferStmt`、`*ast.FuncLit`（闭包）、`*ast.SendStmt`、`*ast.SelectStmt`、`*ast.BranchStmt`（`goto`/`break`/`continue`）。仅允许顺序语句、`if/else`、`switch`、短变量声明 `:=`、赋值 `=`/`++`/`--`、`return` 以及对 `actorspec.*`、`Domain` 接口、`Effects` 接口的调用。
2. **`[SPEC002]` `s.Require(...)` 位置约束**：
   - `s.Require(...)` 必须出现在函数最顶层，且位于任何 `ctrl.*` 修改、`Domain` 调用或 `Effects` 调用之前；`s.BranchRequire(...)` 仅允许出现在 `switch` 的 `case` 分支最开头（在任何状态修改之前）。
3. **`[SPEC003]` `switch actorspec.Eval[TOut](...)` 枚举 100% 完备性检查（Exhaustiveness）**：
   - 当遇到 `switch` 的 Tag 为 `actorspec.Eval[TOut](...)`（或直接 `switch outcome` 且 `outcome` 类型为同包定义的命名整型/字符串枚举类型 `TOut`）时：
   - 遍历 `pkg.Types.Scope().Names()`，收集所有类型严格等于 `TOut` 的常量 `*types.Const` 集合 `allConsts`；
   - 对比 `switch` 所有 `case` 子句列出的常量集合 `coveredConsts`；
   - 若存在任意未覆盖常量 `missing`（且不允许在规格里用 `default:` 偷懒跳过枚举分支！），立即报错：
     `[SPEC003] non-exhaustive switch on %s: missing case(s) for [%s]`！
4. **`[SPEC004]` `Effects` 松锁切点与 `s.SingleFlight()` 约束**：
   - 当函数体内调用了 `Effects` 接口方法：
     - 若该调用之后还存在任何读取/修改 `ctrl`、`Domain` 调用、第二个 `Effects` 调用或 `ScheduleReminder`（即构成**多阶段跨锁协程**），则该函数首行**必须**调用 `s.SingleFlight()`！若未声明 `s.SingleFlight()`，立即报 `[SPEC004]` 错误。
     - 未声明 `s.SingleFlight()` 的普通命令动作（如 `CancelByRun`）仅允许在所有 `ctrl` 修改全部完成后的函数最末尾调用不依赖返回分支的尾补偿 `Effects`（或通过 `WakeSelf` 唤醒后台动作处理）。
5. **`[SPEC005]` 跨 `Effects` 切点的过期 `ctrl` 快照逃逸拦截（防并发脏读神技！）**：
   - 维护集合 `taintedVars map[types.Object]token.Pos`：
     - 在遇到 `Effects` 调用**之前**，任何右侧表达式直接读取了 `ctrl.<Field>`（**例外**：从 `SeqHead(ctrl.Queue)` 或 `req.<Field>` 提取的不变业务主键 ID 如 `ticketID string`，可通过显式辅助 `actorspec.PinID(expr)` 放行；直接缓存可变状态如 `oldEpoch := ctrl.Epoch` 或 `snapshot := *ctrl` 一律记入 `preCutCtrlVars`）；
     - 一旦跨过任意 `Effects` 调用切点，若后续语句引用了 `preCutCtrlVars` 中的局部变量，立即报 `[SPEC005] variable %q caches ctrl state across Effects unlock boundary at line %d; re-read ctrl.<Field> directly after unlock`！

---

## 4. 下游 Agent 防踩坑清单

1. **切分 `tla` Tag 时注意 TLA+ 集合字面量里的逗号**：例如 `tla:"domain=Workers \cup {\"none\"},init=\"none\""` 或 `tla:"domain={\"IDLE\", \"RESERVED\"},init=\"IDLE\""` —— 花括号 `{...}` 内部有逗号！写 `splitTLATag` 时必须维护 `braceDepth`，只有 `braceDepth == 0` 时的逗号才是键值对分隔符！
2. **并行赋值右值语义记录在 IR 中**：在同一原子阶段内写 `ctrl.A = ctrl.B; ctrl.B = ctrl.A` 或 `ctrl.Epoch = ctrl.Epoch + 1`，IR 中必须标记右侧读取绑定到本阶段入口快照 `prevCtrl`，以保证第 `125` 片的 Go 生成与第 `126` 片的 TLA+ `EXCEPT` 语义 100% 一致。

---

## 5. 必测 TDD 用例与验收门禁命令

1. `TestParser_ValidSingleStepAndSingleFlightSpecs`：解析包含 `Set*`、`Seq*`、`Map*`、`Eval` 分支与 `SingleFlight` + 双切点 `Effects` 的测试规格，断言生成的 `ActorSpecIR` 阶段切分（`Stages`）数量与字段 Tag 完全准确。
2. `TestValidate_MissingTLATagRejected`：缺 `tla` Tag 字段报 `[SPEC00X]` 及精确行号。
3. `TestValidate_ForbiddenASTLoopAndClosureRejected`：含 `for` 循环或 `func(){}` 报 `[SPEC001]`。
4. `TestValidate_NonExhaustiveOutcomeSwitchRejected`（核心必测）：3 个枚举常量只写 2 个 `case`（或试图写 `default:` 蒙混过关），断言报 `[SPEC003]` 并列出漏掉的常量名。
5. `TestValidate_MidFunctionEffectsWithoutSingleFlightRejected`：未标 `s.SingleFlight()` 却在 `Effects` 调用后继续改 `ctrl`，报 `[SPEC004]`。
6. `TestValidate_StaleCtrlSnapshotAcrossEffectsRejected`：`old := ctrl.Epoch` → `ext.Ping()` → `if old == 1` 报 `[SPEC005]`。

```powershell
gofmt -w ./internal/specgen ./cmd/sofa-spec-gen
go vet ./internal/specgen/... ./cmd/sofa-spec-gen/...
go test -v ./internal/specgen/... ./cmd/sofa-spec-gen/... -count=1
go test ./... -count=1
```
