# 分片 213d：`RunActor` 0 槽位 Trap 收敛（移除旧占槽 `TrapPoller`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 G（`sofa` 双模式全面接入：内嵌 `--dev` 与外置 `--nib-endpoint`）
> **前置依赖**：`213a`、`213c`。
> **工作量预算**：`C=2, B=2, L=3 (≈2.8k LOC), S=2, G=0 => SWU=9`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  按设计文档 1.2 节与 2.4 节完成 `after` 链路的 0 槽位 Trap 收敛，彻底消除旧版占槽轮询：
  1. 移除 `after_chain_poll.go` 与 `after_slot_manager.go` 中向 `ProcessRegistryActor` 申请 Worker 槽位进行 `TrapPoller` / `after` 占槽轮询的路径；
  2. 将后置门禁收敛为控制面 0 槽位 Webhook Trap 与无空 Task 的 `nib` Decision Center Human Trap（通过 `nib/client` 发起/查询决策，不占用任何 Worker 租约）。
- **严禁触碰的禁区**：
  - 严禁在 `after` 链路中保留任何向 `ProcessRegistryActor` 申请槽位的占槽轮询调用；
  - 严禁为 Human Trap 创建占槽空 `Task`；
  - 严禁在本片修改 `internal/cli/server_cmd.go` 或 `internal/server/`（留待 `214a`–`214b`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/actor/run/after_chain.go` | 将后置门禁切换为控制面 0 槽位 Webhook Trap 与 Decision Center Human Trap |
| Modify | `internal/actor/run/after_chain_poll.go` | 移除旧版占槽 `TrapPoller` 槽位租约依赖，收敛为无槽位状态推进 |
| Delete/Modify | `internal/actor/run/after_slot_manager.go` | 移除旧 `after` 占槽租约管理器 |
| Modify | `internal/actor/run/after_taints_test.go`、`internal/actor/run/self_host_pipeline_test.go` | 覆盖 0 槽位 Webhook/Human Trap 与零 Registry 槽位占用断言 |

---

## 3. 核心契约与验收标准

1. `internal/actor/run` 中不再存在任何占槽 `TrapPoller` 或向 `ProcessRegistryActor` 申请槽位的 `after` 逻辑。
2. Webhook Trap 与 Human Trap 全程 0 Worker 槽位占用、0 空 `Task` 创建，门禁触发与决策恢复正常闭环。
3. 门禁验收：`go test ./internal/actor/run/...` 与 `go run scripts/check-go-quality.go` 全绿。
