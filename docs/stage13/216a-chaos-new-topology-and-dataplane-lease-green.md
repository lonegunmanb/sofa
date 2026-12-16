# 分片 216a：混沌套件新拓扑切换与数据面/租约类故障注入转绿

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 H（删除旧实现、全套混沌转绿与跨仓接入总验收）
> **前置依赖**：`195`、`215c`。
> **工作量预算**：`C=3, B=2, L=1 (≈600 LOC), S=3, G=2 => SWU=11`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  将 `tests/chaos` 多子网混沌编排切换至新架构外置集群拓扑，并先将数据面隔离与资源租约围栏类混沌用例全部转绿：
  1. 更新 `tests/chaos/compose.yaml` 与 `tests/chaos/compose_topology_test.go`，对齐独立 `nib server` + `nib worker`（挂载 `sofa-executor`）+ `sofa server --nib-endpoint` + 多子网 Toxiproxy + VersityGW + 只读 `nvidia-smi` 桩拓扑；
  2. 验证断网黑洞五项自检（`tests/chaos/network_selfcheck_test.go`）与虚拟 GPU `/tmp/gpu-fault` 掉卡降级在新拓扑下 100% 通过；
  3. 取消 `tests/chaos/pending_scenarios_test.go` 中**数据面与租约类** 3 项 `Pending` 标记并跑通：`TestPendingStaleAttemptLateWriteIsolation`（旧 Attempt 迟到写入落入旧 `g{Gen}-a{Attempt}` 前缀不覆盖新成果）、`TestPendingClosedClaimsThreePathClose`（三路径一致 `ClosedClaims`）、`TestPendingOutOfOrderClaimRelease`（乱序释放零孤儿 GPU 租约）。
- **严禁触碰的禁区**：
  - 严禁通过放宽断言或删除用例来“凑绿”；
  - 严禁在生产代码中引入任何测试后门（铁律 4）；
  - 其余控制面 Outbox/Ack/双键恢复类 `Pending` 用例与耗时标定留待 `216b`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `tests/chaos/compose.yaml`、`tests/chaos/compose_topology_test.go` | 切换至新 `nib server` + `nib worker` + `sofa server --nib-endpoint` 外置集群拓扑 |
| Modify | `tests/chaos/network_selfcheck_test.go` | 验证新拓扑下断网黑洞五项自检与虚拟 GPU 掉卡降级全绿 |
| Modify | `tests/chaos/pending_scenarios_test.go` | 取消 `StaleAttemptLateWriteIsolation`、`ClosedClaimsThreePathClose`、`OutOfOrderClaimRelease` 的 `Pending` 标记并升级为必过验收 |

---

## 3. 核心契约与验收标准

1. 新拓扑下 `TestPendingScenarioMatrixIsFullyBound`、断网五项自检、原基线回归组与上述 3 项数据面/租约混沌用例 100% 转绿。
2. 门禁验收：`go run scripts/check-go-quality.go` 全绿。
