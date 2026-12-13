# 分片 201：启用 `[NIB002]` HCL/DAG 隔离静态门禁

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 C（业务与旧执行栈反向剥离，启用 `[NIB002]`）
> **前置依赖**：`200`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 升级 `tools/linters/nibboundary/analyzer.go`，在既有 `[NIB001]`（禁止 `nib/...` 导入 `sofa/internal/...`/`cmd/...`/`tools/...`）基础上新增 `[NIB002]` 规则，拦截 `nib/...`（含测试文件与子包）导入以下任一前缀：
     - `github.com/lonegunmanb/golden`
     - `github.com/hashicorp/hcl`
     - `github.com/zclconf/go-cty`
  2. `[NIB002]` 报错信息必须严格固定为设计文档 2.3 节规定格式：
     ```text
     [NIB002] nib package must remain HCL/DAG-agnostic and must not import %q | FIX: move HCL/cty schema or evaluation logic to sofa/internal/ and pass pure Go DTOs or json.RawMessage into nib/.
     ```
  3. 补齐 `tools/linters/nibboundary/analyzer_test.go` 的 `[NIB002]` 正反例测试（覆盖直接导入、子包导入如 `hcl/v2` / `go-cty/cty/json`、以及允许导入标准库和 `nib/...` 的正例）；
  4. 确认 `scripts/check-go-quality.go` 自动执行包含 `[NIB001]` + `[NIB002]` 的 `nibboundary` 扫描。
- **严禁触碰的禁区**：
  - 严禁为任何 `nib/` 包豁免 `[NIB002]`；
  - 严禁修改 `[NIB001]` 既有报错格式或语义。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `tools/linters/nibboundary/analyzer.go` | 新增 `[NIB002]` 规则，拦截 `golden`、`hashicorp/hcl`、`zclconf/go-cty` 导入并输出固定错误格式 |
| Modify | `tools/linters/nibboundary/analyzer_test.go` | 补齐 `[NIB002]` 正反例测试用例（含 `testdata` 夹具） |
| Modify | `tests/arch/nib_deps_snapshot_test.go` | 更新依赖快照断言为阶段 C 净空状态（零 HCL/DAG/Git） |

---

## 3. 核心契约与验收标准

1. `go test ./tools/linters/nibboundary/...` 100% 通过，正反例均精确命中预期诊断消息。
2. `go run ./cmd/nibboundary ./nib/...` 零告警，`nib/` 正式达成 100% 零 HCL、零 DAG、零 Git。
3. 门禁验收：`go run scripts/check-go-quality.go` 全仓绿。
