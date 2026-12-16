# 分片 215a：2.4 节存量职责迁移对等核对与缺口测试补齐

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 H（删除旧实现、全套混沌转绿与跨仓接入总验收）
> **前置依赖**：`214b`。
> **工作量预算**：`C=2, B=2, L=1 (≈1.0k LOC), S=2, G=0 => SWU=7`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在删除 `internal/legacy/{node,worker}` 之前，完成设计文档 2.4 节《删除旧 `NodeActor` 前的存量职责迁移归属核对表》的逐项自动化对等核对，并补齐所有缺失的新路径测试：
  1. 逐项核对全部 8 项存量行为在新架构下的自动化测试覆盖：
     - ① 二阶段持久化检查点与跨机恢复 → `nib.TaskActor` + `nib/checkpoint`
     - ② 任务级暂停、取消、资源租约申请与补偿释放 → `nib.TaskActor` + `nib.ProcessRegistryActor`（`ClosedClaims` + 预挂 Reminder `PendingReleases`）
     - ③ 人工提问挂起（Checkpoint-and-Exit）与留言插话排空 → `nib` Decision Center + `TaskActor`（`DECISION_ANSWERED` 双键握手）+ `Runtime.Decisions()`
     - ④ Sidecar Ask 原生会话 Fork 登记与配额看门狗 → `nib/session`（`Runtime.Sessions()`）
     - ⑤ 执行器内部 Gatekeeper 自检修订循环 → `sofa/internal/worker/runner`（`sofa.worker.v1`）
     - ⑥ 跨节点独立 QC 打回、仲裁（Arbitration）与 Merge 返工 → `sofa.RunActor` / `Arbitrator`（`Generation + 1`）
     - ⑦ Diverge 多候选分支并行探索与择优晋升 → `sofa.RunActor` 并发提交独立 `TaskSpec`（独立 `OwnerRef.SubID`）
     - ⑧ 后置门禁 → 控制面 0 槽位 Webhook Trap + 无空 Task Human Trap
  2. 新建 `tests/integration/legacy_parity_audit_test.go`（或在对应新包补齐缺失的回归单测），将 8 项核对结论与对应测试函数名逐一映射固化，确保删除旧栈零行为回归。
- **严禁触碰的禁区**：
  - 本片**严禁**删除 `internal/legacy/...` 文件或修改 `nib` 协议语义（删除动作留待 `215b`–`215c`）；
  - 若 2.4 节核对表中任意一项存在新路径覆盖缺口，严禁跳过，必须在本片补齐自动化测试。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `tests/integration/legacy_parity_audit_test.go` | 补齐并绑定 2.4 节全部 8 项存量职责的新路径自动化对等验证测试 |
| Create | `docs/stage13/215a-parity-checklist.md` | 记录 2.4 节 8 项职责与新路径测试函数名的逐项核对证据表 |

---

## 3. 核心契约与验收标准

1. `docs/stage13/215a-parity-checklist.md` 中全部 8 项均映射至真实可运行的新架构自动化测试，无空缺项。
2. 门禁验收：`go test ./tests/integration/... -run TestLegacyParityAudit` 与 `go run scripts/check-go-quality.go` 全绿。
