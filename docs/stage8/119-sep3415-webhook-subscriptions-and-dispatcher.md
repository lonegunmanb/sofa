# 分片 119：`SEP-3415` 短 TTL 内存软状态 Webhook、同步挑战握手与动态端口安全拨号器

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [mcp-and-sep3415-events-design.md](./mcp-and-sep3415-events-design.md) §4.4。

## 1. 目标与边界

采用 `SEP-3415` Appendix A 官方推荐的**短 TTL 进程内存软状态模式**（不引入任何新 Dapr Actor，不向 `ConfigActor` 写入临时密钥），补齐 `events/subscribe`、`events/unsubscribe`、锁外连续水位投递器 `MCPWebhookDispatcher` 与防 SSRF 安全拨号器：

1. **短 TTL 内存订阅表与 `events/subscribe` / `events/unsubscribe`（`events_webhook_rpc.go`）**：
   - 将 `118` 中 7 个事件的 `"delivery"` 升级为 `["poll", "push", "webhook"]`；
   - `events/subscribe` 单订阅入参 `{name, arguments?, delivery: {mode: "webhook", url, secret}, cursor, maxAgeMs?, ttlMs?}`：
     - 校验已认证 `principal`（`116` 注入的 `"token:<hash>"` 或 `--dev` 下的 `"dev-loopback"`；缺失返回 `-32024 Forbidden`）；
     - 校验 `delivery.url`：默认强制 `https://`（非 `https` 返回 `-32602 InvalidParams`；仅当 `DevMode == true` 或启用 `--mcp-allow-insecure-webhooks` 时允许 `http://`）；
     - 校验 `delivery.secret`：必须以 `"whsec_"` 开头，剥离前缀后经标准 Base64 解码得到 **`24..64` 字节原始密钥 `[]byte`**（否则返回 `-32602 InvalidParams`）；
     - 钳制 `ttlMs`（含 `ttlMs: null`）至 `[60_000, 1_800_000]`（`1m`～`30m`，默认 `15m`）生成 ISO-8601 `refreshBefore`；
     - 订阅唯一键为四元组 `(principal, delivery.url, name, canonicalArgs)`，派生稳定路由句柄 `id = "sub_" + sha256Hex[:16]`；幂等续期换密时保留旧密钥 `5m` 执行 `v1,<old> v1,<new>` 双签；
     - 响应标准结构：`{resultType: "complete", id, refreshBefore, cursor, truncated, deliveryStatus?}`；
   - `events/unsubscribe` 入参固定为 `{name, arguments?, delivery: {url}}`（禁止接收 `id` 入参），立即移除内存订阅并返回 `{resultType: "complete"}`。
2. **同步锁外 `verification` 防洪挑战握手**：
   - 首次向未在内存验证缓存 `(principal, url)`（TTL `30m`）登记的目标订阅时，在 `events/subscribe` HTTP 协程内通过安全拨号器同步 POST 签名控制信封 `{"type": "verification", "challenge": "<nonce>"}`（`webhook-id: msg_verification_<rand>`，`5s` 超时），常量时间核对 `2xx` JSON 响应 `{"challenge": "<nonce>"}`；失败立即同步返回 JSON-RPC `-32027 CallbackEndpointError`（`data: {"reason": <6枚举之一>}`），不激活订阅。
3. **连续安全水位投递器 `MCPWebhookDispatcher` 与动态端口安全拨号器**：
   - `MCPWebhookDispatcher` 按订阅维护在途窗口以计算 **Safe-to-Persist Watermark**（仅当 `<= N` 的匹配事件均已 `2xx`、收到非重试状态 `410 Gone` / `413`、或耗尽最多 4 次指数退避重试放弃后，才推进发出载荷中的 `cursor` 至 `N`）；每次重试保留同一 `webhook-id` 并重新生成当前 `webhook-timestamp` 与 `webhook-signature: v1,<b64_hmac>`（附 `X-MCP-Subscription-Id: <id>`）；
   - 当检测到账本游标截断时，先发送签名的 `{"type": "gap", "cursor": "<fresh>"}` 控制信封（不含 `truncated` 字段），再发送单条 `EventOccurrence` JSON 请求体；
   - **安全拨号器（`webhook_dialer.go`）**：允许公网与私网 IP，在每次拨号瞬间解析 DNS（支持测试注入自定义 `LookupIPAddr`）校验全部候选 IP 并直连 `ip:port`，`CheckRedirect` 禁跟随任何 `3xx` 重定向；不可配置阻断：① `169.254.0.0/16`、`fe80::/10`、未指定/多播地址；② 非 `DevMode`（且无测试专用钩子）下的 `127.0.0.0/8` / `::1`；③ `DevMode` 下通过动态函数 `BlockedLocalPorts func() []int` 实时采集的本机 `PublicAddr`、`InternalAddr`、`daprd` gRPC 端口及 HTTP 端口（`mgr.HTTPPort()` 或 `DAPR_HTTP_PORT` / 默认 `3500`）；
   - `deliveryStatus.lastError` 严格限制为 `SEP-3415` 标准 6 枚举：`connection_refused | timeout | tls_error | http_4xx | http_5xx | challenge_failed`（DNS 解析失败与阻断地址统一对外映射为 `"connection_refused"`）；
   - 在 `internal/cli/server_cmd.go` 新增 `--mcp-allow-insecure-webhooks` 标志，并将 `webhookDispatcher.Shutdown(shutCtx)` 编入**五段式优雅停机第 3 步**（`StopPublic` 之后、`srv.Stop` 之前）。

**前置依赖**：`118`。

---

## 2. 涉及包与文件清单（5 个生产文件 + 1 个测试文件）

| 层级 | 文件路径 | 操作类型 | 核心职责 |
| :--- | :--- | :--- | :--- |
| 安全拨号器 | `internal/mcpserver/webhook_dialer.go` | Create | 拨号期 DNS 锁 IP、禁 `3xx`、固定阻断网段与动态本机端口拦截、6 枚举错误映射 |
| 内存订阅表与投递器 | `internal/mcpserver/webhook_dispatcher.go`、`internal/mcpserver/events_webhook_rpc.go` | Create | 短 TTL 内存表、连续安全水位、Standard Webhooks `v1` HMAC（含双签）、同步 `verification` 握手与 `gap` 信封 |
| MCP 宿主与 CLI 接线 | `internal/mcpserver/server.go`、`internal/mcpserver/events_rpc.go`、`internal/cli/server_cmd.go` | Modify | 挂载 `events/subscribe` & `unsubscribe`、更新 `"delivery"` 列表、`--mcp-allow-insecure-webhooks`、动态 `BlockedLocalPorts` 与 Stage 3 停机排空 |
| 单元测试 | `internal/mcpserver/webhook_test.go` | Create | 覆盖安全拨号器、TLS 门禁、同步挑战 `-32027`、乱序重试连续水位、密钥轮换双签、`gap` 信封与重启凭 `cursor` 续期补发 |

---

## 3. 强制实现不变量（NON-NEGOTIABLE）

1. **Standard Webhooks 密钥解码正确性**：计算 HMAC-SHA256 时使用的 `key` 必须是 `strings.TrimPrefix(secret, "whsec_")` 经 Base64 解码后的原始字节切片，禁止直接使用含 `"whsec_"` 的 ASCII 字符串做 HMAC 密钥，确保与标准 Standard Webhooks 验签库 100% 互通。
2. **乱序重试绝不越界推进水位**：若事件 `Seq=5` 返回 `503` 正在退避重试，而并发/后续事件 `Seq=6` 返回 `200 OK`，`Seq=6` 投递体及此时 `events/subscribe` 续期响应返回的 `cursor` 必须停留在 `Seq=4`（直至 `Seq=5` 送达或放弃后一跃推进至 `Seq=6`）。
3. **动态端口延迟求值**：`server_cmd.go` 中 `daprd` 端口在 `mgr.Start(ctx)` 之后才确定，因此必须向拨号器传入闭包 `func() []int` 动态读取当前端口，禁止在 `mgr.Start` 之前静态拷贝空端口号。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`TestWebhookDialer_PrivateLANMetadataLoopbackAndDynamicInternalPorts`**：验证 ① 私网 `10.0.0.8` 放行，`169.254.169.254` 与 `fe80::1` 阻断并归类为 `"connection_refused"`；② 非 `DevMode` 下 `127.0.0.1` 阻断、明文 `http://` 在 `events/subscribe` 静态返回 `-32602`；③ `DevMode` 下普通 `httptest.NewServer` 放行，但指向 `BlockedLocalPorts()`（模拟 `InternalAddr` 与 `daprd` 端口）的目标被拦截，且 `302` 重定向至 `169.254.169.254` 不被跟随。
2. **`TestSEP3415Webhook_VerificationChallengeDualSignAndContiguousWatermark`**：验证 ① 未回显正确 `challenge` 的端点同步返回 `-32027`（`reason: "challenge_failed"`）；② 用标准 Standard Webhooks 验签逻辑校验收到的 `v1,` 签名及轮换密钥 5 分钟内的双签名；③ 令第 1 条事件首次返回 `503`、第 2 条返回 `200`，断言第 2 条载荷中的 `cursor` 未越过第 1 条，待第 1 条重试返回 `200` 后续期响应 `cursor` 推进至第 2 条；④ 模拟服务端内存订阅表清空（重启），客户端携旧 `cursor` 重调 `events/subscribe` 自动从 `MCPEventJournalActor` 补收到断档事件（截断时先收到 `{"type":"gap","cursor":"..."}`）。
