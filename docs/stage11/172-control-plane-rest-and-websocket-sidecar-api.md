# 分片 172：控制面 REST 端点、`WSHub` 旁路主题与 `supports_session_fork` 运行时投影（`internal/server`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [sidecar-ask-native-fork-design.md](./sidecar-ask-native-fork-design.md)（尤其 D1、D3、D4、D8）。
> **前置依赖**：`171`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **运行时能力投影**：在 `internal/server/session_runtime.go` 的 `SessionRuntimeStatus` 中新增 `SupportsSessionFork bool`（`json:"supports_session_fork"`，由 `LogEvent` 新增可选字段 `SupportsSessionFork *bool` 汇聚，未上报默认 `false`），供未来 UI Agent 无需额外请求即可在节点详情里判断控件显隐；
  2. **REST 端点**（挂在既有 `authed` 路由组下，复用 `SOFA_API_TOKEN`/`--dev` 鉴权）：
     - `POST /api/v1/runs/{run_id}/nodes/{node_id}/sidecar-ask`
       - 请求体：`{"question": "...", "session_role": "work|qc", "reset": false}`（`question` 非空必填；`session_role` 可选，省略取当前活跃角色；`reset` 可选默认 `false`）；
       - 校验节点存在且处于 `RUNNING` 态（否则返回 `409 Conflict`，`code: "NODE_NOT_RUNNING"`），根据节点状态定位活跃 `worker_app_id` 与 `epoch`，经 `WorkerDispatcher.SidecarAsk` 转发；
       - 错误码映射：
         - `UNSUPPORTED_CAPABILITY` → `422 Unprocessable Entity`
         - `SIDECAR_BUSY` → `409 Conflict`
         - `NODE_NOT_RUNNING` → `409 Conflict`
         - `SESSION_NOT_FOUND` → `404 Not Found`
         - Worker 不可达 → `503 Service Unavailable`
       - 成功返回 **`202 Accepted`**：`{"turn_id": "...", "sidecar_session_id": "...", "source_role": "...", "source_session_id": "..."}`。
     - `GET /api/v1/runs/{run_id}/nodes/{node_id}/sidecar-ask`
       - 节点非 `RUNNING` 时返回 `200 OK`：`{"running": false, "supported": false, "roles": [], "active": null, "turns": []}`；
       - 节点 `RUNNING` 时转发 `WorkerDispatcher.SidecarGet`，返回 `200 OK`（含各可用角色及其 `supports_session_fork`、当前活跃旁路会话元数据与内存问答历史 `turns`）。
     - `DELETE /api/v1/runs/{run_id}/nodes/{node_id}/sidecar-ask`
       - 节点 `RUNNING` 时转发 `WorkerDispatcher.SidecarReset` 并返回 `200 OK`（`{"closed": true|false}`）；非 `RUNNING` 时幂等返回 `200 OK`（`{"closed": false}`）。
  3. **WebSocket `WSHub` 透传**：
     - 订阅 `daemon.SidecarEventsTopic`（`"sofa.node.sidecar"`），在 `WSHub.HandlePubSubEvent` 中解析 `run_id` 并按 `run_id` 广播给订阅了该 topic（或默认全主题）的 WebSocket 客户端；
     - **严禁**把 `sofa.node.sidecar` 事件混入 `daemon.EventsTopic`（`sofa.events`）、`TimelineSeq`、或 `MCPEventJournalActor`。
  4. **单节点状态读取（无缓存绕过）**：路由定位目标 Worker 时直接读取 `NodeActor` 最新状态（不走陈旧缓存），绝不修改 `NodeActor` 状态机迁移逻辑。
- **严禁触碰的禁区**：
  - 严禁修改 `web/**` 前端代码；
  - 严禁修改 `RunActor`、`MergeActor`、`ProcessRegistryActor`、`MCPEventJournalActor` 与 `wontonsched`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/worker/daemon/daemon.go` | `LogEvent` 新增可选 `SupportsSessionFork *bool` 字段 |
| Modify | `internal/server/session_runtime.go` | `SessionRuntimeStatus` 新增 `SupportsSessionFork bool` 并在 `accumulateSessionRuntimeLine` 中汇聚 |
| Create | `internal/server/sidecar_handlers.go` | `handleSidecarAsk`、`handleSidecarGet`、`handleSidecarReset` 与标准 JSON 错误码映射 |
| Modify | `internal/server/server.go` & `backend` 接口 | 注册 3 条 REST 路由；在 `Backend` / `CachingBackend` 透传 `SidecarAsk`/`SidecarGet`/`SidecarReset`（写操作与实时查询均不缓存） |
| Modify | `internal/server/ws_hub.go` & Dapr PubSub 订阅注册处 | 订阅并按 `run_id` 转发 `sofa.node.sidecar` 事件 |
| Create | `internal/server/sidecar_handlers_test.go` | 覆盖 `202`/`404`/`409`/`422`/`503`、`GET` 状态与刷新历史、`DELETE` 幂等、以及 `WSHub` `sofa.node.sidecar` 主题隔离的单测与集成测试 |

---

## 3. 核心契约与验收标准

1. **错误体格式统一**：所有非 2xx 错误均返回 `{"code": "<ERROR_CODE>", "error": "<message>"}`（其中 `code` 为 `UNSUPPORTED_CAPABILITY` / `SIDECAR_BUSY` / `NODE_NOT_RUNNING` / `SESSION_NOT_FOUND` 等），便于后续 UI Agent、CLI 与 MCP 精确分支处理。
2. **WebSocket 隔离验证**：单测断言 `?topics=sofa.events` 的客户端**收不到** `sofa.node.sidecar` 事件；`?topics=sofa.node.sidecar` 的客户端只收到匹配 `run_id` 的旁路事件。
3. **测试验证**：`gofmt` + `go vet ./...` + `go test ./internal/server/... -count=1` + 全仓 `go test ./... -count=1` 全绿。
