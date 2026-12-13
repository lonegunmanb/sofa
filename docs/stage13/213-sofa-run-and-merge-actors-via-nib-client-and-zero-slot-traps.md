# 分片 213：`sofa.RunActor` 与 `MergeActor` 全面切换至 `nib/client` 及 0 槽位 Trap 收敛

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 G（`sofa` 双模式全面接入：内嵌 `--dev` 与外置 `--nib-endpoint`）
> **前置依赖**：`207`、`212`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  改造 `sofa` 控制面编排层（`internal/actor/run` 与 `internal/actor/gen/merge` / `contracts/actors/merge_spec.go`），使其全面通过标准 `nib/client` 驱动 `nib` 工作面，严格落实职责边界与终态确认协议：
  1. **统一经 `nib/client` 提交与控制任务（铁律 10）**：
     - `RunActor` 为每个工作节点、独立 QC、仲裁返工（递增 `Generation + 1` 提交新 `Task`）与 `Diverge` 多候选并行探索（独立 `OwnerRef.SubID`）生成纯 Go `model.TaskSpec`（含确定性 `TaskID`、`Executor: "sofa.worker.v1"`、`SecretRefs` 引用、`Resources`、`Payload`），经 `nib/client` 提交与控制（`SubmitTask`/`PauseTask`/`ResumeTask` 带 `(ControlVersion, DecisionID)`/`CancelTask`）；
     - `MergeActor` 移除对 `ProcessRegistryActor` 的直接槽位申请调用，改为通过 `nib/client` 提交 `Executor: "sofa.merge.v1"` 任务（同步更新 `contracts/actors/merge_spec.go` 并重新生成 + 校验 `scripts/verify-tla.sh`）；
  2. **死守 `AckTaskTerminal` 三步铁律时序（4.3 节，铁律 6）**：
     - `RunActor` / `MergeActor` 收到任务终态结果后：**① 若下游仍需消费输出制品，先建立 `sofa` 自有 `ArtifactPin` → ② 将终态采纳结果原子持久化写入上层 State Store → ③ 最后才调用 `AckTaskTerminal(TaskID, Generation)`**；
     - 长故障恢复后调 `GetTask` 收到 `NOT_FOUND` 时，比对原始持久化 `cmd.IssuedAt` 与 `7d - 2*MaxClockSkew`：未超 7 天窗口安全执行 `ReauthorizeSubmit`；已超 7 天窗口确定性转入 `RESULT_UNKNOWN`，严禁自动二次执行；
  3. **移除错误耦合与占槽旧轮询**：
     - **移除 `OnWorkerDead` 自发重派**：Worker 失联换机完全由 `nib.TaskActor`（`Attempt++`）自治接管，上层控制面只关心 `Generation` 级任务状态；
     - **移除旧版占槽 `TrapPoller` / `after` 占槽轮询**：按 1.2 节与 2.4 节收敛为控制面 0 槽位 Webhook Trap 与无空 Task 的 Decision Center Human Trap。
- **严禁触碰的禁区**：
  - 严禁在 `RunActor` / `MergeActor` 中保留任何绕过 `nib/client` 直连 `TaskActor` 或 `ProcessRegistryActor` 的内存捷径（铁律 10）；
  - 严禁颠倒 `AckTaskTerminal` 时序（先发 ACK 再写 State Store 或先发 ACK 再建自有 Pin 均属严重违例，铁律 6）；
  - 严禁手改 `internal/actor/gen/merge` 生成代码（铁律 11）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/actor/run/*.go` | 全面改经 `nib/client` 提交/暂停/双键恢复/取消/确认任务，落实三步 `AckTaskTerminal` 与 `RESULT_UNKNOWN` 裁决，移除 `OnWorkerDead` 自发重派与占槽 `TrapPoller`，收敛为 0 槽位 Webhook/Human Trap |
| Modify | `contracts/actors/merge_spec.go`、`internal/actor/merge/*.go`、`internal/actor/gen/merge/*` | 移除 `MergeActor` 直连 `ProcessRegistryActor`，改经 `nib/client` 驱动 `sofa.merge.v1` 并重新生成 + 校验 TLA+ 锁 |
| Modify | `verification/tla/generated/*` | 同步 `scripts/verify-tla.sh` 与 `proofs.lock.json` |
| Create/Modify | `internal/actor/run/*_test.go`、`internal/actor/gen/merge/*_test.go` | 覆盖 `AckTaskTerminal` 时序、7 天超期 `RESULT_UNKNOWN`、0 槽位 Webhook/Human Trap、Diverge 多 Task 与返工 `Generation + 1` 测试 |

---

## 3. 核心契约与验收标准

1. `RunActor` 与 `MergeActor` 不再直接向 `ProcessRegistryActor` 申请租约，也不再监听 `OnWorkerDead` 自发重派。
2. 单元测试显式验证 `AckTaskTerminal` 调用严格晚于自有 `ArtifactPin` 创建与 State Store 终态落盘；超过 `7d - 2*MaxClockSkew` 且 `GetTask == NOT_FOUND` 时进入 `RESULT_UNKNOWN` 不自动重跑。
3. `scripts/verify-tla.sh` 全模型通过；`go test ./internal/actor/run/... ./internal/actor/gen/merge/...` 全绿。
4. 门禁验收：`go run scripts/check-go-quality.go` 全绿。
