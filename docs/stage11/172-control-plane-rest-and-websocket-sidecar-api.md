# 分片 172：控制面 REST 端点、`WSHub` 旁路主题与背压保护（`internal/server`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [sidecar-ask-native-fork-design.md](./sidecar-ask-native-fork-design.md)（尤其 D1、D3、D4、D8）。
> **前置依赖**：`171`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **能力与历史唯一真源（解耦主日志）**：**不修改** `daemon.LogEvent` 与 `SessionRuntimeStatus`；前端与外部调用方在节点 `RUNNING` 期间统一通过 **`GET /api/v1/runs/{run_id}/nodes/{node_id}/sidecar-ask`** 实时查询各角色 `supports_session_fork` 状态、当前活跃旁路会话及内存问答历史（零 `BlobStore` 刷盘延迟）。
  2. **`Backend` / `CachingBackend` 接线**：
     - 在 `internal/server/handlers.go` 的 `Backend` 接口新增 `SidecarAsk`、`SidecarGet`、`SidecarReset`（入参包含 `workerAppID` 与对应 `daemon.Sidecar*Request`）；
     - `daprBackend` 复用 `b.client()` 调用 `daemon.InvokeSidecarAsk/Get/Reset`；`CachingBackend`（`internal/server/state_cache.go`）无缓存直通转发；
     - 同步为全仓未采用接口匿名嵌入的两个存量 `Backend` 实现补齐 `SidecarAsk` / `SidecarGet` / `SidecarReset` 方法（确保本片独立跑通全仓 `go vet ./...` 与 `go test ./... -count=1`）：
       - `internal/uidemo/backend.go` 的 `*DemoBackend`（`SidecarGet` 返回 `running: false, supported: false`；`SidecarAsk` 返回 `&daemon.SidecarRPCError{Code: daemon.SidecarErrUnsupported, Message: "sidecar ask is not available in uidemo"}`；`SidecarReset` 返回 `closed: false`）；
       - `internal/server/server_test.go` 的 `*memBackend`（支持测试注入回调或默认返回 `NODE_NOT_RUNNING` / 空状态）。
  3. **REST 端点**（挂在既有 `authed` 路由组下，复用 `SOFA_API_TOKEN`/`--dev` 鉴权）：
     - 统一前置校验顺序：
       1. 校验 `run_id` 与 `node_id` 存在（分别返回 `404 RUN_NOT_FOUND` / `404 NODE_NOT_FOUND`）；
       2. 非 `worker` 节点（如 `merge`）快速拦截：`POST` 返回 `422 UNSUPPORTED_CAPABILITY`，`GET` 返回 `200`（`{"running": false, "supported": false, "roles": [], "active": null, "turns": []}`），`DELETE` 返回 `200`（`{"closed": false}`）；
       3. 无缓存直读 `NodeActor.GetNodeState(ctx, runID, canonicalAddr)`，使用真实字段 **`st.WorkerAppID`** 与 **`st.CurrentEpoch`** 校验 `st.Status == node.NodeStatusRunning && strings.TrimSpace(st.WorkerAppID) != "" && st.CurrentEpoch > 0`（否则 `POST` 返回 `409 NODE_NOT_RUNNING`，`GET` 返回 `running: false`，`DELETE` 幂等返回 `closed: false`），并将 `st.CurrentEpoch` 填入发往 Worker 的请求做 Epoch 围栏校验；
     - `POST /api/v1/runs/{run_id}/nodes/{node_id}/sidecar-ask`：
       - 请求体：`{"question": "...", "session_role": "work|qc", "reset": false}`（`question` 去空白后非空必填；`session_role` 仅允许空/`"work"`/`"qc"`，否则 `400 INVALID_ARGUMENT`）；
       - 成功返回 **`202 Accepted`**：`{"turn_id": "...", "sidecar_session_id": "...", "source_role": "...", "source_session_id": "..."}`；
     - `GET /api/v1/runs/{run_id}/nodes/{node_id}/sidecar-ask` → `200 OK`；
     - `DELETE /api/v1/runs/{run_id}/nodes/{node_id}/sidecar-ask` → `200 OK`（`{"closed": true|false}`）。
  4. **统一结构化错误体**：所有非 2xx 错误通过 `writeCodedJSONError(w, status, code, msg)` 输出 `{"code": "<code>", "error": "<message>"}`，冻结完整错误码：
     - `400`: `INVALID_ARGUMENT`
     - `404`: `RUN_NOT_FOUND`、`NODE_NOT_FOUND`、`SESSION_NOT_FOUND`
     - `409`: `NODE_NOT_RUNNING`、`SIDECAR_BUSY`
     - `422`: `UNSUPPORTED_CAPABILITY`
     - `503`: `WORKER_UNAVAILABLE`
  5. **`WSHub` 旁路主题订阅、字段映射与背压保护**：
     - 在 `ws_hub.go` 的 `pubSubSubscriptions()` 新增 `{topic: daemon.SidecarEventsTopic, route: "/pubsub/sofa-node-sidecar", ...}`；确认 `observeForEvents` 对 `daemon.SidecarEventsTopic` 直接忽略（零写入 `MCPEventJournalActor`）；
     - 在 `HandlePubSubEvent` 解析 `daemon.SidecarEventsTopic` 时，**显式将 `SidecarEvent.Kind` 映射为 `WSEvent.Type`** 并按 `SidecarEvent.RunID` 路由广播；
     - 在 `isDroppableStreamingFrame(ev WSEvent)` 中新增 `ev.Topic == daemon.SidecarEventsTopic` 分支：仅当 `ev.Type == "sidecar.delta" || ev.Type == "sidecar.reasoning_delta"` 返回 `true`（背压丢弃增量帧而不踢断客户端），其余控制帧（`sidecar.turn_started`、`sidecar.tool_start`、`sidecar.tool_complete`、`sidecar.turn_completed`、`sidecar.turn_failed`、`sidecar.session_closed`）均返回 `false` 绝不丢弃。
- **严禁触碰的禁区**：
  - 严禁修改 `internal/worker/daemon/daemon.go`、`internal/server/session_runtime.go`、`web/**`；
  - 严禁修改 `RunActor`、`MergeActor`、`ProcessRegistryActor`、`MCPEventJournalActor` 与 `wontonsched`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `internal/server/sidecar_handlers.go` | `handleSidecarAsk`、`handleSidecarGet`、`handleSidecarReset`、非 `worker` 拦截、`*daemon.SidecarRPCError` → HTTP `400/404/409/422` 与传输错误 → `503 WORKER_UNAVAILABLE` 映射 |
| Modify | `internal/server/handlers.go`、`state_cache.go`、`server.go` | `Backend` 接口与 `daprBackend` / `CachingBackend` 新增 `SidecarAsk`/`SidecarGet`/`SidecarReset`；注册 3 条 REST 路由 |
| Modify | `internal/server/server_test.go`、`internal/uidemo/backend.go` | 为非匿名嵌入的 `*memBackend` 与 `*DemoBackend` 补齐 3 个 `Backend` 接口方法，保证全仓编译与存量测试通过 |
| Modify | `internal/server/ws_hub.go` | `pubSubSubscriptions()` 订阅 `daemon.SidecarEventsTopic`；`HandlePubSubEvent` 映射 `WSEvent.Type = ev.Kind`；`isDroppableStreamingFrame` 放行旁路 delta；确认 `observeForEvents` 忽略旁路主题 |
| Create | `internal/server/sidecar_handlers_test.go` | 覆盖 `202`/`400`/`404`/`409`/`422`/`503`（区分 `*SidecarRPCError` 与 Dapr 传输不可达）、非 `worker` 节点拦截、`GET` 能力与历史、`DELETE` 幂等、`WSHub` 隔离与慢客户端背压不断连测试 |

---

## 3. 核心契约与验收标准

1. **WebSocket 隔离与背压验证**：单测断言 `?topics=sofa-events` 的客户端**收不到** `sofa.node.sidecar` 事件；`?topics=sofa.node.sidecar` 的客户端只收到匹配 `run_id` 的旁路事件；慢客户端缓冲满时丢弃 `sidecar.delta` / `sidecar.reasoning_delta` 而**不断开连接**，且 `sidecar.turn_completed` 必达。
2. **测试验证**：`gofmt` + `go vet ./...` + `go test ./internal/server/... -count=1` + 全仓 `go test ./... -count=1` 全绿。
