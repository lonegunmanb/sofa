# 分片 144：`action` 与轮询型 `trap`（`probe` / `github_pr`）的 `tolerations` HCL Schema、运行期动态求值与语言契约文档同步

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [worker-taints-tolerations-and-lifecycle-events-design.md](./worker-taints-tolerations-and-lifecycle-events-design.md) §2.1、§2.2。
> **前置依赖**：`143`（`internal/spec/taints.go` 的 `EvalTolerationsValue` 与 `NormalizeTaintSet` 原语）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：
  1. 为全部 3 类落 Worker 执行的 **`action "<type>" "<name>"`**（`git_push`、`github_pr`、`tool`）支持可选顶层属性 `tolerations = [...]`（禁止写在 `action "tool"` 的嵌套 `config {}` 块内）；
  2. 为落 Worker 执行的 2 类轮询型 **`trap "<type>" "<name>"`**（**`trap "probe"`** 与 **`trap "github_pr"`**）支持可选属性 `tolerations = [...]`；
  3. **显式拒绝**纯控制面执行、永不调度至 Worker 的 **`trap "human"`** 与 **`trap "timer"`** 声明 `tolerations`（Plan 期返回可读诊断错误）；
  4. **完整支持引用上游节点、`caller`（如 `caller.result`）及同链前序 `action.*` 运行期输出**：在 `ActionConfig` 与 `TrapConfig` 中保存 `Tolerations []string` + `TolerationsExpr string`，通过 `planner/export.go` 导出至 `.sofaplan`，并在 `internal/applyeval/after.go` 新增 `EvalAfterActionTolerations` 与 `EvalPollTrapTolerations` 动态求值辅助函数；
  5. 同步更新冻结语言契约文档 `docs/hcl-contract.md`，记录 `worker`、`dynamic_worker`/`serialized_worker` 元素、`merge`、`action` 与 `trap`（`probe`/`github_pr`）的 `tolerations` 语法及子集准入规则。
- **严禁触碰的禁区**：
  - **严禁**在本分片修改任何 `internal/actor/*`、`internal/server/*`、`internal/cli/*` 或 `web/*`（Actor 派发接线在分片 `146` 独立完成）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/action/spec/schema.go`、`tool_action.go`、`schema_test.go` | **仅**在 `actionSharedAttributes` 加入 `"tolerations"`（**严禁**加入 `forbiddenToolArguments`，否则会误杀 `git_push` 与 `github_pr`！）；`tool_action.go` 在 `config {}` 出现未声明的 `"tolerations"` 字段时附友好提示；`ActionConfig` 新增 `Tolerations []string` 与 `TolerationsExpr string`（`Clone()` 同步） |
| Modify | `internal/trap/spec/schema.go`、`probe.go`、`github_pr.go`、`schema_test.go` | `knownTrapAttributes`、`probeAttributes`、`githubPRAttributes` 加入 `"tolerations"`；在 `schema.go:validateTrapSurface` 中对 `trap "human"` 与 `trap "timer"` 统一返回明确拒绝文案（无需改动 `human.go`/`timer.go`）；`TrapConfig` 新增 `Tolerations []string` 与 `TolerationsExpr string` |
| Modify | `internal/planner/export.go`、`action_test.go`、`trap_test.go` | `encodeActionConfig` 与 `encodeTrapConfig` 导出 `"tolerations"` 与 `"tolerations_expr"` |
| Modify | `internal/applyeval/after.go`、`after_test.go` | 新增 `EvalAfterActionTolerations` 与 `EvalPollTrapTolerations`：注入 `caller`、同链已完成 `predecessors` 及 `each` 上下文求值 `tolerations_expr` 并校验返回归一化 `[]string` |
| Modify | `docs/hcl-contract.md` | 补充任务块 `tolerations` 属性规范、禁止在 `sandbox`/`dynamic_worker` 外层/`trap "human"`/`trap "timer"` 声明的边界说明 |

---

## 3. 保姆级 TDD 执行步骤

### Step 1（Red）：编写失败单元测试

1. **`internal/action/spec/schema_test.go`**：
   - `action "git_push" "p"`、`action "github_pr" "pr"`、`action "tool" "t"` 均支持静态 `tolerations = ["upgrading", "canary"]` 以及含 `caller.result` / `var.*` / 上游 `worker.x.result` 的未知表达式，Plan 期准确记录 `Tolerations` 与 `TolerationsExpr`；
   - `action "tool" "t"` 在 `config { tolerations = [...] }` 内部误写 `tolerations`（且绑定的自定义工具 `InputType` 未声明同名参数）时，被 `validateToolActionConfig` 按工具 `InputType` 拦截报错（并提示移至 `action` 块顶层），而若自定义工具显式拥有名为 `tolerations` 的业务入参则正常放行；
   - 静态非法 token（如 `tolerations = ["has space"]`）在 Plan 期直接报错。
2. **`internal/trap/spec/schema_test.go`**：
   - `trap "probe" "ci"` 与 `trap "github_pr" "pr_gate"` 支持静态与含 `caller` / 上游输出的动态 `tolerations`；
   - **`trap "human" "approve"` 与 `trap "timer" "cooldown"`** 声明 `tolerations = ["canary"]` 时，Plan 期必须失败且错误信息包含 `"tolerations"` 与 `"human"` / `"timer"`（指明控制面陷阱不调度至 Worker）。
3. **`internal/applyeval/after_test.go`**：
   - 构造 `after = [action.tool.decide_target, action.git_push.push_branch, trap.probe.smoke]`：
     - `action.git_push.push_branch` 声明 `tolerations = action.tool.decide_target.target_taints`（引用同链前一步 `action` 的运行期输出！）；
     - `trap.probe.smoke` 声明 `tolerations = jsondecode(caller.result).probe_tolerations`（引用宿主 `caller.result`！）；
     - 断言 `EvalAfterActionTolerations` 与 `EvalPollTrapTolerations` 均能精确求值、去重升序返回 `[]string`，且当运行期输出含非法污点字符时返回校验错误。

运行红灯验证：
```powershell
go test ./internal/action/spec/... ./internal/trap/spec/... ./internal/planner/... ./internal/applyeval/... -count=1
```

---

### Step 2（Green）：实现 Schema、Plan 导出与 `applyeval` 求值

1. **`internal/action/spec/schema.go` & `tool_action.go`**：
   - `actionSharedAttributes`（`schema.go:93`）增加 `"tolerations": {}`（**切勿修改 `forbiddenToolArguments`**，因 `schema.go:202` 在 `actionType != TypeTool` 时拒绝该切片内的属性！）；在 `tool_action.go:100` `validateToolActionConfig` 报 `unsupported attribute "tolerations"` 时追加 `" (move tolerations to the top level of the action block)"`；
   - `decodeAction` 中读取可选 `"tolerations"` 属性：保存 `cfg.TolerationsExpr = attr.ExprString()`，在绑定了 `caller = CallerPlaceholder()` 的子 `EvalContext` 下求值并调用 `corespec.EvalTolerationsValue(val, scope, true)`，若 `known` 则填入 `cfg.Tolerations`。
2. **`internal/trap/spec`**：
   - 在 `schema.go` 的 `knownTrapAttributes`、`probeAttributes`、`githubPRAttributes` 中加入 `"tolerations"`；在 `probe.go` 与 `github_pr.go` 解码时绑定 `caller = actionspec.CallerPlaceholder()` 求值 `corespec.EvalTolerationsValue(val, scope, true)` 写入 `TrapConfig.{Tolerations, TolerationsExpr}`；
   - 直接在 `schema.go:validateTrapSurface`（第 `352` 行分支前）拦截 `(trapType == TypeHuman || trapType == TypeTimer) && attribute == "tolerations"`，统一返回：`fmt.Errorf("unsupported argument \"tolerations\" in trap %q block: %s traps run on the control plane without scheduling onto a worker", trapType, trapType)`（避免 `validateTrapSurface` 提前报通用错误导致 `human.go`/`timer.go` 不可达）。
3. **`internal/planner/export.go` & `internal/applyeval/after.go`**：
   - `encodeActionConfig` 与 `encodeTrapConfig` 均输出 `"tolerations": stringListVal(cfg.Tolerations)` 与 `"tolerations_expr": cty.StringVal(cfg.TolerationsExpr)`；
   - `internal/applyeval/after.go` 新增：
     ```go
     func EvalAfterActionTolerations(
         baseCtx *hcl.EvalContext,
         currentPlan *plan.Plan,
         step AfterStepSpec,
         caller CallerState,
         predecessors []AfterStepOutput,
     ) ([]string, error)
     ```
     以及对应的 `EvalPollTrapTolerations(...) ([]string, error)`：当节点 `tolerations_expr` 为空时直接返回静态 `tolerations`；非空时在注入了 `caller`、`predecessors` 与节点 `each` 的 `EvalContext` 下解析求值并调用 `corespec.EvalTolerationsValue(val, step.Address, false)`（强制 `allowUnknown = false`）。
4. **`docs/hcl-contract.md`**：同步补充各任务块的 `tolerations` 字段说明与示例。

---

### Step 3（Verify）：全套验收命令

```powershell
gofmt -s -w internal/action/spec internal/trap/spec internal/planner internal/applyeval
go vet ./...
go test ./... -count=1
```
