# 分片 215c：彻底删除 `internal/legacy/{node,worker}` 与过渡别名并过全仓门禁

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 H（删除旧实现、全套混沌转绿与跨仓接入总验收）
> **前置依赖**：`215b`。
> **工作量预算**：`C=2, B=1, L=1 (纯删除与全仓回归门禁), S=1, G=2 => SWU=7`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在 `215a` 完成职责对等验证、`215b` 清零外部包引用之后，执行最终清理与全仓门禁验证：
  1. 彻底删除 `internal/legacy/node`（旧手写 `NodeActor`）、`internal/legacy/worker/daemon`（旧 `WorkerDaemon`）与 `internal/legacy/worker/executor`（旧四动词执行栈），并删除残留过渡文件 `internal/action/runtime/alias_nib.go`、`internal/git/alias_nib.go`、`internal/worker/runner/alias_nib.go`；
  2. 确认全仓 `internal/legacy` 引用数为 `0`，运行全仓单测、`nibboundary`、`hookspurity` 与 `check-go-quality.go` 全部绿灯。
- **严禁触碰的禁区**：
  - 严禁在本片修改任何 `nib` 协议语义或新增功能代码；
  - 严禁通过删除有效新架构测试来“凑绿”。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Delete | `internal/legacy/node/` | 彻底删除旧手写 `NodeActor` 与旧单测 |
| Delete | `internal/legacy/worker/` | 彻底删除旧 `WorkerDaemon` 与旧四动词 `Executor` 及旧单测 |
| Delete | `internal/action/runtime/alias_nib.go`、`internal/git/alias_nib.go`、`internal/worker/runner/alias_nib.go` | 删除阶段 B/C 遗留过渡别名文件 |

---

## 3. 核心契约与验收标准

1. 全仓检索 `internal/legacy` 引用数为 `0`，且 `internal/legacy/` 目录已彻底删除。
2. 门禁验收：`go test ./...`（排除需外部容器的专项标签）、`go run ./cmd/nibboundary ./nib/...`、`go run ./cmd/hookspurity ./nib/...` 与 `go run scripts/check-go-quality.go` 全部绿灯。
