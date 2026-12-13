# 分片 216：全套混沌故障注入套件 100% 转绿与快测耗时标定

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 H（删除旧实现、全套混沌转绿与跨仓接入总验收）
> **前置依赖**：`195`、`215`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 取消阶段 A（`195`）`tests/chaos/pending_scenarios_test.go` 中的**全部 `Pending` 标记**，在全量新架构（四元组围栏 + 双维 `g{Gen}-a{Attempt}` 前缀、`ClosedClaims` + `ClaimDeadline`、`AckTaskTerminal` + `TerminalReceipt` + 7 天 `RESULT_UNKNOWN`、写前预挂 Reminder Outbox / `PendingReleases`、多子网 Toxiproxy + VersityGW + 只读 `nvidia-smi` 桩）下运行全套混沌故障注入测试；
  2. 逐项验证全部混沌用例 100% 转绿（覆盖 C1–C5 及 6.2 节断网五项行为自检）：
     - 断网黑洞（`toxi_w1_dapr`）五项行为自检（心跳停、Ping 败、进程活、判 `DEAD`、恢复旧写拒）；
     - 旧 Attempt 断网恢复后继续向已签发预签名 URL 写入（落入旧前缀，绝不覆盖新 Attempt 成果）；
     - 乱序 `Claim`/`Release` 与取消关闭（零孤儿 GPU 租约、`ClosedClaims` 生效）；
     - `toxi_redis` 闪断与 Outbox 首次 `SaveState` 后崩溃恢复（无漏事件）；
     - 完成通知丢失 + 上层崩溃恢复（`AckTaskTerminal` 防二次执行）；
     - 无物理 GPU 虚拟卡隔离与 `/tmp/gpu-fault` 掉卡降级；
  3. 在预热后使用快钟环境变量（`NIB_REGISTRY_HEARTBEAT_INTERVAL=400ms`、`NIB_REGISTRY_SUSPECT_TIMEOUT=1200ms`、`NIB_REGISTRY_PROBE_INTERVAL=400ms`、`NIB_REGISTRY_DEAD_THRESHOLD=2`、`NIB_OUTBOX_RETRY_BASE=200ms`）实测快速测试组总耗时与失联接管延迟（目标：总耗时 ≤ 60 秒、失联接管约 2 秒），标定并冻结耗时断言阈值与 `tests/chaos/README.md` 实测记录。
- **严禁触碰的禁区**：
  - 严禁通过放宽断言、删除 `Pending` 用例或跳过某项故障注入来“凑绿”；
  - 严禁在生产代码中引入任何测试后门（铁律 4）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `tests/chaos/pending_scenarios_test.go`（或并入主混沌套件） | 取消全部 `Pending` 标记，升级为全量必过混沌验收测试 |
| Modify | `tests/chaos/compose.yaml`（如需切换至新 `nib server`/`nib worker`/`sofa server --nib-endpoint` 拓扑） | 对齐新架构外置集群拓扑 |
| Modify | `tests/chaos/README.md` | 记录标定后的实测耗时与冻结阈值 |

---

## 3. 核心契约与验收标准

1. 全套混沌测试（含原基线组 + 原全部 `Pending` 项 + 断网五项自检）在多独立子网 Toxiproxy + VersityGW 环境下 100% 转绿通过。
2. 预热后快速测试组实测总耗时 ≤ 60 秒、失联接管耗时约 2 秒（实测标定并冻结阈值）。
3. 门禁验收：`go run scripts/check-go-quality.go` 全绿。
