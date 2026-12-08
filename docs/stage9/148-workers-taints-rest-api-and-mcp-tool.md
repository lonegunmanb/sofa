# 分片 148：Worker 污点管理 REST API（`GET / PUT / PATCH`）与 MCP 读写能力扩展（`sofa_update_worker_taints` & `sofa://workers/capacity`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [worker-taints-tolerations-and-lifecycle-events-design.md](./worker-taints-tolerations-and-lifecycle-events-design.md) §2.6。
> **前置依赖**：`145`（`ProcessRegistryActor.UpdateTaints`、`ProcessRecord.Taints` 与 `PlacementRejections.Tainted`）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：在纯 Go 控制面 HTTP 服务层与 `/mcp` Streamable HTTP 层交付 100% 同构的 Worker 污点观测与原子写操作：
  1. **只读视图扩展（`GET /api/v1/workers` 与 MCP Resource `sofa://workers/capacity`）**：
     - `WorkerView` 新增 `Taints []string`（`json:"taints"`，始终非 `nil`、升序去重，无污点时序列化为 `[]` 而非 `null`）；
     - `PlacementRejectionsView` 新增 `Tainted int`（`json:"tainted"`）；
     - `--ui-demo` 演示夹具（`internal/uidemo/workers.go`）支持在内存修改演示节点的 `Taints` 并为初始演示节点配置真实污点样本（如一台带 `["canary"]` 污点）。
  2. **REST 污点写端点（挂载在 `/api/v1` Bearer 鉴权与 `originAntiCSRFMiddleware` 路由组下）**：
     - `PUT /api/v1/workers/{process_id}/taints`：请求体 `{"taints": ["..."]}`（用 `Taints *[]string` 解码：**缺省 `"taints"` 字段如 `{}` 或传 `{"taints": null}` 一律返回 `400 Bad Request`**；显式传空数组 `{"taints": []}` 清空污点返回 `200 OK`；开启 `DisallowUnknownFields` 拒绝未知 JSON 字段，请求体上限 `64 KiB`）；
     - `PATCH /api/v1/workers/{process_id}/taints`：请求体 `{"add": ["..."], "remove": ["..."]}`（校验 `add` 与 `remove` 无交集；**当 `len(add) == 0 && len(remove) == 0` 如 `{}` 时，固定按幂等空操作直接返回当前快照 `200 OK`，不写盘、不发事件**）；
     - 消费者接口平滑扩展：在 `internal/server/workers_handlers.go` 保持 `WorkerLister` 只读兼容的同时，定义可选写接口 `WorkerTaintUpdater`（或扩展接口）：若 `s.cfg.Workers` 未配置或未实现 `UpdateTaints`，写接口返回 `503 Service Unavailable`（保证全仓仅实现了只读 `ListProcesses` 的旧 `WorkerLister` 测试桩 **0 编译破坏**！）；
     - 错误码精确映射：污点格式非法 / 超 `64` 上限 / `PUT` 缺省或 `null` `taints` / `add ∩ remove != ∅` / 空 `process_id` → `400 Bad Request`；`errors.Is(err, registry.ErrWorkerNotFound)` → `404 Not Found`；`errors.Is(err, registry.ErrWorkerDead)` → `409 Conflict`。
  3. **MCP 控制面第 12 个写工具 `sofa_update_worker_taints`（对已鉴权 `/mcp` 客户端默认开放）**：
     - 在 `internal/mcpserver/types.go` 的 `Service` 接口新增 `MCPUpdateWorkerTaints(ctx context.Context, q UpdateWorkerTaintsQuery) (*WorkerTaintsResult, error)`；
     - 在 `internal/mcpserver/tools_write.go` 注册 `ToolUpdateWorkerTaints = "sofa_update_worker_taints"`（使用 `idempotentAnnotations("Update worker taints")`），入参 `{ process_id: string, mode: "add" | "remove" | "set", taints?: string[] }`：
       - `process_id` 空白、`mode` 不在 `{"add", "remove", "set"}`、或 `mode` 为 `"add"`/`"remove"` 但 `len(taints) == 0` → 返回顶层 JSON-RPC `-32602 InvalidParams`；
       - `mode == "set"` 且省略 `taints` 或传 `[]` → 清空全部污点；
       - 委托 `internal/server/mcp_write_port.go` 与 REST 共享的底层编排函数执行，业务级 `404` / `409` 按既有约定映射为可读工具错误结果。
- **严禁触碰的禁区**：
  - **严禁**在本分片修改 `internal/cli/*`（在分片 `150` 交付）或 `web/*`（在分片 `151` 交付）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/server/workers_handlers.go`、`server.go` | `WorkerView.Taints`、`PlacementRejectionsView.Tainted`、`WorkerTaintUpdater`、`WorkerTaintsResponse`、`handlePutWorkerTaints`、`handlePatchWorkerTaints` 及路由注册 |
| Modify | `internal/server/mcp_write_port.go` | 实现 `(*Server).MCPUpdateWorkerTaints`，复用与 REST 完全一致的校验与 `UpdateTaints` 编排 |
| Modify | `internal/mcpserver/types.go`、`tools_write.go` | `Service.MCPUpdateWorkerTaints`、`UpdateWorkerTaintsQuery`、`WorkerTaintsResult` 与 `sofa_update_worker_taints` 工具注册 |
| Modify | `internal/uidemo/workers.go` | 为 `--ui-demo` 内存 `WorkerLister` 实现 `UpdateTaints` 线程安全内存状态更新，便于本地 UI 交互演示 |
| Modify | `internal/server/workers_test.go`、`mcp_write_tools_test.go`、`internal/mcpserver/mcpserver_write_test.go` | REST `GET/PUT/PATCH` 全状态码（`200`/`400`/`401`/`403`/`404`/`409`/`503`）与 MCP `sofa_update_worker_taints` + `sofa://workers/capacity` 单测 |

---

## 3. 保姆级 TDD 执行步骤

### Step 1（Red）：编写失败单测

1. **`internal/server/workers_test.go`**：
   - `GET /api/v1/workers`：无污点机器 JSON 精确含 `"taints":[]`，有污点机器含升序 `"taints":["canary","upgrading"]`，`PendingClaims[0].LastRejections.Tainted` 准确映射；
   - `PUT /api/v1/workers/gpu-1/taints`：设置 `["upgrading"]` 返 `200`（当 `active_slots == 0` 时 `drained: true`，当 `active_slots > 0` 时 `drained: false`）；再传 `{"taints": []}` 清空返 `200`（`taints: []`, `previous_taints: ["upgrading"]`, `drained: false`）；**传 `{}` 或 `{"taints": null}` 返 `400`**；
   - `PATCH /api/v1/workers/gpu-1/taints`：`{"add": ["b", "a"], "remove": ["c"]}` 原子合并；**传空操作 `{}` 幂等返 `200`**；同请求 `{"add": ["a"], "remove": ["a"]}` 返 `400`；非法污点 `"bad taint"` 返 `400`；未知 `process_id` 返 `404`；`DEAD` 机器返 `409`；未携带 Bearer Token（非 `--dev`）返 `401`；跨站 `Origin: https://evil.example` 返 `403`。
2. **`internal/mcpserver/mcpserver_write_test.go` & `internal/server/mcp_write_tools_test.go`**：
   - 通过真实 MCP 客户端调用 `tools/list` 确认新增 `sofa_update_worker_taints`（`readOnlyHint == false`, `idempotentHint == true`）；
   - 调用 `sofa_update_worker_taints` 依次执行 `add`、`remove`、`set`（含 `set: []` 清空），随即读取 `resources/read` `sofa://workers/capacity` 验证 `taints` 实时一致；
   - 校验非法 `mode: "toggle"` 或 `mode: "add", taints: []` 返回 JSON-RPC `-32602`。

运行红灯验证：
```powershell
go test ./internal/server/... ./internal/mcpserver/... ./internal/uidemo/... -count=1
```

---

### Step 2（Green）：实现 REST 端点、共享服务编排与 MCP Write Tool

1. 在 `internal/server/server.go` 的 `authed.Get("/workers", s.handleListWorkers)` 下方注册：
   ```go
   authed.Put("/workers/{process_id}/taints", s.handlePutWorkerTaints)
   authed.Patch("/workers/{process_id}/taints", s.handlePatchWorkerTaints)
   ```
2. 抽取内部共享方法 `func (s *Server) updateWorkerTaints(ctx context.Context, req *registry.UpdateTaintsReq) (*WorkerTaintsResponse, *apiError)`，使 REST Handler 与 `MCPUpdateWorkerTaints` 共享同一套参数校验、调用与错误翻译，零分叉漂移。

---

### Step 3（Verify）：全套验收命令

```powershell
gofmt -s -w internal/server internal/mcpserver internal/uidemo
go vet ./...
go test ./... -count=1
```
