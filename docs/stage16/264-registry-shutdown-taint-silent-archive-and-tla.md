# 分片 264：`ProcessRegistryActor` 关机污点保护、静默归档与 `ProcessRegistry` TLA+ 模型

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [worker-graceful-shutdown-and-evacuation-design.md](./worker-graceful-shutdown-and-evacuation-design.md)（尤其是 §3.1、§3.2、§5）。
> **所属阶段**：Phase 1（核心协议与形式化验证）
> **前置依赖**：无。
> **工作量预算**：`C=2, B=1, L=2 (nib/actor/registry/domain + nib/actor/gen/registry 外科手术式增量), S=3, G=2 => SWU=10`（上限 `<=10`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 在 `nib/actor/registry/types.go` 定义 Stage 16 共享契约常量与 DTO：`TaintShuttingDown = "nib.system/shutting-down"`、`TopicWorkerShutdown = "nib.worker.shutdown"`、`WorkerShutdownEvent` / `ShutdownTaskRef`、`ArchiveShutdownWorkerReq/Resp` 及 `ClientStub.ArchiveShutdownWorker`；在 `UpdateTaintsReq` 新增内部字段 `AllowSystemTaintMutation bool`。
  2. 在 `nib/actor/registry/domain/logic.go` 实现：
     - **系统污点保护**：`UpdateTaints` / `buildTaintSet` 在 `!req.AllowSystemTaintMutation` 时，禁止外部 `Set`/`Remove`（如 `sofa workers untaint --all`）清除已存在的 `TaintShuttingDown`；
     - **静默归档纯域函数 `ArchiveShutdownWorker(st, pol, req, now)`**：校验 `ActiveSlots == 0` 与 `!hasLiveLeaseForProcess` 双重防线、携带 `TaintShuttingDown` 且非 `StatusDead`，执行 `clearDrainFor` + `delete(st.Processes, pid)`（不标 `DEAD`、不入队 `PendingDeadAcks`）；
     - **探活静默归档覆盖双态**：在 `Sweep` 与 `applyProbeOutcome` 中，对**无论是 `StatusHealthy`（超 `SuspectTimeout`）还是 `StatusSuspect`（发探针前或探针失败时）**、只要满足 `slices.Contains(proc.Taints, TaintShuttingDown) && proc.ActiveSlots == 0`，一律静默归档免标 `DEAD`；而 `ActiveSlots > 0` 时仍走常规 `SUSPECT -> DEAD` 崩溃兜底。
  3. 更新 `contracts/actors/registry_spec.go` 与 `nib/actor/gen/registry/logic.go`：
     - 新增 `WorkerShuttingDown map[string]bool`（约束 `WorkerShuttingDown[w] => WorkerTainted[w]` 防状态空间膨胀）；
     - 新增 `ArchiveShutdownWorker` 动作及 `OnLivenessSweep` 的 `SweepArchived` 明确投影分支，证明 `NoLiveLeaseOnArchivedWorker` 与 `ShutdownIdleNeverDead`；
     - 重新生成 `nib/actor/gen/registry/*.gen.go` 与 `verification/tla/generated/ProcessRegistry`，刷新 `proofs.lock.json` 并新增 `//go:build formal` 负向变异反例测试。
- **严禁触碰的禁区**：
  - 严禁新增 `ProcessStatus` 枚举值（保持 `HEALTHY` / `SUSPECT` / `DEAD` 三态不变）；
  - 严禁手改 `*.gen.go` 或 `verification/tla/generated/*.{tla,cfg}`；
  - 严禁在 `nib/actor/registry/domain` 引入违反 `hookspurity`（`HP001`–`HP005`）的依赖；
  - 严禁触碰 `TaskActor`、`TaskWorker` 或 `nib/server`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/actor/registry/types.go` | 新增 `TaintShuttingDown`、`TopicWorkerShutdown`、`WorkerShutdownEvent`、`ShutdownTaskRef`、`ArchiveShutdownWorkerReq`/`Resp`、`UpdateTaintsReq.AllowSystemTaintMutation` 及 `ClientStub.ArchiveShutdownWorker` |
| Modify | `nib/actor/registry/domain/logic.go` | 保护 `TaintShuttingDown` 防外部清除；新增 `ArchiveShutdownWorker`；修改 `Sweep` 与 `applyProbeOutcome` 在 `HEALTHY`/`SUSPECT` + `TaintShuttingDown && ActiveSlots == 0` 时静默归档 |
| Modify | `contracts/actors/registry_spec.go` | 新增 `WorkerShuttingDown` 控制投影（强约束为 `WorkerTainted` 子集）、`ArchiveShutdownWorker` 动作、`OnLivenessSweep` `SweepArchived` 分支及 2 条安全不变量 |
| Modify | `nib/actor/gen/registry/logic.go` | 绑定 `ArchiveShutdownWorker` 域桥接并同步 `WorkerShuttingDown` 与 `SweepArchived` 投影 |
| Regenerate | `nib/actor/gen/registry/domain_iface.gen.go`、`nib/actor/gen/registry/process_registry_actor.gen.go` | 通过 `sofa-spec-gen` 自动重新生成（严禁手改） |
| Regenerate | `verification/tla/generated/ProcessRegistry/*`、`verification/tla/generated/proofs.lock.json` | 通过 `sofa-spec-gen` + `./scripts/verify-tla.ps1 --update-lock` 刷新 |
| Create | `nib/actor/registry/domain/shutdown_archive_test.go` | 覆盖 `ArchiveShutdownWorker` 5 条路径、`untaint --all` 保护 `TaintShuttingDown`、`HEALTHY` 与 `SUSPECT` 双态 `Sweep` 静默归档 vs `ActiveSlots > 0` 崩溃兜底 |
| Create | `nib/specgen/formal_registry_shutdown_test.go` | `//go:build formal` 负向变异测试（注入 `ActiveSlots > 0` 误归档与 0 槽位关机 worker 误标 `DEAD` 变异，断言 TLC 精确报错） |

---

## 3. 实施要点与验收门禁

1. 验收命令：
   - `go test -race ./nib/actor/registry/... ./nib/actor/gen/registry/...`
   - `go run ./cmd/hookspurity ./nib/actor/registry/domain`
   - `go run ./cmd/nibboundary ./nib/...`
   - `./scripts/verify-tla.ps1`（`ProcessRegistry` 状态数 `<= 500k`）
   - `go test -tags=formal ./nib/specgen -run TestFormalRegistryShutdown`
