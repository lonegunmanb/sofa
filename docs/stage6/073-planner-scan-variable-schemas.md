# 分片 073：`internal/planner.ScanVariableSchemas` 顶层输入变量元数据提取器

## 1. 目标与边界

1. 在 `internal/planner` 包新增只读纯函数 `ScanVariableSchemas(ctx context.Context, configDir string) ([]VariableSchema, error)`，扫描指定配置目录下所有 `*.sofa.hcl` 中的顶层 `variable "<name>"` 块，输出稳定排序的结构化 Schema 列表，供服务端 REST 接口与 Web UI `Input Variables` 面板直接渲染类型化表单控件。
2. 严格遵守两条铁律：
   - **零重复造轮子**：直接复用 `internal/config.LoadDirectoryContext`、`github.com/hashicorp/hcl/v2/ext/typeexpr.TypeConstraintWithDefaults` 与 `internal/spec.ValidateType`；
   - **敏感默认值零线索封锁**：当变量声明了 `sensitive = true` 时，即使 HCL 源码中写了字面量 `default = "sk-xxx"`，返回的 `VariableSchema` 中 `HasDefault` 为 `true`，但 **`DefaultValue` 强制置为 `nil`（JSON `omitempty` 不输出）**，绝不向前端透露任何默认敏感明文、长度或前后缀。

**前置依赖**：`072`。

---

## 2. 涉及包与文件清单（严格限定 2 个新文件）

- `internal/planner/vars_schema.go`（新增）
- `internal/planner/vars_schema_test.go`（新增）

> **严禁越界修改**：本分片仅在 `internal/planner` 内提供 Schema 扫描能力与完整单元测试，不修改 Actor 或 HTTP Server。

---

## 3. 保姆级实现细则与防坑约束

### 3.1 导出结构体与类型分类枚举（`internal/planner/vars_schema.go`）

```go
package planner

import (
    "context"
    "encoding/json"
)

// VariableUIKind classifies a validated HCL variable type into one of the four Web UI form controls.
type VariableUIKind string

const (
    VariableKindString  VariableUIKind = "string"
    VariableKindNumber  VariableUIKind = "number"
    VariableKindBool    VariableUIKind = "bool"
    VariableKindComplex VariableUIKind = "complex" // list / set / map / tuple / object
)

// VariableSchema describes one root-module HCL `variable "<name>"` declaration.
type VariableSchema struct {
    Name         string          `json:"name"`
    Kind         VariableUIKind  `json:"kind"`
    TypeExpr     string          `json:"type_expr"`               // e.g. "string", "number", "list(string)"
    Description  string          `json:"description,omitempty"`
    Sensitive    bool            `json:"sensitive"`
    Nullable     bool            `json:"nullable"`                // HCL default is true when omitted
    HasDefault   bool            `json:"has_default"`
    DefaultValue json.RawMessage `json:"default_value,omitempty"` // ALWAYS nil when Sensitive == true or HasDefault == false
}
```

### 3.2 扫描与解析步骤（逐步照做，勿漏边界）

1. **加载目录**：
   - 调用 `loaded, diags, err := config.LoadDirectoryContext(ctx, configDir)`；
   - 若 `err != nil` 返回错误；若 `diags.HasErrors()` 返回 `diags`。
2. **遍历顶层 `variable` 块并校验重名**：
   - 注意：`config.LoadDirectoryContext` 返回的 `*golden.HclBlock` 中，`variable "repo_url" {}` 的 `block.Type == "variable"` 且 **`len(block.Labels) == 2`，变量名取 `name := block.Labels[1]`**（参考 `internal/planner/config.go` 第 170–173 行及 `internal/planner/module.go` 第 286–289 行）；
   - 若同一目录出现重复 `name`，返回明确错误 `duplicate variable %q`；
   - 校验允许属性集合 `allowedVariableAttrs`（`"type"`, `"default"`, `"description"`, `"sensitive"`, `"nullable"`），未知属性返回错误。
3. **解析 `type` 与 `Kind` / `TypeExpr`**：
   - 缺少 `type` 属性报错 `variable %q MUST declare a concrete type`；
   - 调用 `varType, defaults, diags := typeexpr.TypeConstraintWithDefaults(typeAttr.Expr)` 与 `specpkg.ValidateType(varType)`；
   - 提取源码文本作为 `TypeExpr`：可复用 `savedExpressionSource(typeAttr)`（定义于 `internal/planner/export.go`，去除首尾空白；若为空则回退到 `varType.FriendlyName()`）；
   - 推导 `Kind`：
     - `varType.Equals(cty.String)` → `VariableKindString`
     - `varType.Equals(cty.Number)` → `VariableKindNumber`
     - `varType.Equals(cty.Bool)` → `VariableKindBool`
     - 其余合法复合类型 → `VariableKindComplex`
4. **解析 `description`、`sensitive`、`nullable`**：
   - `description`（可选）：`descAttr.Expr.Value(nil)`，要求为已知非空 `cty.String`；
   - `sensitive`（可选，默认 `false`）：`sensAttr.Expr.Value(nil)`，要求为已知非 null `cty.Bool`；
   - `nullable`（可选，默认 `true`）：`nullAttr.Expr.Value(nil)`，要求为已知非 null `cty.Bool`。
5. **解析 `default` 与敏感值硬脱敏**：
   - 若存在 `default` 属性：
     - `val, diags := defAttr.Expr.Value(nil)` -> `unmarked, _ := val.UnmarkDeep()`；
     - 若 `unmarked.IsNull() && !nullable` 报错；
     - 若 `!unmarked.IsNull() && defaults != nil` 则执行 `unmarked = defaults.Apply(unmarked)`，再调用 `converted, err := convert.Convert(unmarked, varType)`；
     - 设 `HasDefault = true`；
     - **关键安全守卫**：仅当 `!sensitive` 且 `!converted.IsNull()` 时，调用 `ctyjson.Marshal(converted, converted.Type())` 填入 `DefaultValue`；一旦 `sensitive == true`（或默认值为 `null`），**必须令 `DefaultValue = nil`**！
6. **稳定排序**：
   - 返回前按声明在源码中的文件顺序与起始行号排序（`LoadDirectoryContext` 已按文件名升序排列 `loaded.Blocks`，保持扫描顺序即可，或在无行号差异时按 `Name` 稳定排序——**推荐保持源码声明顺序**，使 `variables.sofa.hcl` 中精心组织的分组顺序直接体现在 UI 上！）。

---

## 4. 必测 TDD Red → Green 用例清单（`internal/planner/vars_schema_test.go`）

1. **`TestScanVariableSchemasAllTypesDefaultsAndOrder`**：
   - 构造含 `string`、`number`、`bool`、`list(string)`、`object({ count = optional(number, 2), tag = string })` 的 `variables.sofa.hcl`；
   - 断言返回的 `Kind` 分别为 `string`、`number`、`bool`、`complex`、`complex`；`object` 的 `DefaultValue` 经 `optional` 默认值填充后 JSON 精确为 `{"count":2,"tag":"v1"}`；顺序与文件中的声明顺序一致。
2. **`TestScanVariableSchemasNeverLeaksSensitiveDefault`**：
   - 声明 `variable "api_key" { type = string, sensitive = true, default = "sk-super-secret-12345" }`；
   - 断言 `Sensitive == true`、`HasDefault == true`、**`DefaultValue == nil`**，且将整个 `[]VariableSchema` `json.Marshal` 后的字节流中不包含 `"sk-super-secret-12345"` 子串。
3. **`TestScanVariableSchemasRealSelfHostExample`**：
   - 直接对仓库真实目录 `../../examples/copilot-agy-self-host` 调用 `ScanVariableSchemas`；
   - 断言成功扫描出 `repo_url`、`git_https_token`（`Sensitive: true`）、`work_api_key`（`Sensitive: true`）、`parallelism`（`Kind: "number"`）、`enable_pr_delivery`（`Kind: "bool"`）等全部顶层变量。
4. **`TestScanVariableSchemasRejectsInvalidTypeOrDuplicate`**：
   - 覆盖缺失 `type`、`type = any`（违反 `specpkg.ValidateType`）与重名 `variable` 报错。
