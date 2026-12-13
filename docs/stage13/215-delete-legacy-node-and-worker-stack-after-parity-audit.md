# 分片 215：存量职责核对与彻底删除 `sofa/internal/legacy` 旧执行栈

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 H（删除旧实现、全套混沌转绿与跨仓接入总验收）
> **前置依赖**：`214`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **逐项核对设计文档 2.4 节《删除旧 `NodeActor` 前的存量职责迁移归属核对表》**，确认全部 8 项存量行为均已由新架构 100% 承接且有自动化测试覆盖：
     - ① 二阶段持久化检查点与跨机恢复 → `nib.TaskActor` + `nib/checkpoint`
     - ② 任务级暂停、取消、资源租约申请与补偿释放 → `nib.TaskActor` + `nib.ProcessRegistryActor`（`ClosedClaims` + 预挂 Reminder `PendingReleases`）
     - ③ 人工提问挂起（Checkpoint-and-Exit）与留言插话排空 → `nib` Decision Center + `TaskActor`（`DECISION_ANSWERED` 双键握手）+ `Runtime.Decisions()`
     - ④ Sidecar Ask 原生会话 Fork 登记与配额看门狗 → `nib/session`（`Runtime.Sessions()`）
     - ⑤ 执行器内部 Gatekeeper 自检修订循环 → `sofa/internal/worker/runner`（`sofa.worker.v1`）
     - ⑥ 跨节点独立 QC 打回、仲裁（Arbitration）与 Merge 返工 → `sofa.RunActor` / `Arbitrator`（`Generation + 1`）
     - ⑦ Diverge 多候选分支并行探索与择优晋升 → `sofa.RunActor` 并发提交独立 `TaskSpec`（独立 `OwnerRef.SubID`）
     - ⑧ 后置门禁 → 控制面 0 槽位 Webhook Trap + 无空 Task Human Trap
  2. **彻底删除旧实现与过渡兼容代码**：
     - 删除 `internal/legacy/node`（旧手写 6,100+ 行 `NodeActor`）；
     - 删除 `internal/legacy/worker/daemon`（旧 3,400+ 行 `WorkerDaemon`）与 `internal/legacy/worker/executor`（旧四动词执行栈）；
     - 清理阶段 B/C 遗留的过渡 `type` 别名与无用旧测试夹具；
  3. 确认全仓零 `internal/legacy` 引用残留，所有单测、集成测试与门禁全绿。
- **严禁触碰的禁区**：
  - 若 2.4 节核对表中任意一项存在功能缺口或未覆盖测试，严禁强行删除旧代码（必须先补齐对应新路径测试覆盖）；
  - 严禁在本片修改 `nib` 协议语义。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Delete | `internal/legacy/node/**` | 彻底删除旧手写 `NodeActor` |
| Delete | `internal/legacy/worker/**` | 彻底删除旧 `WorkerDaemon` 与旧四动词 `Executor` |
| Modify | 全仓残留过渡 `type` 别名与测试文件 | 清理过渡兼容代码并确认零 `internal/legacy` 引用 |

---

## 3. 核心契约与验收标准

1. 全仓检索 `internal/legacy` 引用数为 `0`。
2. 2.4 节全部 8 项存量职责均有明确的新路径测试覆盖并通过。
3. 门禁验收：`go test ./...`（排除需外部容器的专项标签）、`go run ./cmd/nibboundary ./nib/...`、`go run ./cmd/hookspurity ./nib/...` 与 `go run scripts/check-go-quality.go` 全绿。
