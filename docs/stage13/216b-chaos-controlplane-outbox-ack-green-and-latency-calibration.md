# 分片 216b：控制面可靠性混沌用例全绿与快测耗时标定冻结

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 H（删除旧实现、全套混沌转绿与跨仓接入总验收）
> **前置依赖**：`216a`。
> **工作量预算**：`C=3, B=2, L=1 (≈500 LOC), S=3, G=2 => SWU=11`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  清零 `tests/chaos/pending_scenarios_test.go` 剩余全部 `Pending` 标记，并完成快钟环境变量下的实测耗时标定与冻结：
  1. 取消剩余 4 项控制面可靠性 `Pending` 标记并 100% 转绿：`TestPendingAckTaskTerminalPreventsRerun`（完成通知丢失 + 上层崩溃恢复防二次执行）、`TestPendingOutboxFirstCrashRecovery`（Outbox 首次 `SaveState` 后崩溃恢复无漏事件）、`TestPendingOutboxSurvivesRedisFlash`（`toxi_redis` 闪断恢复）、`TestPendingDecisionDoubleKeyResume`（`DECISION_ANSWERED` 双键恢复栅栏）；
  2. 在预热后使用快钟环境变量（`NIB_REGISTRY_HEARTBEAT_INTERVAL=400ms`、`NIB_REGISTRY_SUSPECT_TIMEOUT=1200ms`、`NIB_REGISTRY_PROBE_INTERVAL=400ms`、`NIB_REGISTRY_DEAD_THRESHOLD=2`、`NIB_OUTBOX_RETRY_BASE=200ms`）实测快速测试组总耗时与失联接管延迟（目标：总耗时 ≤ 60 秒、失联接管约 2 秒）；
  3. 冻结耗时断言阈值并在 `tests/chaos/README.md` 记录实测数据。
- **严禁触碰的禁区**：
  - 严禁通过放宽断言、删除 `Pending` 用例或跳过某项故障注入来“凑绿”；
  - 严禁在生产代码中引入任何测试后门（铁律 4）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `tests/chaos/pending_scenarios_test.go` | 取消剩余 4 项控制面可靠性 `Pending` 标记，达成 0 个 `Pending` 项 |
| Modify | `tests/chaos/README.md` | 记录快钟标定实测耗时、失联接管延迟与冻结阈值 |

---

## 3. 核心契约与验收标准

1. 全套混沌测试（含原基线组 + 原全部 7 项 `Pending` 用例 + 断网五项自检）在多独立子网 Toxiproxy + VersityGW 环境下 100% 转绿，剩余 `Pending` 项数为 `0`。
2. 预热后快速测试组实测总耗时 ≤ 60 秒、失联接管耗时约 2 秒（实测标定并冻结阈值）。
3. 门禁验收：`go run scripts/check-go-quality.go` 全绿。
