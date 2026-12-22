# 分片 265：`TaskActor` 疏散暂停归属（`evacuation` provenance）与隔离语义

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [worker-graceful-shutdown-and-evacuation-design.md](./worker-graceful-shutdown-and-evacuation-design.md)（尤其是 §3.3）。
> **所属阶段**：Phase 1（核心协议与形式化验证）
> **前置依赖**：无。
> **工作量预算**：`C=2, B=2, L=1 (nib/actor/task/domain ~1,242 LOC 外科手术式增量), S=3, G=0 => SWU=8`（上限 `<=10`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 在 `nib/actor/task/types.go` 与 `nib/actor/task/domain/state.go` 引入持久化 `PauseSource` 枚举（`""` / `PauseSourceManual` / `PauseSourceEvacuation` / `PauseSourceEstop`）与 `EvacuationProcessID string`；在 `PauseTaskReq` 增加可选 `Source` / `ExpectedProcessID`，在 `ResumeTaskReq` 增加可选 `Source` / `EvacuationProcessID`，并在 `GetTaskResp`（`nib/actor/task/types.go:322`）透出 `PauseSource` 与 `EvacuationProcessID`。
  2. 在 `nib/actor/task/domain/control.go` 实现 `evacuation` 暂停与恢复隔离语义：
     - `Pause(Source=evacuation)` **不消耗 `AppliedControlVersion`**，仅对 `rec.ProcessID == req.ExpectedProcessID` 且处于活跃态且非 `ManualPaused`/非 `Estop` 的任务生效；已 `PAUSED`/`WAITING_HUMAN`/`DECISION_ANSWERED`/终态一律拒绝；
     - 并发人工 `Pause` 或 `EstopGeneration > 0` 到来时，归属**单调升级**为 `manual`/`estop`、`ManualPaused = true` 并清空 `EvacuationProcessID`；
     - `Resume(Source=evacuation)` **不消耗 `AppliedControlVersion`**，仅当 `rec.Status == PAUSED && rec.PauseSource == PauseSourceEvacuation && rec.EvacuationProcessID == req.EvacuationProcessID && !rec.ManualPaused && rec.EstopGeneration == 0` 才允许恢复到 `QUEUED`（`Attempt++`），并清空 `PauseSource`/`EvacuationProcessID`。
  3. 同步更新 `nib/actor/task/domain/query.go` 填充 `GetTaskResp.{PauseSource,EvacuationProcessID}`。
  4. 说明：`nib/actor/gen/task/{actor.go,logic.go}` 已直接将 `*PauseTaskReq` / `*ResumeTaskReq` 透传给 `taskdomain`，且 `contracts/actors/task_spec.go` 中 `TaskCtrl.ControlVersion` 为非围栏投影，因此本片无需修改 `task_spec.go` 或 `nib/actor/gen/task/*`。
- **严禁触碰的禁区**：
  - 严禁改变既有手动 `Pause`/`Resume` 的 `ControlVersion` 严格递增校验；
  - 严禁破坏 `TaskActor` 既有 `ConfirmRelease`、`WaitForHuman` 或 `Cancel` 状态转移；
  - 严禁触碰 `ProcessRegistryActor`、`TaskWorker` 或 `sofa/internal/...`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/actor/task/types.go` | 新增 `PauseSource` 常量（`manual`/`evacuation`/`estop`）；扩展 `PauseTaskReq`、`ResumeTaskReq` 与 `GetTaskResp`（增加 `PauseSource`、`EvacuationProcessID`） |
| Modify | `nib/actor/task/domain/state.go` | `TaskRecord` 持久化新增 `PauseSource` 与 `EvacuationProcessID` 字段及 `Clone` 拷贝 |
| Modify | `nib/actor/task/domain/control.go` | `Pause` 与 `Resume` 增加 `PauseSourceEvacuation` 隔离路径与归属单调升级规则；`applyPause` / `pauseAlreadyPausingOrPaused` / `resumeStatus` 同步维护 `PauseSource` |
| Modify | `nib/actor/task/domain/query.go` | `GetTask` 填充 `GetTaskResp.PauseSource` 与 `GetTaskResp.EvacuationProcessID` |
| Create | `nib/actor/task/domain/evacuation_pause_test.go` | 覆盖全部归属隔离矩阵（已手动暂停零误触、存量 `ManualPaused=true && PauseSource=""` 兼容隔离、终态/等待人工零误触、`ExpectedProcessID` 不匹配拒绝、排空中叠加手动暂停/E-Stop 单调升级、恢复后零残留、不破坏上层 `ControlVersion` 单调性） |

---

## 3. 实施要点与验收门禁

1. 历史持久化数据向下兼容：旧 JSON 中 `PauseSource == ""` 但 `ManualPaused == true` 的记录视同 `PauseSourceManual`，绝不允许被 `Resume(Source=evacuation)` 恢复。
2. 验收命令：
   - `go test -race ./nib/actor/task/... ./nib/actor/gen/task/...`
   - `go run ./cmd/hookspurity ./nib/actor/task/domain`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
