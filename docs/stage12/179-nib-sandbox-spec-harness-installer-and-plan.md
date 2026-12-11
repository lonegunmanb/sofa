# 分片 179：`nib/sandbox/spec`、`nib/harness`（含 `spec` / `installer`）与 `nib/plan` 下沉

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-substrate-extraction-design.md](./nib-substrate-extraction-design.md)。
> **前置依赖**：`177`、`178`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 迁入多运行时 Sandbox 声明层、多 Harness 插件声明与安装锁定层、以及不可变 Plan 归档格式：
     - `internal/sandbox/spec` → `nib/sandbox/spec`
     - `internal/harness/spec`、`internal/harness`、`internal/harness/installer` → `nib/harness/spec`、`nib/harness`、`nib/harness/installer`
     - `internal/plan` → `nib/plan`
  2. `nib/harness/installer` 与 `nib/plan` 支持通过 `brand.Config` 自定义本地插件目录（如 `.sofa/plugins` vs `.r42/plugins`）与归档元数据，默认保持 `sofa` 完全不变；
  3. 原 `internal/` 包保留过渡 type alias 与转发。
- **严禁触碰的禁区**：
  - 严禁修改 `.sofaplan` JSON 键名、`bundle_sha256` 规范化权限规则、`plugins.lock.json` 验签逻辑或 `sandbox` 调度约束白名单；
  - 严禁在本片迁入 `internal/sandbox/runtime`（留给 `180` 先解耦再迁）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/sandbox/spec/*.go` | 从 `internal/sandbox/spec` 迁移（import 指向 `nib/sched`） |
| Create | `nib/harness/spec/*.go`、`nib/harness/*.go`、`nib/harness/installer/*.go` | 迁移 Harness 块、锁文件、GitHub Release 验签安装器及单测 |
| Create | `nib/plan/*.go` | 迁移 Plan 归档读写、Bundle 权限校验及单测 |
| Modify | 上述原 `internal/` 包 | 保留过渡 type alias 与转发 |

---

## 3. 核心契约与验收标准

1. `nib/plan` 与 `nib/harness/installer` 不包含任何 `sofa/internal/...` 导入。
2. 既有 `.sofaplan` 归档往返测试与 `plugins.lock.json` 验签测试 100% 通过。
3. 门禁验收：`go run scripts/check-go-quality.go` 全绿，且 `nibboundary ./nib/...` 零告警。
