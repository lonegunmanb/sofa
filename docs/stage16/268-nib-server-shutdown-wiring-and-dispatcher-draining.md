# 分片 268：`nib/server` 关机接线、`Dispatcher` `WORKER_DRAINING` 适配与工作面 `AutoResumeBlocked` 锁存

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [worker-graceful-shutdown-and-evacuation-design.md](./worker-graceful-shutdown-and-evacuation-design.md)（尤其是 §3.1、§3.2）。
> **所属阶段**：Phase 1（核心协议与形式化验证）
> **前置依赖**：`264`, `267`。
> **工作量预算**：`C=2, B=3, L=1 (nib/server + nib/actor/registry/domain 轻量增量), S=2, G=0 => SWU=8`（上限 `<=10`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **工作面 `AutoResumeBlocked` 锁存（支持分布式 #149 全局暂停隔离）**：仿照 `#150` `EmergencyStop`（纯域状态、不进 `RegistryCtrl`、零 TLA+ 状态膨胀），在 `ProcessRegistryActor` 增加 `SetAutoResumeBlocked(ctx, *SetAutoResumeBlockedReq)` / `GetAutoResumeBlocked(ctx)`（持久化 `st.AutoResumeBlocked bool`）并在 `nib/server` 暴露对应 REST 端点（`PUT /api/v1/system/auto-resume-blocked`），使分布式 `sofa server --nib-endpoint` 与嵌入式 `sofa server --dev` 都能统一阻断全局刹车期间的自动恢复。
  2. **`Dispatcher` 适配 `503 WORKER_DRAINING` 与 `Wake()`**：
     - 在 `nib/server/dispatcher.go:dispatchGranted`（L401–411）识别 `503 WORKER_DRAINING` 拒绝，**跳过 `reportSuspect`**（防止正在排空的 worker 被提前标 `SUSPECT`），仍正常回滚本次发射并释放租约改派；
     - 为 `Dispatcher` 新增非阻塞 `Wake()` 方法，供疏散协调器在 `TrackTask` 后立即唤醒调度循环。
  3. **`nib/server` 适配器与关机 PubSub 路由骨架**：
     - 在 `nib/server/interfaces.go` 与 `nib/server/adapters.go` 补齐 `RegistryClient.{ArchiveShutdownWorker,SetAutoResumeBlocked,GetAutoResumeBlocked}` 与 `TaskClient.{PauseTask,ResumeTask,GetTask}`；
     - 在 `nib/server/server.go` 的 `pubSubSubscriptions()` 注册 `registry.TopicWorkerShutdown`（route `/pubsub/nib-worker-shutdown`），并导出 `(*Server).HandleWorkerShutdownEvent(ctx, rawData)` 供嵌入式 `internal/server/server.go` 复用。
- **严禁触碰的禁区**：
  - 严禁将 `AutoResumeBlocked` 放进 `RegistryCtrl`（零 TLA+ 状态空间影响）；
  - 严禁在本片编写完整异步疏散编排逻辑（留给分片 `269`）；
  - 严禁触碰 `sofa/internal/...`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/actor/registry/types.go`、`nib/actor/registry/domain/state.go`、`nib/actor/gen/registry/actor.go` | 新增持久化 `AutoResumeBlocked bool` 与 `SetAutoResumeBlocked`/`GetAutoResumeBlocked` RPC（纯域状态，零 TLA+ 变更） |
| Modify | `nib/server/dispatcher.go` | `dispatchGranted` 识别 `WORKER_DRAINING` 跳过 `reportSuspect`；新增非阻塞 `Wake()` |
| Modify | `nib/server/interfaces.go`、`nib/server/adapters.go` | 扩展 `RegistryClient` 与 `TaskClient` 接口及 Dapr 适配器 |
| Modify | `nib/server/server.go`、`nib/server/handlers.go` | 注册 `registry.TopicWorkerShutdown` 订阅、导出 `HandleWorkerShutdownEvent`、暴露 `PUT /api/v1/system/auto-resume-blocked` 端点 |
| Create | `nib/server/dispatcher_draining_test.go` | 验证 `503 WORKER_DRAINING` 不调用 `reportSuspect`、`Wake()` 立即唤醒调度、`AutoResumeBlocked` 持久化与 REST 端点 |

---

## 3. 实施要点与验收门禁

1. 验收命令：
   - `go test -race ./nib/actor/registry/... ./nib/actor/gen/registry/... ./nib/server/...`
   - `go run ./cmd/hookspurity ./nib/actor/registry/domain`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
