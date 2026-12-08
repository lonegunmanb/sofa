# 分片 143：污点/容忍度公共原语与 `worker` / `dynamic_worker` / `serialized_worker` / `merge` `tolerations` HCL Schema、运行期动态求值及 `diverge` 契约

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [worker-taints-tolerations-and-lifecycle-events-design.md](./worker-taints-tolerations-and-lifecycle-events-design.md) §1、§2.1、§2.2。
> **前置依赖**：无（纯领域 Schema、Plan 导出、`applyeval` 求值与 `diverge` 导出层，零 Actor / Runtime / HTTP 改动）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：
  1. 在 `internal/spec/taints.go` 提供全仓唯一事实源的污点/容忍度标识符校验与集合包含原语（`ValidateTaintToken`、`NormalizeTaintSet`、`ToleratesAll`、`EvalTolerationsValue`）；
  2. 为 **`worker "<name>"`**、**`dynamic_worker "<name>"` 与 `serialized_worker "<name>"` 的 `workers = [ { name = ..., tolerations = [...] } ]` 单元素对象**、以及 **`merge "<name>"`** 支持可选属性 `tolerations = [...]`（`set(string)` / `list(string)`，去重升序归一化）；
  3. **严格禁止**在外层 `dynamic_worker` 块、外层 `serialized_worker` 块或 `sandbox` 块上声明顶层 `tolerations` 属性（写了在 Plan 期直接报错拒绝）；
  4. **完整支持引用上游节点运行期输出**：Plan 期若表达式已全已知（或含已知非法元素）立即校验类型与 `ValidateTaintToken`，若含运行期未知值（如 `jsondecode(worker.upstream.result).tolerations` 或带类型未知 `[worker.upstream.result]`）则放行（`worker` 在 `decodeCore` 显式置 `*deferred = true` 生成 `DeferredExpression`，`merge` 持久化 `TolerationsExpr`），在 `internal/applyeval` 的 `EvalReadyWorker` / `EvalDynamicWorkerList` / `EvalSerializedWorkerList` / **`EvalMergeBase`**（及委托它的 `EvalReadyMerge`）中动态求值产出最终 `Tolerations []string`；
  5. 在 `internal/diverge`（`types.go` `selfAttributeNames`、`merge_eval.go` `fillWorkerSelf`/`buildSelfValue`、`export_hcl.go` `exportAttributeOrder` 与分片反向渲染）完整支持 `tolerations` 及 `self.tolerations` 导出、敏感值重导与覆盖编辑。
- **严禁触碰的禁区**：
  - **严禁**在本分片修改 `internal/action/*` 或 `internal/trap/*`（在分片 `144` 独立交付）；
  - **严禁**修改 `internal/sandbox/*`（`sandbox` 不设 `tolerations`）或任何 `internal/actor/*`、`internal/server/*`、`web/*`；
  - **严禁**重造 `golden` 的 `for_each` / `depends_on` / `variable` / `locals` 求值能力。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `internal/spec/taints.go` | `MaxTaintsPerEntity = 64`、`TaintTokenPattern`、`ValidateTaintToken`、`NormalizeTaintSet`、`ToleratesAll`、`EvalTolerationsValue`（支持 Plan 部分未知容忍与 Apply 全已知严检双模式） |
| Create | `internal/spec/taints_test.go` | 正则合法/非法边界、上限 `64`、去重排序、空集/真子集/等集/不交集 `ToleratesAll` 与 `cty.Value` 已知/未知解码表驱动单测 |
| Modify | `internal/worker/spec/schema.go`、`object_decode.go`、`json_codec.go` | `workerAttributes` 加入 `"tolerations"`，`Config` 新增 `Tolerations []string`（及 Plan 期 `TolerationsVal cty.Value` 兜底），`Clone()` 与 JSON 编解码同步；确认 `dynamic_worker`/`serialized_worker` 外层块属性白名单不加 `"tolerations"` |
| Modify | `internal/worker/spec/worker_test.go`、`dynamic_test.go`、`serialized_test.go` | 静态/变量/上游未知 `tolerations` 测试，以及外层 `dynamic_worker` / `serialized_worker` 写 `tolerations` 报错测试 |
| Modify | `internal/merge/spec/schema.go` | `mergeAttributes` 加入 `"tolerations"`，`mergespec.Config` 新增 `Tolerations []string`、`TolerationsVal cty.Value`、`TolerationsExpr string` |
| Modify | `internal/planner/export.go`、`merge_test.go`（或 `worker_test.go`） | `encodeWorkerConfig` 与 `encodeMergeConfig` 导出 `tolerations` / `tolerations_expr` |
| Modify | `internal/applyeval/eval.go`、`eval_test.go` | `MaterializedMerge.Tolerations`、`EvalReadyWorker`（含非延迟 `validateMaterializedWorker` 与延迟 `DeferredExpression` 解码）与 **`EvalMergeBase`**（`EvalReadyMerge` 直接继承其结果）运行期动态求值上游结果产出 `Tolerations` |
| Modify | `internal/diverge/types.go`、`merge_eval.go`、`export_hcl.go`、`export_hcl_test.go`、`merge_eval_test.go` | `selfAttributeNames`、`fillWorkerSelf` 与 `buildSelfValue`（`mergeCfg` 分支）补齐 `"tolerations"`；`exportAttributeOrder` 加入 `"tolerations"`，支持动态分片渲染、`self.tolerations` 引用与敏感值导出 |

---

## 3. 核心契约与保姆级 TDD 执行步骤

### Step 1（Red）：编写失败单元测试

1. **`internal/spec/taints_test.go`**：
   - 合法 token：`"gpu"`、`"maintenance"`、`"node.sofa.io/upgrading:v2"`、`"canary_01"`、128 字符边界；
   - 非法 token：`""`、`" leading"`、`"has space"`、`"a,b"`、`"-starts-with-dash"`、`".dot"`、129 字符超长；
   - 集合上限：`64` 个不同合法元素通过，`65` 个不同元素报错 `exceeds maximum of 64 entries`（含重复项但去重后 `<= 64` 必须通过！）；
   - `ToleratesAll(tolerations, workerTaints)`：
     - `workerTaints == nil` 或 `[]` → 任意 `tolerations`（含 `nil`）恒返回 `true`；
     - `workerTaints == ["a"]`、`tolerations == []` 或 `["b"]` → `false`；
     - `workerTaints == ["a"]`、`tolerations == ["a"]` 或 `["a", "b"]` → `true`；
     - `workerTaints == ["a", "b"]`、`tolerations == ["a"]` → `false`。
2. **`internal/worker/spec/*_test.go`、`internal/planner/*_test.go`、`internal/applyeval/eval_test.go`、`internal/diverge/*_test.go`**：
   - `worker "w"` 声明 `tolerations = ["canary", "gpu", "canary"]` → Plan 归一化为 `["canary", "gpu"]`；
   - `worker "w"` 声明 `tolerations = ["bad taint!"]` → Plan 期立即失败；
   - `worker "downstream"`（`upstream` 与 `prompt` 均静态已知，**唯独** `tolerations = jsondecode(worker.upstream.result).tolerations` 或 `tolerations = [worker.upstream.result]` 在 Plan 期未知）→ Plan 期不 Panic、且 `DeferredExpression` 非空；`applyeval.EvalReadyWorker` 注入上游 `result` 后准确求值（若上游吐出非法字符 `"bad,taint"`，Apply 期报错拦截）；
   - `dynamic_worker "d"` 与 `serialized_worker "s"`：在 `workers = [{ name = "a", ..., tolerations = ["gpu"] }]` 单元素内声明通过；在外层块写 `tolerations = ["gpu"]` 在 Plan 期报错 `unsupported argument "tolerations"`；
   - `merge "m"` 声明静态 `tolerations = ["merge-node"]` 以及引用上游动态输出的 `tolerations`：Plan 期与 **`applyeval.EvalMergeBase`**（及 `EvalReadyMerge`）均准确产出 `MaterializedMerge.Tolerations`；
   - `diverge.ExportNodeHCL` 与覆盖求值：对含 `tolerations`（含带 `sensitive` 标记导出为 `tolerations = self.tolerations`）的 `worker`、`dynamic_worker` 分片与 `merge` 准确导出，并支持 `tolerations = concat(self.tolerations, ["canary"])` 及 `merge`/`replace` 覆写。

运行红灯验证：
```powershell
go test ./internal/spec/... ./internal/worker/spec/... ./internal/merge/spec/... ./internal/planner/... ./internal/applyeval/... ./internal/diverge/... -count=1
```

---

### Step 2（Green）：实现 `internal/spec/taints.go` 公共原语

```go
package spec

import (
	"fmt"
	"regexp"
	"sort"

	"github.com/zclconf/go-cty/cty"
)

const MaxTaintsPerEntity = 64

var taintTokenPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)

func ValidateTaintToken(raw string) error {
	if raw == "" {
		return fmt.Errorf("taint/toleration token must not be empty")
	}
	if len(raw) > 128 {
		return fmt.Errorf("taint/toleration token %q exceeds 128 characters", raw)
	}
	if !taintTokenPattern.MatchString(raw) {
		return fmt.Errorf("invalid taint/toleration token %q: must match %s", raw, taintTokenPattern.String())
	}
	return nil
}

func NormalizeTaintSet(tokens []string) ([]string, error) {
	if len(tokens) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(tokens))
	for _, tok := range tokens {
		if err := ValidateTaintToken(tok); err != nil {
			return nil, err
		}
		seen[tok] = struct{}{}
	}
	if len(seen) > MaxTaintsPerEntity {
		return nil, fmt.Errorf("taint/toleration set size %d exceeds maximum of %d entries", len(seen), MaxTaintsPerEntity)
	}
	out := make([]string, 0, len(seen))
	for tok := range seen {
		out = append(out, tok)
	}
	sort.Strings(out)
	return out, nil
}

// ToleratesAll reports whether taskTolerations is a superset of (or equal to) workerTaints.
// An untainted worker (len(workerTaints) == 0) is always schedulable.
func ToleratesAll(taskTolerations, workerTaints []string) bool {
	if len(workerTaints) == 0 {
		return true
	}
	if len(taskTolerations) < len(workerTaints) {
		return false
	}
	allowed := make(map[string]struct{}, len(taskTolerations))
	for _, t := range taskTolerations {
		allowed[t] = struct{}{}
	}
	for _, req := range workerTaints {
		if _, ok := allowed[req]; !ok {
			return false
		}
	}
	return true
}
```
同时在 `internal/spec/taints.go` 实现 `EvalTolerationsValue(val cty.Value, scope string, allowUnknown bool) (tokens []string, known bool, err error)`：
- 解开 `UnmarkDeep()`；`cty.NilVal` 或 `val.IsNull()` 返回 `(nil, true, nil)`；
- `!val.IsKnown()`：当 `allowUnknown == true` 返回 `(nil, false, nil)`，否则报错 `%s tolerations must be wholly known`；
- 校验集合类型（`IsListType` / `IsSetType` / `IsTupleType`），遍历元素时严格按顺序执行：
  1. 先解开 `elem, _ = elem.UnmarkDeep()` 并检查 `elem.IsNull()`（为真立即报错 `%s tolerations elements must not be null`）；
  2. **再检查 `!elem.IsKnown()`**（必须在 `elem.AsString()` 之前！防止 `cty.UnknownVal(cty.String)` 因 `Type() == cty.String` 触发 Panic）：若 `!allowUnknown` 则报错；若 `allowUnknown`，校验 `elem.Type().Equals(cty.String) || elem.Type() == cty.DynamicPseudoType`（否则报非字符串类型错误），置 `hasUnknown = true` 并 `continue`；
  3. 对已知元素校验 `elem.Type().Equals(cty.String)`，取 `elem.AsString()` 立即调用 `ValidateTaintToken` 早筛；
  4. 循环结束后若 `hasUnknown` 返回 `(nil, false, nil)`，否则调用 `NormalizeTaintSet` 返回 `(sorted, true, nil)`。

---

### Step 3（Green）：打通 `worker/spec`、`merge/spec`、`planner`、`applyeval` 与 `diverge`

1. **`internal/worker/spec`**：
   - `workerAttributes` 新增 `"tolerations": {}`；
   - **`decodeCore` 关键防漏**：调用 `corespec.EvalTolerationsValue(val, scope, true)` 返回 `!known` 时，**必须显式置 `*deferred = true`**（否则当 `upstream`/`prompt` 均静态已知、仅 `tolerations` 引用上游未知输出时，`schema.go:414` 不会生成 `DeferredExpression`！）；
   - `workerspec.Config` 新增 `Tolerations []string`（`json:"tolerations,omitempty"`，在 `Clone()` 中 `slices.Clone`）；
   - `DecodeWorkerObjectWithOptions`（`object_decode.go`）支持元素级 `tolerations` 属性，而 `dynamicWorkerAttributes`（`dynamic.go:12`）与 `serializedWorkerAttributes`（`serialized.go:15`）保持原样不加 `"tolerations"`；
2. **`internal/merge/spec`**：
   - `mergeAttributes` 新增 `"tolerations": {}`；
   - `mergespec.Config` 新增 `Tolerations []string`、`TolerationsVal cty.Value`、`TolerationsExpr string`（仿照 `Sources` + `SourcesExpr` 捕获 `attr.ExprString()` 并走 `corespec.EvalTolerationsValue(..., true)`）；
3. **`internal/planner/export.go` & `internal/applyeval/eval.go` & `internal/diverge/{types,merge_eval,export_hcl}.go`**：
   - `encodeWorkerConfig` 导出 `"tolerations": stringListVal(cfg.Tolerations)`；`encodeMergeConfig` 导出 `"tolerations": stringListVal(cfg.Tolerations)` 与 `"tolerations_expr": cty.StringVal(cfg.TolerationsExpr)`；
   - `applyeval.decodeWorkerConfigFromPlanVal` / `decodeWorkerConfigFromDeferredObject` 解码并强校验 `allowUnknown = false` 的 `Tolerations`，且在 `validateMaterializedWorker` 中对非延迟路径的 `cfg.Tolerations` 同样执行 `corespec.NormalizeTaintSet` 归一化校验；**在 `EvalMergeBase`（而非仅 `EvalReadyMerge`，因流式合并生产路径调用 `EvalMergeBase`）中求值非空 `TolerationsExpr`** 并调用 `corespec.EvalTolerationsValue(..., false)` 填入 `MaterializedMerge.Tolerations`（`EvalReadyMerge` 直接继承 `EvalMergeBase` 的结果）；
   - `diverge` 三处对齐：① `types.go:selfAttributeNames` 加入 `"tolerations"`；② `merge_eval.go` 的 `fillWorkerSelf`（`attrs["tolerations"] = stringListValue(cfg.Tolerations)`）与 `buildSelfValue` 的 `case mergeCfg != nil:` 分支（`attrs["tolerations"] = stringListValue(mergeCfg.Tolerations)`）同步填充；③ `export_hcl.go:exportAttributeOrder` 在 `"writable_paths"` 旁加入 `"tolerations"` 并补齐动态分片反向渲染。

---

### Step 4（Verify）：全套验收命令

```powershell
gofmt -s -w internal/spec internal/worker/spec internal/merge/spec internal/planner internal/applyeval internal/diverge
go vet ./...
go test ./... -count=1
```
