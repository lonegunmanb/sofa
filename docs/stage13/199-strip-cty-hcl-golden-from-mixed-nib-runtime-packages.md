# 分片 199：混合运行时包逐行剥离 `cty`/`hcl`/`golden`

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 C（业务与旧执行栈反向剥离，启用 `[NIB002]`）
> **前置依赖**：`196`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  严格按照设计文档 2.3 节校准至 `4737adb` 的逐行拆分细则，将保留在 `nib/` 的五个混合运行时包中混入的 `cty`/`hcl`/`golden` 逻辑精准剥离回 `sofa/internal/`，使这些 `nib/` 运行时包仅接收纯 Go DTO 或 `json.RawMessage`：
  1. **`nib/artifact/types.go` & `json.go`**：纯 Go `ArtifactSpec` 与路径辅助函数留在 `nib/artifact`；`types.go:54` 含 `cty.Value` 的 `ImportSpec` 及依赖 `ctyjson` 的 `json.go` 迁回 `sofa/internal/artifact`；
  2. **`nib/harness/lock.go`**：第 1–397 行 `plugins.lock.json` 与 OpenPGP 校验留在 `nib/harness/lock.go`；第 `399` 行 `parseStaticHarnessConfig(block *golden.HclBlock)` 拆至 `sofa/internal/harness/hcl_init.go`；
  3. **`nib/harness/runtime/client.go`**：第 `839` 行 `MarshalHarnessOptions(options cty.Value)` 与 `stringMapFromCty` 迁至 `sofa/internal/harness/options_cty.go`；`nib/harness/runtime` 仅接收 `[]byte` JSON 与 `map[string]string`；
  4. **`nib/tool/runtime/executor.go`**：将第 `65` 行 `ToolBinding` 中的 `plan.ToolSpec`、`cty.Value` 字段及第 `190` 行 `ctyjson.UnmarshalType` 替换为纯 Go `ToolSpecDTO`（`json.RawMessage`）与可选校验钩子 `ValidatePayload func(raw json.RawMessage) ([]model.Issue, error)`，由 `sofa/internal/tool` 注入 `cty` 校验器；
  5. **`nib/spec/taints.go`**：第 11–80 行纯 Go 校验已下沉至 `nib/model`，第 `85` 行 `EvalTolerationsValue(val cty.Value, ...)` 迁回 `sofa/internal/spec`。
- **严禁触碰的禁区**：
  - 严禁修改任何运行时语义（如 OpenPGP 锁校验、工具 Out-of-Band IPC、流式脱敏、Harness 选项序列化结果）；
  - 本片只做混合运行时包的 HCL/`cty` 剥离，不顺手修改其他包或调度/状态机逻辑（铁律 2）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify / Create | `nib/artifact/{types,json}.go` → `internal/artifact/{import_spec,json}.go` | 剥离含 `cty.Value` 的 `ImportSpec` 与 `ctyjson` 逻辑 |
| Modify / Create | `nib/harness/lock.go` → `internal/harness/hcl_init.go` | 剥离 `parseStaticHarnessConfig(block *golden.HclBlock)` |
| Modify / Create | `nib/harness/runtime/client.go` → `internal/harness/options_cty.go` | 剥离 `MarshalHarnessOptions` 与 `stringMapFromCty` |
| Modify / Create | `nib/tool/runtime/executor.go` → `internal/tool/cty_validator.go` | 替换为纯 Go `ToolSpecDTO` + `ValidatePayload` 注入钩子 |
| Modify / Create | `nib/spec/taints.go` → `internal/spec/taints_cty.go` | 剥离 `EvalTolerationsValue(val cty.Value, ...)` |
| Modify | 受影响的 `internal/` 与 `cmd/` 调用点 | 改引 `sofa/internal/` 下剥离后的 HCL/`cty` 适配函数 |

---

## 3. 核心契约与验收标准

1. `go list -deps ./nib/artifact ./nib/harness ./nib/harness/runtime ./nib/tool/runtime ./nib/spec` 的输出中 **0 个**包依赖 `github.com/lonegunmanb/golden`、`github.com/hashicorp/hcl` 或 `github.com/zclconf/go-cty`。
2. 现有 `sofa` 工具执行、Harness 启动、Artifact 编解码与污点求值测试 100% 原样通过。
3. 门禁验收：`go run scripts/check-go-quality.go` 全绿。
