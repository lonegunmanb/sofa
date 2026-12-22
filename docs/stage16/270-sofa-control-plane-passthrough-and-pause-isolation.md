# 分片 270：`sofa` 控制面（嵌入式 + 分布式）接线透传与 #149/#150 隔离适配

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [worker-graceful-shutdown-and-evacuation-design.md](./worker-graceful-shutdown-and-evacuation-design.md)（尤其是 §3.1–§3.3、§4）。
> **所属阶段**：Phase 1（核心协议与形式化验证）
> **前置依赖**：`269`。
> **工作量预算**：`C=2, B=2, L=2 (internal/cli/server_cmd.go + internal/server/server.go + internal/actor/run 外科手术式挂接), S=3, G=0 => SWU=9`（上限 `<=10`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **修复嵌入式 `sofa server --dev` PubSub 订阅断路**：在 `internal/server/server.go`（L650–687 Dapr 内部回调订阅装配处）增加对 `registry.TopicWorkerShutdown` 的订阅，并在 `internal/cli/server_cmd.go`（`newEmbeddedNibServer`，L804–836）将事件转发至嵌入的 `nibSrv.HandleWorkerShutdownEvent`，确保 `sofa server --dev` 下 `EvacuationCoordinator` 完整工作。
  2. **打通嵌入式与分布式 `--nib-endpoint` 的 #149 全局暂停隔离**：
     - `OperatorActor` 在开启/关闭 #149 全局 `SystemPause` 时，同步通过 `nib` 客户端调用 `SetAutoResumeBlocked(true/false)`（与 `#150 SetEmergencyStop` 完全对称，同时支持嵌入式与多机分布式部署！）；
     - 确认 `internal/actor/run/nib_task_bridge.go` 的 `Pause` 显式携带 `Source: task.PauseSourceManual`、`PauseForEstop` 显式携带 `Source: task.PauseSourceEstop`，确保 #149/#150 与人工暂停均能跨进程单调升级 `TaskActor.PauseSource`。
  3. **审计并适配 `internal/actor/run/run_actor.go`**：
     - 确认底层 `TaskActor` 因 `worker_evacuation` 经历 `RUNNING -> PAUSING -> PAUSED -> QUEUED -> RUNNING` 迁移时，`RunActor` 不误标 `FAILED` 或手动 `PAUSED`，且 `Attempt` 递增与后续人工 `ControlVersion` 校验 100% 兼容。
- **严禁触碰的禁区**：
  - 严禁修改 `OperatorActor` 既有 #149/#150 的外部 REST/CLI/MCP 契约；
  - 严禁让 `nib/...` 反向依赖 `sofa/internal/...`；
  - 严禁触碰 `web/` 前端或 TLA+ 模型。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/client/client.go`、`internal/server/server.go`、`internal/cli/server_cmd.go` | `nib/client` 增加 `SetAutoResumeBlocked` HTTP 封装；嵌入式 `sofa server` 订阅 `registry.TopicWorkerShutdown` 并转发至 `nibSrv.HandleWorkerShutdownEvent`；同步接通 `OperatorActor` 到 `SetAutoResumeBlocked` |
| Modify | `internal/actor/run/operator_actor.go` | #149 `SystemPause` 开启/关闭时同步工作面 `SetAutoResumeBlocked(true/false)`（分布式与嵌入式一致） |
| Modify | `internal/actor/run/nib_task_bridge.go`、`internal/actor/run/run_actor.go` | `Pause`/`PauseForEstop` 显式传递 `PauseSourceManual`/`PauseSourceEstop`；补齐底层 `evacuation` 迁移期间的 `RunActor` 状态守卫 |
| Create | `internal/actor/run/stage16_evacuation_isolation_test.go` | 覆盖 4 条核心隔离测试：迁移不破坏 `RunActor` `ControlVersion`、排空期叠加手动 `PauseRun` 不误恢复、排空期叠加 #149 `SystemPause`（同步 `AutoResumeBlocked`）阻断自动恢复、排空期叠加 #150 `E-Stop` 阻断自动恢复 |

---

## 3. 实施要点与验收门禁

1. 验收命令：
   - `go test -race ./internal/actor/run/... ./internal/server/... ./internal/cli/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
