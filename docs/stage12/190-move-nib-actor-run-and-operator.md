# 分片 190：`nib/actor/run`（`OperatorActor` + `RunActor`）下沉

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-substrate-extraction-design.md](./nib-substrate-extraction-design.md)。
> **前置依赖**：`189`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 将已在 `189` 完成解耦的通用 `OperatorActor` 与 `RunActor`（DAG 拓扑推进、动态展开调度、`after` 串行链与槽位管理、Reminder 对账、协作暂停/恢复、异步 `DeleteRun`）迁入 `nib/actor/run`；
  2. 将 `SofaRunHooks` 与 `sofa` 专属扩展保留在 `internal/actor/run`，原 `internal/actor/run` 对通用符号保留过渡 type alias 与转发；
  3. 补充纯 `nib/actor/run` 领域无关单测（使用最小 `RunHooks` 桩），验证无 Git / 无 `MergeActor` 下的多节点 DAG 推进、动态展开与 `after` 链执行。
- **严禁触碰的禁区**：
  - 严禁将 `MergeActor`、`publication`、`diverge` 或 `applyeval` 迁入 `nib/actor/run`；
  - 严禁修改现有 Dapr Actor Type 名称与状态键。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/actor/run/*.go` | 迁移通用 `OperatorActor`、`RunActor` 与单测（全部 import 指向 `nib/*`），新增无 Git 钩子的 DAG 编排单测 |
| Modify | `internal/actor/run/` | 保留 `SofaRunHooks` 及指向 `nib/actor/run` 的过渡 type alias 与转发 |

---

## 3. 核心契约与验收标准

1. `nib/actor/run` 通过 `nibboundary ./nib/...` 零告警。
2. 纯 `nib/actor/run` 单测覆盖：静态 DAG 依赖推进、动态展开并发限流、协作暂停与恢复、`WAITING_HUMAN` 传播与取消清理。
3. 门禁验收：`go run scripts/check-go-quality.go` 全绿。
