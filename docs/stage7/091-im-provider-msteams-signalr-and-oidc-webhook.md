# 分片 091：Microsoft Teams 双模适配器（SignalR Socket Mode 无缝换连 + OIDC JWKS 强验签 Webhook）

> **⚠️ 强制前置门禁（STOP BEFORE `/speckit-specify` OR CODING）**：
> 本分片直接实现 **Microsoft Teams Adaptive Cards 卡片排版与 `Action.Execute` 原位更新 UI**。在启动本分片规格编写或编码前，**必须确认已完成针对 IM 卡片消息交互 UI 的专项 `/grill-me` 定稿**；若尚未完成，Agent **必须立即停下并提醒用户先执行 `/grill-me` 对齐卡片交互细节**！

## 1. 目标与边界

1. 引入 `github.com/philippseith/signalr` 与标准库密码学验签新建 `internal/im/providers/msteams`，同时支持两种接入模式（默认纯出站免公网，按需开启企业 HTTPS 回调兜底）：
   - **默认模式（Teams Socket Mode over SignalR WSS）**：按配置的区域（`amer` / `emea` / `apac`）使用 Entra App 凭据获取令牌建立出站 SignalR 连接，并在连接/令牌到期前 **`60s` 自动无缝建立新连切换后优雅关闭旧连**，零消息丢失；
   - **可选兜底模式（Bot Framework HTTPS Webhook）**：实现符合 [Microsoft Teams 无 SDK 鉴权规范](https://learn.microsoft.com/en-us/microsoftteams/platform/agents-in-teams/connect-agent-without-sdk) 的独立验证器 `OIDCVerifier`（缓存 OpenID Metadata 与 RSA JWKS 公钥，强制核验 `Authorization: Bearer` 签名、`iss`、`aud == app_id`、`exp`/`nbf` 及 `serviceUrl` 域名合法性，任何异常一律拒绝并返回 `401`）。
2. 强制锁定 Entra ID 不可变身份三元组（防跨租户与会话 ID 伪造硬红线）：
   - `tenant_id`：强制取 `activity.ChannelData.Tenant.ID`（Entra Tenant GUID）；
   - `immutable_user_id`：**强制取 `activity.From.AADObjectID`（Entra Object GUID）**——若缺失 `aadObjectId`（仅含会话级临时 `from.id` 如 `29:1xxx`），**必须直接拒绝该事件**，严禁降级使用 `from.id`！
3. 实现 Adaptive Cards `Action.Execute`（`v1.4+`）卡片发送、`invoke` 同步响应与 `PUT /v3/conversations/{cid}/activities/{aid}` 原位锁卡。

**前置依赖**：`082`。

---

## 2. 涉及包与文件清单（严格限定 5 个源码/测试文件 + `go.mod`）

- `internal/im/providers/msteams/provider.go`（新增）
- `internal/im/providers/msteams/signalr.go`（新增）
- `internal/im/providers/msteams/oidc.go`（新增）
- `internal/im/providers/msteams/cards.go`（新增）
- `internal/im/providers/msteams/provider_test.go`（新增）
- `go.mod` / `go.sum`

---

## 3. 保姆级实现细则与防坑约束

### 3.1 Entra 身份铁律与 Bot Framework Activity 映射（`provider.go`）

1. **配置与密钥约定**：
   - `settings["app_id"]`（Entra Client ID，必填）、`settings["app_tenant_id"]`（Single-Tenant 填具体 GUID，Multi-Tenant 填 `"botframework.com"`）、`settings["region"]`（`"amer"` | `"emea"` | `"apac"`，默认 `"amer"`）、`settings["webhook_enabled"]`（`"true"` | `"false"`，默认 `"false"`）；
   - `secrets["client_secret"]`（Entra Client Secret，必填）。
2. **`aadObjectId` 强校验与群聊 `@bot` 解析**：
   - 解析入站 `Activity` 时：若 `strings.TrimSpace(act.ChannelData.Tenant.ID) == ""` 或 `strings.TrimSpace(act.From.AADObjectID) == ""`，直接返回 `ErrMissingEntraIdentity` 丢弃；
   - 会话表面：`act.Conversation.ConversationType == "personal"` 时 `IsGroup = false`，`channel` / `groupChat` 时 `IsGroup = true`；`ImmutableChatID` 取去掉 `;messageid=...` 后缀的基础会话 ID，被回复的消息 ID（若有 `ReplyToID`）填入 `ReplyToMsgID`；
   - 群聊 `@bot` 判定：遍历 `act.Entities` 中 `type == "mention"` 的项，当 `mentioned.id == act.Recipient.ID` 时 `IsBotMentioned = true` 并从 `act.Text` 中清理 `<at>...</at>` HTML 标签。

### 3.2 SignalR 过期前 `60s` 无缝换连（`signalr.go`）

- OAuth2 Client Credentials 获取访问令牌后，根据 `expires_in` 计算 `rolloverAt = now + expiresIn - 60s`（若测试短有效期 `< 90s` 则按 `expiresIn * 4 / 5` 计算）；
- 到达 `rolloverAt` 时，先拨号建立并就绪新一代 SignalR 连接 `nextConn`（配合最近 512 条 `act.ID` 幂等去重环防止百毫秒交叠窗口收到重复帧），确认 `nextConn` 握手成功后再关闭旧 `currConn`。

### 3.3 Webhook OIDC JWKS 强验签器（`oidc.go`）

- 默认信任元数据端点 `https://login.botframework.com/v1/.well-known/openidconfiguration`（Single-Tenant 同时兼容 `https://login.microsoftonline.com/{tenant_id}/v2.0/.well-known/openid-configuration`，支持单测注入本地 `httptest.Server`）；
- JWKS 公钥缓存默认 `1h`（遇到未知 `kid` 时限制最小 `5m` 冷却间隔刷新一次，防恶意随机 `kid` DoS 微软 JWKS 端点）；
- 严格校验：
  1. JWS 算法仅允许非对称 `RS256`（**严禁接受 `"none"` 或 `HS256` 算法混淆攻击**！）；
  2. `aud` 精确等于当前渠道 `app_id`；
  3. `iss` 匹配允许的 Bot Framework / Entra Tenant Issuer（Single-Tenant 模式下强制匹配配置的 `app_tenant_id`）；
  4. `exp` 与 `nbf` 校验（允许最多 `60s` 时钟偏移）；
  5. `act.ServiceURL` 必须为合法 `https://` 且域名属于受信任后缀（`*.botframework.com`、`*.trafficmanager.net` 或配置显式白名单，防止攻击者伪造 `serviceUrl` 诱使 `sofa server` 把 Bearer Token 发往内网/恶意 SSRF 目标！）。

### 3.4 Adaptive Cards 渲染与原位更新（`cards.go`）

- 交互按钮使用 `Action.Execute`（`data: {"action_handle": "sf:..."}`），深链按钮使用 `Action.OpenUrl`；
- 收到 `type == "invoke"` 且 `name == "adaptiveCard/action"` 时同步返回 HTTP `200` / SignalR Invoke 应答体 `{"statusCode": 200, "type": "application/vnd.microsoft.card.adaptive", ...}`，出站更新统一调用 `PUT {serviceUrl}/v3/conversations/{conversationId}/activities/{activityId}`。

---

## 4. 必测 TDD Red → Green 用例清单（`internal/im/providers/msteams/provider_test.go`）

1. **`TestMSTeamsRejectsActivityWithoutAADObjectIDOrSSRFServiceURL`**：
   - 仅带 `from.id = "29:temp"` 但缺失 `from.aadObjectId` 的事件被直接拒绝；携带恶意内网 `serviceUrl = "https://169.254.169.254/"` 或 HTTP 明文的 Activity 被 `OIDCVerifier` 拦截。
2. **`TestMSTeamsOIDCVerifierRS256JWKSValidation`**：
   - 用本地生成的 RSA 密钥对与模拟 OpenID/JWKS `httptest.Server` 验证：合法 JWT 通过；篡改签名、错误 `aud`、过期 `exp`、伪造 `alg: "HS256"` / `"none"` 全部返回验签错误（对应 HTTP `401`）。
3. **`TestMSTeamsSignalRSeamlessRolloverAndDedup`**：
   - 本地模拟 SignalR Hub 设置短令牌有效期，断言在到期前触发无缝换连、重叠期的相同 `activity.id` 仅触发 `1` 次 `onEvent`，且 Adaptive Card `PUT` 原位更新路径正确。
