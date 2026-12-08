# 分片 143：污点/容忍度公共原语与 `worker` / `dynamic_worker` / `serialized_worker` / `merge` `tolerations` HCL Schema、运行期动态求值及 `diverge` 契约

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [worker-taints-tolerations-and-lifecycle-events-design.md](./worker-taints-tolerations-and-lifecycle-events-design.md) §1、§2.1、§2.2。
> **前置依赖**：无（纯领域 Schema、Plan 导出、`applyeval` 求值与 `diverge` 导出层，零 Actor / Runtime / HTTP 改动）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：
  1. 在 `internal/spec/taints.go` 提供全仓唯一事实源的污点/容忍度标识符校验与集合包含原语（`ValidateTaintToken`、`NormalizeTaintSet`、`ToleratesAll`、`EvalTolerationsValue`）；
  2. 为 **`worker "<name>"`**、**`dynamic_worker "<name>"` 与 `serialized_worker "<name>"` 的 `workers = [ { name = ..., tolerations = [...] } ]` 单元素对象**、以及 **`merge "<name>"`** 支持可选属性 `tolerations = [...]`（`set(string)` / `list(string)`，去重升序归一化）；
  3. **严格禁止**在外层 `dynamic_worker` 块、外层 `serialized_worker` 块或 `sandbox` 块上声明顶层 `tolerations` 属性（写了在 Plan 期直接报错拒绝）；
  4. **完整支持引用上游节点运行期输出**：Plan 期若表达式已全已知（或含已知非法元素）立即校验类型与 `ValidateTaintToken`，若含运行期未知值（如 `jsondecode(worker.upstream.result).tolerations`）则放行并分别通过 `worker` 既有 `DeferredExpression` 与 `merge` 新增 `TolerationsExpr` 持久化至 `.sofaplan`，在 `internal/applyeval` 的 `EvalReadyWorker` / `EvalDynamicWorkerList` / `EvalSerializedWorkerList` / `EvalReadyMerge` 中动态求值产出最终 `Tolerations []string`；
  5. 在 `internal/diverge`（`exportAttributeOrder`、分片反向渲染与 `merge_eval`）完整支持 `tolerations` 导出与覆盖编辑。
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
| Modify | `internal/applyeval/eval.go`、`eval_test.go` | `MaterializedMerge.Tolerations`、`EvalReadyWorker`（含 `DeferredExpression` 解码）与 `EvalReadyMerge` 运行期动态求值上游结果产出 `Tolerations` |
| Modify | `internal/diverge/export_hcl.go`、`export_hcl_test.go`、`merge_eval_test.go` | `exportAttributeOrder` 加入 `"tolerations"`，动态分片渲染与 `diverge` 覆盖合并支持 `tolerations` |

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
   - `worker "downstream"` 声明 `tolerations = jsondecode(worker.upstream.result).tolerations` → Plan 期通过，`applyeval.EvalReadyWorker` 注入上游 `result = "{\"tolerations\": [\"upgrading\"]}"` 后准确求值为 `["upgrading"]`（若上游运行期吐出非法字符 `"bad,taint"`，Apply 期 `EvalReadyWorker` 报错拦截）；
   - `dynamic_worker "d"` 与 `serialized_worker "s"`：在 `workers = [{ name = "a", ..., tolerations = ["gpu"] }]` 单元素内声明通过；在外层块写 `tolerations = ["gpu"]` 在 Plan 期报错 `unsupported argument "tolerations"`；
   - `merge "m"` 声明静态 `tolerations = ["merge-node"]` 以及引用上游动态输出的 `tolerations`：Plan 期与 `applyeval.EvalReadyMerge` 均准确产出 `MaterializedMerge.Tolerations`；
   - `diverge.ExportNodeHCL` 对含 `tolerations` 的 `worker`、`dynamic_worker` 分片与 `merge` 准确导出并支持 `merge`/`replace` 覆写。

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
- 校验集合类型（`IsListType` / `IsSetType` / `IsTupleType`），逐项检查非 `null`、类型必须为 `cty.String`（或 `DynamicPseudoType` 未知项在 `allowUnknown` 下标记 `hasUnknown = true`），对所有已知字符串元素立即调 `ValidateTaintToken` 早筛；若全已知则调 `NormalizeTaintSet` 返回 `(sorted, true, nil)`。

---

### Step 3（Green）：打通 `worker/spec`、`merge/spec`、`planner`、`applyeval` 与 `diverge`

1. **`internal/worker/spec`**：
   - `workerAttributes` 新增 `"tolerations": {}`（`buildDeferredExpression` 会自动将其纳入 `DeferredExpression`！注意：若块未写 `tolerations`，`DeferredExpression` 无需生成该键，解码缺省为 `nil`）；
   - `workerspec.Config` 新增 `Tolerations []string`（`json:"tolerations,omitempty"`，在 `Clone()` 中 `slices.Clone`）；
   - `DecodeWorkerObjectWithOptions`（`object_decode.go`）支持元素级 `tolerations` 属性（含元素值为运行期表达式的场景），而 `dynamicWorkerAttributes`（`dynamic.go:12`）与 `serializedWorkerAttributes`（`serialized.go:15`）保持原样不加 `"tolerations"`；
2. **`internal/merge/spec`**：
   - `mergeAttributes` 新增 `"tolerations": {}`；
   - `mergespec.Config` 新增 `Tolerations []string`、`TolerationsVal cty.Value`、`TolerationsExpr string`（仿照 `Sources` + `SourcesExpr` 捕获 `attr.ExprString()` 并走 `corespec.EvalTolerationsValue(..., true)`）；
3. **`internal/planner/export.go` & `internal/applyeval/eval.go` & `internal/diverge/export_hcl.go`**：
   - `encodeWorkerConfig` 导出 `"tolerations": stringListVal(cfg.Tolerations)`；`encodeMergeConfig` 导出 `"tolerations": stringListVal(cfg.Tolerations)` 与 `"tolerations_expr": cty.StringVal(cfg.TolerationsExpr)`；
   - `applyeval.decodeWorkerConfigFromPlanVal` / `decodeWorkerConfigFromDeferredObject` 解码并强校验 `allowUnknown = false` 的 `Tolerations`；`EvalReadyMerge` 在存在非空 `TolerationsExpr` 时在当前 `hcl.EvalContext` 求值并调 `corespec.EvalTolerationsValue(..., false)` 写入 `MaterializedMerge.Tolerations`；
   - `diverge.exportAttributeOrder` 在 `"writable_paths"` 旁加入 `"tolerations"`，动态分片反向渲染补充 `item.Tolerations` 输出。

---

### Step 4（Verify）：全套验收命令

```powershell
gofmt -s -w internal/spec internal/worker/spec internal/merge/spec internal/planner internal/applyeval internal/diverge
go vet ./...
go test ./... -count=1
```
