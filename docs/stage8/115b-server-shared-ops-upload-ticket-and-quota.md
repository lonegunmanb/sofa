# 分片 115b：Server 共享控制面服务、`Backend.SubmitTrapDecision` 接线、无状态单次上传票据与可选保险丝

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [mcp-and-sep3415-events-design.md](./mcp-and-sep3415-events-design.md) §2.4、§3.2、§5.1。

## 1. 目标与边界

在 `internal/server` 完成 REST 与后续 `internal/mcpserver` 共用的控制面基础设施收口，确保后续切片无需跨包复制 Handler 逻辑或再改 `server.Backend` 接口：

1. **`Backend.SubmitTrapDecision` 全链路及测试桩补齐**：
   - 在 `server.Backend`、`daprBackend`（`handlers.go`）与 `CachingBackend`（`state_cache.go`，执行后自动 `InvalidateRun(runID)`）新增 `SubmitTrapDecision(ctx context.Context, runID string, req *run.SubmitTrapDecisionReq) (*run.SubmitTrapDecisionResp, error)`；
   - 同步补齐既有测试桩 `memBackend`（`server_test.go`）与 `fakeRunBackend`（`state_cache_test.go`）的方法实现；
   - 升级 `Server.RespondDecision`（供 REST `handleRespondDecision` 与后续 MCP 共用）：先查该 `runID` 的 `ListDecisions` 定位目标 `cardID`——若归属 `RunActor.TrapDecisions`（`trap_pr_closed` 或 `merge.*` 宿主的 `trap_human`）则调用 `Backend.SubmitTrapDecision`，否则调用 `Backend.SubmitDecision`。
2. **预分配 `run_id` 的零状态单次上传票据（`POST /api/v1/runs/upload-tickets/{ticket}`）**：
   - 在 `internal/server/mcp_support.go` 实现 `PlanUploadTicketSigner`（复用 `previewTicketSigner` 同构 HMAC-SHA256 签名）：签发时预先生成唯一 `runID := uuid.NewString()` 并签入 `{RunID, Namespace, ClientName, ExpNano}`（有效期 `5m`）；
   - 新增免 Bearer 头公共路由 `POST /api/v1/runs/upload-tickets/{ticket}`：验签与过期校验通过后，仅接受裸 `.sofaplan` 二进制请求体（受 `MaxUploadBytes` 限制，禁止 multipart `envs`/`secrets` 注入），完整执行 `plan.LoadArchive`、`!s.hostSandboxAllowed() && planHasHostSandbox`（未授权返回 `422`）、`PreflightCheck` 与 `BlobStore.Put`，最后调用 `Backend.StartRun`（带 `RunID: claims.RunID`, `CreatedBy: {Kind: "mcp", ClientName: claims.ClientName}`, `MCPLineageDepth: 1`）——借助 Dapr `RunActor(run_id)` 跨副本单实例锁，重放同一票据触发 `run.ErrRunConflict` 直接返回 `409 Conflict`（零内存核销表、跨副本天然单次原子消费）。
3. **默认关闭的 MCP 派生保险丝与 `Cache-Control: no-cache` 直通回源**：
   - `server.Config` 与 `sofa server` CLI（`internal/cli/server_cmd.go`）新增 `--mcp-max-lineage-depth`（默认 `0`）与 `--mcp-max-active-runs`（默认 `0`）；
   - 实现导出方法 `Server.CheckMCPRunQuota(ctx, nextDepth)`（内部持互斥锁防并发竞态，统计 `CreatedBy.EffectiveKind() == CallerKindMCP` 且状态属于 `{PENDING, RUNNING, WAITING_HUMAN, PAUSING, PAUSED}` 的活跃 Run 数），超限返回结构化 `*MCPQuotaExceededError{Limit, Max, Current}`；
   - 在 `handleGetRun`（`handlers.go`）支持请求头 `Cache-Control: no-cache`（或查询参数 `?fresh=true`）：命中时先调用 `s.invalidateRunCache(runID)` 再执行 `GetRunState`，为切片 `121` 的 `sofa runs wait` 提供线性化快照保证。

**前置依赖**：`115a`。

---

## 2. 涉及包与文件清单（6 个生产文件 + 3 个测试文件）

| 层级 | 文件路径 | 操作类型 | 核心职责 |
| :--- | :--- | :--- | :--- |
| Server 票据与保险丝 | `internal/server/mcp_support.go` | Create | `PlanUploadTicketSigner`、`handleRedeemUploadTicket`、`MCPQuotaExceededError` 与 `CheckMCPRunQuota` |
| Backend 与缓存代理 | `internal/server/handlers.go`、`internal/server/state_cache.go`、`internal/server/server.go` | Modify | `Backend.SubmitTrapDecision`、统一 `RespondDecision`、`no-cache` 直通回源与上传票据路由注册 |
| CLI 启动参数 | `internal/cli/server_cmd.go` | Modify | 注册 `--mcp-max-lineage-depth` 与 `--mcp-max-active-runs`（默认 `0`） |
| 测试与测试桩同步 | `internal/server/mcp_support_test.go`（Create）、`internal/server/server_test.go`（Modify）、`internal/server/state_cache_test.go`（Modify） | Create / Modify | 同步 `memBackend` / `fakeRunBackend` 测试桩，单测票据单次核销、保险丝、`SubmitTrapDecision` 路由与 `no-cache` 穿透 |

*(注：为控制单切片文件数，将 `fork` / `diverge` 接受 `CallerSource` 与 `nextLineageDepth` 的内部参数透传留在直接消费它们的分片 `117` 中完成；本分片 `POST /api/v1/runs` 常规入口保持默认零值 `CallerKindHuman`、`MCPLineageDepth = 0` 不变。)*

---

## 3. 强制实现不变量（NON-NEGOTIABLE）

1. **禁止维护进程内已用票据 Map**：票据单次核销必须 100% 依赖签入 HMAC Claims 的预分配 `RunID` 与 `Backend.StartRun` 的 `run.ErrRunConflict` 互斥保证，确保多副本部署下同样零双花。
2. **上传票据严守全部安全闸门**：`handleRedeemUploadTicket` 必须复用 `MaxUploadBytes`、`hostSandboxAllowed`（返回相同冻结文案 `422`）与 `PreflightCheck`，且请求 `Content-Type` 为 `multipart/*` 时直接返回 `400 Bad Request`（禁止夹带任何环境变量或密钥）。
3. **测试基础设施零破坏**：修改 `Backend` 接口的同一提交内必须更新 `CachingBackend`、`memBackend` 与 `fakeRunBackend`，保证 `go test ./internal/server/...` 全绿。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`TestUploadTicket_StatelessSingleUseViaPreallocatedRunID`**：签发票据拿到预分配 `run_id`，首次上传合法 `.sofaplan` 返回 `201` 且 `RunID` 一致、`CreatedBy.Kind == "mcp"`、`MCPLineageDepth == 1`；第二次重放同一票据因 `ErrRunConflict` 返回 `409 Conflict`；过期或篡改签名返回 `401`；传入 `multipart/form-data` 返回 `400`；未开 `--allow-host-sandbox` 上传 `runtime = "host"` 归档返回 `422`。
2. **`TestServer_RespondDecisionRoutesMergeTrapToRunActor`**：构造挂在 `RunActor.TrapDecisions` 上的 `merge.main` `trap_human` 卡与 `trap_pr_closed` 卡，调用 `POST /api/v1/decisions/{id}/respond` 断言精确路由至 `Backend.SubmitTrapDecision` 并触发 `InvalidateRun`。
3. **`TestMCPQuotaFuse_ActiveStatusesAndDefaultOff`** & **`TestGetRun_NoCacheHeaderBypassesCachingBackend`**：验证默认 `0` 不限流；配置 `MaxActiveRuns = 2` 时，`PAUSED` 与 `WAITING_HUMAN` 状态的 MCP Run 均计入活跃数拦截第 3 个请求，变更为 `SUCCEEDED`/`FAILED` 后额度自动释放；验证 `CachingBackend` 驻留旧 `RUNNING` 期间带 `Cache-Control: no-cache` 请求 `GET /api/v1/runs/{id}` 立即穿透拿到最新 `SUCCEEDED`。
