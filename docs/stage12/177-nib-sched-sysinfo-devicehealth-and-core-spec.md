# 分片 177：`nib/sched`、`nib/devicehealth`、`nib/sysinfo` 与通用 `nib/spec` 下沉

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-substrate-extraction-design.md](./nib-substrate-extraction-design.md)。
> **前置依赖**：`175`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 搬迁零 `sofa` 耦合的硬件探测与多维调度层：
     - `internal/third_party/wontonsched` → `nib/sched`（保留 MPL-2.0 LICENSE 与版权声明）
     - `internal/devicehealth` → `nib/devicehealth`
     - `internal/sysinfo` → `nib/sysinfo`
  2. 拆分 `internal/spec`：
     - 将通用原语 `condition.go`、`cty.go`、`response.go`、`taints.go`（及对应单测）迁入 `nib/spec`；
     - 将软件工程 Git 分支原语 `branch_ref.go`、`upstream_ref.go` 留在 `internal/spec`；
     - `internal/spec` 对已迁出符号保留 type alias 与转发函数。
- **严禁触碰的禁区**：
  - 严禁改动 `wontonsched` 调度算法、GPU/MIG/Apple GPU 探测逻辑或 taint/toleration 词法规则；
  - 严禁把 `branch_ref.go` / `upstream_ref.go` 迁入 `nib/spec`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/sched/**` | 从 `internal/third_party/wontonsched` 迁移全部源码、单测与 LICENSE |
| Create | `nib/devicehealth/*.go` | 从 `internal/devicehealth` 迁移（import 指向 `nib/sched`） |
| Create | `nib/sysinfo/*.go` | 从 `internal/sysinfo` 迁移（import 指向 `nib/sched`） |
| Create | `nib/spec/{condition,cty,response,taints}*.go` | 迁移通用 spec 原语与单测 |
| Modify | `internal/third_party/wontonsched/`、`internal/devicehealth/`、`internal/sysinfo/`、`internal/spec/` | 保留过渡 type alias 与转发；`internal/spec` 保留 `branch_ref.go` / `upstream_ref.go` |

---

## 3. 核心契约与验收标准

1. `nib/spec` 中不得出现任何 Git branch / `upstream` 引用类型或校验文案。
2. `nib/sched` 完整保留 `wontonsched` 的 MPL-2.0 许可文件与全套单测。
3. 门禁验收：`go run scripts/check-go-quality.go` 全绿，且 `nibboundary ./nib/...` 零告警。
