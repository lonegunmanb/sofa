# 分片 060：`sandbox` 新增 `constraint`、`affinity`、`resources.device` HCL 语法并解禁 `host` 资源声明

## 1. 目标与边界

1. 扩展 `internal/sandbox/spec/schema.go`：
   - 在 `sandbox` 顶层支持 `0..N` 个 `constraint {}` 块与 `0..N` 个 `affinity {}` 块；
   - 在外层 `sandbox.resources {}` 内支持 `0..N` 个单标签 `device "<name>" { count = optional(int, 1), constraint {}, affinity {} }` 块（注：`container_nesting.resources` 仅限 Sidecar CPU/内存配额，不允许嵌套 `device` 块）；
   - **解禁 `runtime = "host"` 声明 `resources`、`constraint` 与 `affinity`**（仍严格禁止 `host` 声明 `image`、`mount`、`container_nesting` 及非 `"host"` `network`）。
2. 确保新字段通过 `.sofaplan` 计划导出（`internal/planner/export.go`）与运行期提取（`internal/actor/run`）无损往返，同时保持 `sandbox.<name>.Value()` 的 6 属性 `cty.ObjectVal`（`address, kind, name, runtime, image, network`）完全不变。
3. 同步更新 `docs/hcl-contract.md`。

**前置依赖**：`058`, `059`。

---

## 2. 涉及包与文件清单

- `internal/sandbox/spec/{schema.go,schema_test.go}`
- `internal/planner/{export.go,export_test.go,sandbox_test.go}`
- `internal/actor/run/{container_nesting_decode_test.go,run_actor.go}`
- `docs/hcl-contract.md`

---

## 3. 实现细则与防坑约束

1. **领域结构与 HCL 块定义（`internal/sandbox/spec/schema.go`）**：
   ```go
   type ConstraintSpec struct {
       Attribute string `json:"attribute"`
       Operator  string `json:"operator,omitempty"` // 省略时默认 "="
       Value     string `json:"value,omitempty"`    // is_set / is_not_set 时必须省略或为空
   }

   type AffinitySpec struct {
       Attribute string `json:"attribute"`
       Operator  string `json:"operator,omitempty"` // 省略时默认 "="
       Value     string `json:"value,omitempty"`
       Weight    int    `json:"weight"`             // 必填非 0，范围 [-100, 100]
   }

   type DeviceSpec struct {
       Name        string           `json:"name"`  // 如 "gpu", "nvidia/gpu", "apple/gpu"
       Count       int              `json:"count"` // 省略时默认 1，必须 >= 1
       Constraints []ConstraintSpec `json:"constraints,omitempty"`
       Affinities  []AffinitySpec   `json:"affinities,omitempty"`
   }
   ```
   - `ResourcesSpec` 新增 `Devices []DeviceSpec \`json:"devices,omitempty"\``；`SandboxConfig` 新增 `Constraints []ConstraintSpec \`json:"constraints,omitempty"\`` 与 `Affinities []AffinitySpec \`json:"affinities,omitempty"\``（并在 `cloneSandboxConfig` 中完整深拷贝）。
2. **Plan 期严格校验规则**：
   - `attribute` 必填非空、不含空白，且**若包含 `${` 则立即报错**（提示直接写属性名如 `"meta.pool"` 而非 `"${meta.pool}"`）；
   - 节点级 `attribute` 仅允许内建键（`"os"`、`"arch"`、`"hostname"`、`"cpu.model"`、`"cpu.cores"`、`"memory.total"`、`"runtime"`）或 `"meta.<key>"` 前缀（`<key>` 非空）；设备级 `attribute` 仅允许 `"vendor"`、`"type"`、`"model"`、`"memory"`、`"is_mig"`；未知属性名在 Plan 期快速失败报错；
   - `operator` 复用 `058` `wontonsched` 校验（`"regexp"` 在 Plan 期预编译校验正则合法性；`"version"` 预校验版本约束语法；`"is_set"` / `"is_not_set"` 禁止设置非空 `value`，其余操作符要求非空 `value`）；
   - `device "<name>"` 标签必须非空且匹配 `gpu`、`<vendor>/gpu` 或 `<vendor>/gpu/<model>` 格式；`runtime == "kirk"` 暂不支持声明 `resources.device`（Plan 期明确拒绝）；`container_nesting.resources` 内若出现 `device` 块立即报 `sandbox container_nesting resources must not declare device blocks`；
   - `runtime == "host"`：删除原 `if c.Resources != nil { return fmt.Errorf(...) }` 限制，改为与容器模式统一调用 `validateResources(c.Resources)` 及约束/偏好校验。

---

## 4. 必测 TDD Red → Green 用例清单

- **`internal/sandbox/spec/schema_test.go` & `internal/planner/sandbox_test.go`**：
  - 容器 `sandbox` 与 `runtime = "host"` `sandbox`（含 `apple/gpu`、`os = "darwin"`、`cpus = "8"`、`memory = "32g"`）均通过校验；
  - 异常拦截：`attribute = "${node.os}"`、未知属性名、非法正则、越界 `weight = 120` 或 `weight = 0`、`count = 0`、`container_nesting` 内声明 `device`、`host` 仍声明 `image`/`mount` 均精确报错；
  - 验证 `dynamic "constraint"` 与 `dynamic "device"`（`golden` 原生展开）正常工作。
- **`internal/planner/export_test.go`**：`.sofaplan` 编译导出与加载后，`Constraints`、`Affinities`、`Resources.Devices` 1:1 完整保留。
