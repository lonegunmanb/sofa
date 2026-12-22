# 分片 272（Phase 2）：Worker 优雅关机生命周期事件（WS / SEP-3415）与 CLI/WebUI 展示

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [worker-graceful-shutdown-and-evacuation-design.md](./worker-graceful-shutdown-and-evacuation-design.md)。
> **所属阶段**：Phase 2（可观测性与展示）
> **前置依赖**：`264`, `269`。
> **工作量预算**：`C=2, B=2, L=1 (事件路由与 UI/CLI 小幅展示增量), S=1, G=0 => SWU=6`（上限 `<=10`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 在 `nib/actor/registry/types.go`、`nib/server/evacuation.go`、`nib/server/ws.go` 与 `internal/server/mcp_event_ingestor.go` 中，将 `worker.shutdown_requested` 与 `worker.shutdown_completed` 转发为标准生命周期事件（`sofa.worker.events` WebSocket + SEP-3415 `sofa.worker.shutdown_requested` / `sofa.worker.shutdown_completed`），使运维、CLI `events watch` 与 MCP 订阅方可实时观测优雅关机排空进度。
  2. 在 `internal/cli/ops_cmd.go`（`sofa workers list`）与 `web/src/views/WorkersView.vue` 中识别 `nib.system/shutting-down` 污点，高亮展示 `Shutting Down` 状态徽章，便于与运维手动打的普通污点直观区分。
- **严禁触碰的禁区**：
  - 严禁修改 Phase 1 已验证的核心状态机、TLA+ 规格或 `ProcessStatus` 枚举；
  - 严禁阻塞 `EvacuationCoordinator` 主流程（事件广播必须 best-effort 非阻塞）；
  - 严禁破坏 `WorkersView.vue` 既有污点编辑/筛选与暗亮主题兼容。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/actor/registry/types.go` | 新增 `WorkerEventShutdownRequested` / `WorkerEventShutdownCompleted` 生命周期事件常量 |
| Modify | `nib/server/evacuation.go`、`nib/server/ws.go` | `EvacuationCoordinator` 处理完关机事件后通过 `WSHub` 广播至 `sofa.worker.events` |
| Modify | `internal/server/mcp_event_ingestor.go` | 映射 `shutdown_requested` / `shutdown_completed` 至 SEP-3415 事件日志 |
| Modify | `internal/cli/ops_cmd.go` | `sofa workers list` 对携带 `nib.system/shutting-down` 的 worker 标注 `SHUTTING_DOWN` 状态提示 |
| Modify | `web/src/views/WorkersView.vue` | 识别 `nib.system/shutting-down` 展示 `Shutting Down` 徽章 |
| Create | `nib/server/evacuation_events_test.go`、`web/src/views/__tests__/WorkersView.shutdown.spec.ts` | 验证 WS/SEP-3415 事件推送与前端 `Shutting Down` 徽章渲染 |

---

## 3. 验收门禁

- `go test -race ./nib/server/... ./internal/server/... ./internal/cli/...`
- `npm --prefix web test -- WorkersView`
- `go run ./scripts/check-go-quality.go`
