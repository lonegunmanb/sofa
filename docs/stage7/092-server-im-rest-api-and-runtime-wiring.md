# 分片 092：`sofa server` IM 网关生命周期组装、`/api/v1/im/*` 管理 REST 接口与架构契约同步

## 1. 目标与边界

1. 在 `internal/server` 与 `internal/cli/server_cmd.go` 中完成 Stage 7 全链路组装：
   - 向本地/分布式 Dapr Runtime 注册 `IMRegistryActor`（`083`）与 `IMLeaseActor`（`085`）；
   - 在 `Server` 启动时拉起挂载了全部 7 大平台 `ProviderFactory`（`087`–`091`）的 `IMConnectionManager`（`085`）、`Gatekeeper`（`084`）与 `IMNotificationCoordinator`（`086`），将 `ws_hub.go` 收到的 `sofa.run.events` 及 `/decisions/{id}/respond`、`/runs/{id}` 删除动作同步馈入协调器与注册表，并在 `Server.Close()` 时优雅调用 `Release` 归还全部单活租约。
2. 在受 `SOFA_API_TOKEN`（`bearerAuthMiddleware`）保护的 `/api/v1` 路由组内新增全套 IM 管理 REST 接口：
   - `GET /api/v1/im/channels`、`PUT /api/v1/im/channels/{channel_id}`、`DELETE /api/v1/im/channels/{channel_id}`；
   - `POST /api/v1/im/bind-tokens`；
   - `GET /api/v1/im/bindings`、`DELETE /api/v1/im/bindings/{binding_id}`；
   - `GET /api/v1/im/group-routes`、`DELETE /api/v1/im/group-routes/{route_id}`。
3. 在 `SOFA_API_TOKEN` 与浏览器 `Origin` 反 CSRF 中间件**之外**独立挂载可选的 Microsoft Teams 入站回调路由 `POST /api/v1/im/webhooks/msteams/{channel_id}`（仅当对应渠道 `enabled == true && settings["webhook_enabled"] == "true"` 且通过 `091` `OIDCVerifier` 强验签时放行，否则一律返回 `401 Unauthorized` 或 `404 Not Found`）。
4. 同步更新 `docs/architecture-contract.md` 的 Actor 拓扑表与管理 REST 端点章节。

**前置依赖**：`084`–`091`。

---

## 2. 涉及包与文件清单（严格限定 6 个文件）

- `internal/server/im_handlers.go`（新增）
- `internal/server/server.go`（挂载 IM 路由与生命周期启停）
- `internal/server/ws_hub.go`（在 `registerPubSubHandlers` 中向 `IMNotificationCoordinator` 同步转发 `sofa.run.events`）
- `internal/server/im_handlers_test.go`（新增）
- `internal/cli/server_cmd.go`（注册 `IMRegistryActor`、`IMLeaseActor` 与 7 平台工厂）
- `docs/architecture-contract.md`（补充 IM Actor 与 REST 契约说明）

---

## 3. 保姆级实现细则与防坑约束

### 3.1 零明文渠道保存与一键写入 Write-Only Secret（`PUT /api/v1/im/channels/{channel_id}`）

为让 CLI 与 Web UI 配置机器人只需一次原子调用，请求体同时支持直接引用已有 Secret 名或附带待写入的新密钥明文 `secret_values`：

```go
type PutIMChannelRequest struct {
    Platform     im.Platform       `json:"platform"`
    Enabled      bool              `json:"enabled"`
    Scope        config.Scope      `json:"scope"`                 // "global" | "namespace"
    Namespace    string            `json:"namespace,omitempty"`
    NotifyMode   im.NotifyMode     `json:"notify_mode,omitempty"` // "dashboard" | "alerts_only"
    WebBaseURL   string            `json:"web_base_url,omitempty"`
    Settings     map[string]string `json:"settings,omitempty"`
    SecretRefs   map[string]string `json:"secret_refs,omitempty"`   // Optional explicit secret key names
    SecretValues map[string]string `json:"secret_values,omitempty"` // Write-only! Stored into ConfigActor as IsSecret=true, NEVER persisted in IMRegistryActor
}
```

- **服务端处理顺序**：
  1. 若 `len(req.SecretValues) > 0`：对每个非空 `(field, rawSecret)`，确定目标 Secret 键名（若 `req.SecretRefs[field]` 已指定合法键名则用之，否则自动生成规范化键名 `"SOFA_IM_" + UpperSnake(channelID) + "_" + UpperSnake(field)`），先调用 `ConfigActor.UpsertEntries(Scope, Namespace, IsSecret: true)` 加密落盘，再将该键名填入 `SecretRefs[field]`，**内存中立即丢弃 `SecretValues`**；
  2. 调用 `IMRegistryActor.UpsertChannel` 保存纯引用配置，并立即唤醒本机 `IMConnectionManager.TriggerReconcile()` 使连接变更在百毫秒内生效（无需苦等下一个 5s 周期）！
  3. **`GET /api/v1/im/channels` 绝对红线**：响应体合并 `IMChannelConfig`（仅含 `secret_refs` 键名与布尔 `secrets_configured`）与 `IMConnectionManager.Statuses()`（`state`、`connected`、`holder_server_id`、`lease_epoch`、`last_error`），**严禁在任何字段回显密钥明文、前缀或长度**！

### 3.2 Teams Webhook 独立路由防误拦细则（`server.go`）

- 注意现有 `server.go` 在 `/api/v1` 顶层挂载了 `originAntiCSRFMiddleware()`，在 `authed` 组挂载了 `bearerAuthMiddleware(s.cfg.APIToken)`；
- Microsoft 云端推送 `POST /api/v1/im/webhooks/msteams/{channel_id}` 时携带的是 `Authorization: Bearer <Entra_OIDC_JWT>`（绝非 `SOFA_API_TOKEN`！）：
  1. 因此该路由**必须挂载在 `authed` 组之外**（与 `/ws` 同级；因服务端到服务端请求不含浏览器 `Origin` 头，`originAntiCSRFMiddleware` 原生放行，且禁止浏览器跨域带恶意 `Origin` 伪造请求）；
  2. 限制请求体最大 `1 MiB`（`http.MaxBytesReader`）；
  3. 若目标 `channel_id` 不存在、`!Enabled`、`Platform != PlatformMSTeams` 或 `Settings["webhook_enabled"] != "true"`，直接返回 `404 Not Found`；
  4. 调用 `091` `OIDCVerifier.VerifyRequest(r, expectedAppID, expectedTenantID)`，任何签名/声明校验失败立即返回 `401 Unauthorized`！

### 3.3 Run 删除联动清理

- 在 `handleDeleteRun` 成功删除某个 `run_id` 后，同步调用 `IMRegistryActor.PurgeRunRecords(ctx, runID)` 清理该 Run 关联的卡片句柄与看板记录，保持状态存储干净。

---

## 4. 必测 TDD Red → Green 用例清单（`internal/server/im_handlers_test.go`）

1. **`TestIMAdminEndpointsEnforceAPITokenAndNeverEchoSecrets`**：
   - 未带 `SOFA_API_TOKEN` 访问 `/api/v1/im/channels`、`/bind-tokens`、`/bindings`、`/group-routes` 全部返回 `401`；
   - 带合法 Token 调用 `PUT /api/v1/im/channels/tg-main` 传入 `secret_values: {"bot_token": "999888:XYZSecret"}` 后，再调 `GET /api/v1/im/channels`，断言响应包含 `secret_refs.bot_token` 与实时运行状态，但响应全文不含 `"999888:XYZSecret"`。
2. **`TestBindTokenEndpointReturnsCommandOnceAndRevokeEndpointsWork`**：
   - `POST /api/v1/im/bind-tokens` 返回 `/bind sf_bind_...` 与 `expires_at`；模拟核销后再调 `GET /api/v1/im/bindings` 可见该绑定，`DELETE /api/v1/im/bindings/{id}` 后立即吊销失效。
3. **`TestMSTeamsWebhookRouteBypassesAPITokenButEnforcesOIDCJWT`**：
   - 开启 `s.cfg.APIToken = "admin-token"` 时：① 未开启 `webhook_enabled` 的渠道返回 `404`；② 开启后不带头或错传 `Bearer admin-token` 访问 `/api/v1/im/webhooks/msteams/teams-1` 返回 `401`（证明必须通过微软 OIDC JWT 验签）；③ 携带模拟合法 RSA 签名的 Bot Framework JWT 访问返回 `200` 并送入 `Gatekeeper`。
