# 分片 083：`IMRegistryActor` 渠道配置、5 分钟 SHA-256 单次绑定令与不可变身份路由存储

## 1. 目标与边界

1. 新建单例 Actor `internal/actor/imregistry`（`ActorType = "IMRegistryActor"`，`GlobalActorID = "global"`），在 Dapr Actor 状态存储（键 `im_registry_v1`）中持久化管理：
   - **7 平台渠道配置（`IMChannelConfig`）**：支持 `global` / `namespace` 作用域，仅存非敏感 `settings` 与指向 `ConfigActor` Write-Only Secret 的 `secret_refs` 键名（`GET` 永不返回密钥明文）；
   - **5 分钟单次反向绑定票据（`IMPendingBindToken`）**：仅存储口令的 **SHA-256 哈希**，提供原子校验并销毁的 `RedeemBindToken`（过期自动清理，杜绝重放与并发双花）；
   - **个人身份绑定表（`IMUserBinding`）** 与 **群聊播报路由表（`IMGroupRoute`）**：严格以 `082` 不可变三元组 `Principal.Key()` / `ChatSurface.RouteKey()` 唯一索引；
   - **活跃卡片与主看板消息句柄账本（`IMCardRecord` / `IMRunDashboardRef`）**：双向索引 `MessageRef` 与 `<= 32B` 短句柄 `handleID`，供按钮回调、引用回复卡片与 Web 端跨端决策联动锁卡查询，并在 Run 删除或超上限时自动回收。
2. 在 `internal/actor/config` 新增内部只读摘要与服务端受控解密辅助（`GetSecretDigests` 与 `ResolveSecretRefs`），使 `IMChannelConfig` 计算 `ConfigHash` 时能无明文感知 `ConfigActor` Secret 的旋转，且仅在持有租约的 `IMConnectionManager` 内部按需解密机器人凭据。

**前置依赖**：`082`。

---

## 2. 涉及包与文件清单（严格限定 6 个文件）

- `internal/actor/imregistry/types.go`（新增）
- `internal/actor/imregistry/actor.go`（新增）
- `internal/actor/imregistry/actor_test.go`（新增）
- `internal/actor/config/types.go`（追加 `GetSecretDigestsReq/Resp` 与 `ResolveSecretRefsReq/Resp`）
- `internal/actor/config/actor.go`（实现上述 2 个内部 Actor 方法）
- `internal/actor/config/actor_test.go`（补充单测）

---

## 3. 保姆级实现细则与防坑约束

### 3.1 `ConfigActor` 无明文版本摘要与受控引用解析

1. **`GetSecretDigests(ctx, req{Scope, Namespace, Names})`**：
   - 按 `Global -> Namespace`（若 `Scope == "namespace"`）合并查找 `Names` 中每个键；
   - 返回 `Digests map[string]string`，值为 `SHA256("v1:" + item.Value)[:16]`（**绝不返回明文**，仅用于参与计算 `IMChannelConfig.ConfigHash`；若键不存在或非 Secret 则标记为 `"missing"`）。
2. **`ResolveSecretRefs(ctx, req{Scope, Namespace, Refs map[string]string})`**：
   - 仅供 `sofa server` 内部 `IMConnectionManager` 在**已成功获得 `IMLeaseActor` 租约后**调用（绝不暴露给任何外部 HTTP `GET` 端点）；
   - 将 `Refs`（如 `{"bot_token": "IM_TG_BOT_TOKEN"}`）按 `Global -> Namespace` 解析为 `Secrets map[string]string`（如 `{"bot_token": "123456:ABC..."}`）；若任一引用键缺失则返回明确缺失键错误。

### 3.2 `IMRegistryActor` 核心状态与单次绑定口令契约（`internal/actor/imregistry/types.go`）

```go
package imregistry

import (
    "time"

    "github.com/lonegunmanb/sofa/internal/actor/config"
    "github.com/lonegunmanb/sofa/internal/im"
)

const (
    ActorType            = "IMRegistryActor"
    GlobalActorID        = "global"
    DefaultBindTokenTTL  = 5 * time.Minute
    UserBindTokenPrefix  = "sf_bind_"
    GroupBindTokenPrefix = "sf_grp_"
)

type IMChannelConfig struct {
    ChannelID  string            `json:"channel_id"`
    Platform   im.Platform       `json:"platform"`
    Enabled    bool              `json:"enabled"`
    Scope      config.Scope      `json:"scope"`               // "global" | "namespace"
    Namespace  string            `json:"namespace,omitempty"` // Normalized when Scope == "namespace"
    NotifyMode im.NotifyMode     `json:"notify_mode"`         // Default "dashboard"
    WebBaseURL string            `json:"web_base_url,omitempty"`
    Settings   map[string]string `json:"settings,omitempty"`    // Non-secret config: app_id, region, webhook_enabled, etc.
    SecretRefs map[string]string `json:"secret_refs,omitempty"` // Logical field -> ConfigActor Secret key name
    UpdatedAt  time.Time         `json:"updated_at"`
}

type IMUserBinding struct {
    BindingID  string       `json:"binding_id"`
    Label      string       `json:"label"`
    Principal  im.Principal `json:"principal"`
    Role       im.Role      `json:"role"`  // "operator" | "viewer"
    Scope      string       `json:"scope"` // "global" | "namespaces"
    Namespaces []string     `json:"namespaces,omitempty"`
    CreatedAt  time.Time    `json:"created_at"`
    LastSeenAt time.Time    `json:"last_seen_at"`
}

type IMGroupRoute struct {
    RouteID          string         `json:"route_id"`
    Label            string         `json:"label"`
    ChannelID        string         `json:"channel_id"`
    Surface          im.ChatSurface `json:"surface"`
    Scope            config.Scope   `json:"scope"` // "global" | "namespace"
    Namespace        string         `json:"namespace,omitempty"`
    NotifyMode       im.NotifyMode  `json:"notify_mode,omitempty"` // Optional override; inherits channel NotifyMode if empty
    BoundByBindingID string         `json:"bound_by_binding_id"`
    CreatedAt        time.Time      `json:"created_at"`
}

type IMPendingBindToken struct {
    TokenSHA256 string    `json:"token_sha256"`
    Kind        string    `json:"kind"` // "user" | "group"
    Label       string    `json:"label"`
    Role        im.Role   `json:"role,omitempty"`
    Scope       string    `json:"scope"` // "global" | "namespaces" | "namespace"
    Namespaces  []string  `json:"namespaces,omitempty"`
    NotifyMode  im.NotifyMode `json:"notify_mode,omitempty"`
    ExpiresAt   time.Time `json:"expires_at"`
    CreatedAt   time.Time `json:"created_at"`
}

type CardOptionSpec struct {
    Index           int    `json:"index"`
    OptionID        string `json:"option_id"`
    Label           string `json:"label"`
    RequireFeedback bool   `json:"require_feedback,omitempty"`
}

type IMCardRecord struct {
    HandleID       string           `json:"handle_id"` // 16-char Base32 ID used in "sf:<handle_id>:<idx>"
    Kind           string           `json:"kind"`      // "decision" | "failure_alert"
    DecisionKind   string           `json:"decision_kind,omitempty"`
    RunID          string           `json:"run_id"`
    Namespace      string           `json:"namespace"`
    NodeAddr       string           `json:"node_addr"`
    CardID         string           `json:"card_id,omitempty"`
    FingerprintSHA string           `json:"fingerprint_sha,omitempty"`
    Options        []CardOptionSpec `json:"options,omitempty"`
    Deliveries     []im.MessageRef  `json:"deliveries"` // All DMs/groups where this card was sent, for multi-surface lock!
    Resolved       bool             `json:"resolved"`
    CreatedAt      time.Time        `json:"created_at"`
}
```

### 3.3 关键防坑细则（`internal/actor/imregistry/actor.go`）

1. **绑定口令生成与零明文落盘（`IssueBindToken`）**：
   - 使用 `crypto/rand` 生成 15 字节（120 bit）高熵随机数，编码为 24 位大写无混淆 Base32 字符串，拼装明文口令 `sf_bind_<24位>`（个人）或 `sf_grp_<24位>`（群聊）；
   - 状态存储中**仅写入 `hex(SHA256(rawToken))`** 与 `ExpiresAt = now + 5m`（顺带清理所有已过期旧票据），明文口令仅在 `IssueBindTokenResp` 返回这一次！
2. **原子单次核销与群绑双门禁（`RedeemUserBindToken` / `RedeemGroupBindToken`）**：
   - 在 Actor `mu.Lock()` 单线程临界区内计算入参口令的 `SHA256`（常量时间或精确键查找）：若不存在或 `now >= ExpiresAt`，**不修改任何绑定并返回 `Redeemed: false`**；
   - **`RedeemGroupBindToken` 强校验**：调用前同时检查 `SenderPrincipal` 在绑定表中必须已存在且具备 **`Scope == "global" && Role == RoleOperator`**（否则不销毁群口令并拒绝绑定，防止群内未授权路人抢刷管理员粘贴错窗口的口令，或若口令已泄露也可选择直接作废并返回权限不足——统一约定：发送者非全局 `operator` 时直接拒绝且**不消费口令**，仅合法全局 `operator` 可核销）；
   - 核销成功时在**同一次 `saveStore`** 中删除 `PendingTokens[sha]` 并新增/幂等更新 `UserBindings[principalKey]`（或 `GroupRoutes[routeKey]`），杜绝重放攻击。
3. **多投递目标联动锁卡（`Deliveries []im.MessageRef`）**：
   - 同一个 `DecisionCard` 可能同时发给了 2 个项目群和 1 个私聊：一旦某位 `operator` 在飞书群点击批准，通过 `IMCardRecord.Deliveries` 即可一次性拿到所有投递出去的 `MessageRef`，把飞书群、Slack 群和私聊里的同一张卡片全部原位更新为“已由 [备注名] 处理”！
4. **容量上限与 Run 清理联动（`PurgeRunRecords`）**：
   - 提供 `PurgeRunRecords(ctx, runID)` 删除指定 Run 的 `IMRunDashboardRef` 与 `IMCardRecord`，并对 `CardRecords` 实施最多保留最近 `2000` 条的 FIFO 淘汰，防止长期运行导致 Actor 状态膨胀。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`TestIssueAndRedeemUserBindTokenSingleUseAndExpiry`**：
   - 签发个人口令后断言持久化 JSON 中不含 `"sf_bind_"` 明文；首次核销成功创建绑定，第二次重放同一口令返回 `Redeemed: false`；注入虚拟时钟推进 `5m + 1s` 后核销过期口令失败。
2. **`TestRedeemGroupBindTokenRequiresGlobalOperator`**：
   - 未绑定陌生人或仅具单 `Namespace` `viewer`/`operator` 的用户尝试核销 `/bind-group` 口令被拒绝；全局 `operator` 核销成功并记录 `BoundByBindingID`。
3. **`TestChannelConfigHashChangesWhenReferencedSecretRotates`**：
   - 渠道配置自身未变，但在 `ConfigActor` 中更新 `IM_SLACK_BOT_TOKEN` 的 Secret 值后，结合 `GetSecretDigests` 计算的 `ConfigHash` 立即变化，且全程无明文泄露。
4. **`TestCardRecordLookupByHandleAndByReplyMessageRef`**：
   - 注册含 2 个群投递 `MessageRef` 的 `IMCardRecord`，断言既能按 `handle_id` 查出，也能按任一群的 `(channel_id, surface_route_key, reply_to_msg_id)` 精确反查并标记 `Resolved = true`。
