# 分片 175：`nib/brand` 产品前缀配置与 L0 叶子包（`protocol` / `redact` / `blob`）下沉

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-substrate-extraction-design.md](./nib-substrate-extraction-design.md)。
> **前置依赖**：无。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 新建 `nib/brand`，冻结 `Config` 结构体与 `DefaultSofa()` 默认构造器，为后续 `nib` 消除硬编码 `sofa-*` 产品前缀提供统一配置源；
  2. 将零内部依赖的叶子包迁入 `nib/`：
     - `internal/protocol` → `nib/protocol`
     - `internal/redact` → `nib/redact`
     - `internal/blob`（含 `blob/presigned`、`blob/s3`）→ `nib/blob`（含 `presigned`、`s3`）
  3. 在原 `internal/protocol`、`internal/redact`、`internal/blob*` 保留真实类型别名（`type X = nibpkg.X`）与常量/函数转发，保证现有调用方零改动编译通过；
  4. 首次在真实 `nib/` 代码上触发 `scripts/check-go-quality.go` 中的 `nibboundary ./nib/...` 扫描并全绿。
- **严禁触碰的禁区**：
  - 严禁修改任何业务逻辑、错误码、摘要校验或脱敏算法；
  - 严禁在 `nib/` 中引入任何 `sofa/internal/...` 导入；
  - 严禁触碰 `daprhost`、`actor*`、`sandbox`、`harness`、`web/**`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/brand/config.go`、`nib/brand/config_test.go` | `Config`、`DefaultSofa()`、零值补齐 `WithDefaults()` 与单测 |
| Create | `nib/protocol/*.go` | 从 `internal/protocol` 迁移实现与单测 |
| Create | `nib/redact/*.go` | 从 `internal/redact` 迁移实现与单测 |
| Create | `nib/blob/*.go`、`nib/blob/presigned/*.go`、`nib/blob/s3/*.go` | 从 `internal/blob*` 迁移实现与单测（更新内部 import 为 `nib/blob`） |
| Modify | `internal/protocol/`、`internal/redact/`、`internal/blob*/` | 替换为指向 `nib/*` 的 `type X = ...` 过渡别名与函数/变量转发 |

---

## 3. 核心契约与验收标准

1. `nib/brand.DefaultSofa()` 返回值与 `sofa` 现行所有默认常量（`"sofa"`、`"sofa-pubsub"`、`"sofa"`、`"SOFA_VAR_"`、`".sofaplan"`、`"sofa_"`、`"/ .sofa"` 去空格）逐字符一致；`Config.WithDefaults()` 对空字段自动填充默认安全值。
2. `internal/blob/presigned` 与 `internal/blob/s3` 的所有单测、以及 `nib/blob*` 的单测全部通过，SHA-256 校验与零凭据 fail-closed 契约无任何变化。
3. 门禁验收：`go run scripts/check-go-quality.go`（包含 `nibboundary ./nib/...`）全绿。
