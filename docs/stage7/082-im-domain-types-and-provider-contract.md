# 分片 082：IM 领域核心类型、`<= 32` 字节短动作句柄编码器与统一 `Provider` 契约

> **注**：本分片仅定义纯后端协议与基础视图结构体供 `083`–`085` 安全/单活底座编译测试；具体各平台 IM 卡片消息的视觉排版、字段增减与交互细节将在推进至 **`086`–`091` 前通过专项 `/grill-me` 门禁**最终拍板（必要时届时同步微调本文件中的视图字段）。

## 1. 目标与边界

1. 新建零外部 SDK 依赖的纯领域包 `internal/im`，固化 7 大平台标识（`feishu`、`slack`、`telegram`、`dingtalk`、`discord`、`wecom`、`msteams`）、不可变三元组身份 `Principal` 与会话表面 `ChatSurface` 的归一化校验规则。
2. 定义统一的入站事件 `InboundEvent`、主看板视图模型 `RunSummaryCardModel`（含确定性 10 格文本进度条渲染与深链 URL 安全拼接）、四类 `DecisionCardModel`（完整对齐 Stage 5 `trap_human`/`trap_pr_closed` 及 Stage 6 `080a` `has_widget`/多选题 Web 降级标记）与原位锁卡视图 `DecisionResolutionView`。
3. 实现跨 7 平台 100% 零截断的**短动作句柄编码器**（`sf:<16位随机Base32>:<optIdx>`，恒 `<= 32` 字节，彻底规避 Telegram `InlineKeyboardButton.callback_data` 64 字节硬上限与 Discord `custom_id` 100 字符限制）以及 `(CommitSHA, ArtifactIDs)` 确定性 16 位十六进制指纹 `ComputeCardFingerprint`。
4. 定义统一的 `Provider` 与 `ProviderFactory` 接口，作为后续 `085`–`091` 全部连接管理与平台适配器的唯一契约边界。

**前置依赖**：Stage 6（`081b`）。

---

## 2. 涉及包与文件清单（严格限定 4 个文件）

- `internal/im/types.go`（新增）
- `internal/im/action_token.go`（新增）
- `internal/im/provider.go`（新增）
- `internal/im/im_test.go`（新增）

> **严禁越界修改**：本分片绝不引入任何第三方 IM SDK 依赖（不改 `go.mod`），不触碰 `internal/actor/*` 或 `internal/server/*`。

---

## 3. 保姆级实现细则与防坑约束

### 3.1 平台枚举与不可变身份三元组（`internal/im/types.go`）

```go
package im

import (
    "errors"
    "time"
)

type Platform string

const (
    PlatformFeishu   Platform = "feishu"
    PlatformSlack    Platform = "slack"
    PlatformTelegram Platform = "telegram"
    PlatformDingTalk Platform = "dingtalk"
    PlatformDiscord  Platform = "discord"
    PlatformWeCom    Platform = "wecom"
    PlatformMSTeams  Platform = "msteams"
)

type NotifyMode string

const (
    NotifyModeDashboard  NotifyMode = "dashboard"
    NotifyModeAlertsOnly NotifyMode = "alerts_only"
)

type Role string

const (
    RoleOperator Role = "operator"
    RoleViewer   Role = "viewer"
)

var (
    ErrInvalidPlatform     = errors.New("im: unsupported platform")
    ErrInvalidPrincipal    = errors.New("im: invalid principal triplet")
    ErrInvalidSurface      = errors.New("im: invalid chat surface")
    ErrInvalidActionHandle = errors.New("im: malformed button action handle")
)

// Principal represents a platform-side non-forgeable, non-renamable sender identity triplet.
type Principal struct {
    Platform        Platform `json:"platform"`
    TenantID        string   `json:"tenant_id"`
    ImmutableUserID string   `json:"immutable_user_id"`
    DisplayHint     string   `json:"display_hint,omitempty"` // Strictly display-only; NEVER used in Key() or auth checks
}

// Key returns the canonical lookup key "<platform>|<tenant_id>|<immutable_user_id>".
func (p Principal) Key() (string, error)

type ChatSurface struct {
    Platform        Platform `json:"platform"`
    TenantID        string   `json:"tenant_id"`
    ImmutableChatID string   `json:"immutable_chat_id"`
    ThreadID        string   `json:"thread_id,omitempty"`
    IsGroup         bool     `json:"is_group"`
}

// RouteKey returns "<platform>|<tenant_id>|<immutable_chat_id>" (ignoring ThreadID so thread replies match group routes).
func (s ChatSurface) RouteKey() (string, error)

type MessageRef struct {
    ChannelID string      `json:"channel_id"`
    Surface   ChatSurface `json:"surface"`
    MessageID string      `json:"message_id"`
    ThreadID  string      `json:"thread_id,omitempty"` // Populated when platform supports thread anchoring on summary card
}
```

- **校验防坑**：
  - `Principal.Validate()` / `ChatSurface.Validate()`：`Platform` 必须是 7 个合法枚举之一；`TenantID` 与 `ImmutableUserID`（或 `ImmutableChatID`）去除首尾空白后必须非空，且**禁止包含分隔符 `"|"` 或控制字符**，防止三元组键拼接注入（如构造 `tenant="a|b"` 碰撞其他租户主键）！
  - `Principal.Key()` 绝对不包含 `DisplayHint`。

### 3.2 短动作句柄与版本绑定指纹（`internal/im/action_token.go`）

1. **短动作句柄格式（`MaxActionHandleBytes = 32`）**：
   - `GenerateCardHandleID() (string, error)`：使用 `crypto/rand` 生成 10 字节随机熵并以无填充大写 Base32（字母表 `ABCDEFGHJKLMNPQRSTUVWXYZ23456789`，剔除易混淆字符 `0/O/1/I`）编码为固定 16 字符 `handleID`；
   - `FormatActionHandle(handleID string, optIdx int) (string, error)`：输出 `"sf:" + handleID + ":" + strconv.Itoa(optIdx)`（例如 `"sf:8K3N9P2Q7R4M6W8X:0"`，总长约 21 字节，`optIdx` 范围 `0..99`，内置重跑快捷按钮用 `"sf:rerun:" + handleID`），编码结果若 `len > 64` 报错兜底；
   - `ParseActionHandle(raw string) (kind string, handleID string, optIdx int, err error)`：严格解析 `"sf:<16位ID>:<optIdx>"`（`kind = "decision"`）或 `"sf:rerun:<16位ID>"`（`kind = "rerun"`），非法格式返回 `ErrInvalidActionHandle`。
2. **卡片版本指纹 `ComputeCardFingerprint(commitSHA string, artifactIDs []string) string`**：
   - 复制并按字典序排序 `artifactIDs`（不修改入参切片），计算 `SHA256(strings.TrimSpace(commitSHA) + "\x00" + strings.Join(sortedArtifactIDs, "\x00"))`，取前 16 位小写十六进制字符返回；当 `commitSHA == ""` 且 `len(artifactIDs) == 0` 时返回 `""`。
3. **深链安全拼接辅助**：
   - `BuildRunURL(webBaseURL, runID string) string` 与 `BuildNodeDeepLink(webBaseURL, runID, nodeAddr string) string`：当 `strings.TrimSpace(webBaseURL) == ""` 时返回 `""`（卡片隐藏外跳按钮）；非空时去除末尾 `"/"`，对 `runID` 用 `url.PathEscape`、对 `nodeAddr` 用 `url.QueryEscape` 拼接为 `{base}/runs/{runID}?node={escapedNodeAddr}`（精确对齐 `076` 前端路由契约）。
   - `RenderProgressBar(succeeded, total int) string`：固定输出 10 格确定性进度条（如 `████████░░ 18/24`，`total <= 0` 时返回 `░░░░░░░░░░ 0/0`）。

### 3.3 入站事件、卡片模型与 `Provider` 接口（`internal/im/provider.go`）

```go
type InboundEvent struct {
    ChannelID      string      `json:"channel_id"`
    Sender         Principal   `json:"sender"`
    Surface        ChatSurface `json:"surface"`
    MessageID      string      `json:"message_id"`
    ReplyToMsgID   string      `json:"reply_to_msg_id,omitempty"`
    IsBotMentioned bool        `json:"is_bot_mentioned"`
    Text           string      `json:"text,omitempty"`
    ActionHandle   string      `json:"action_handle,omitempty"` // Raw compact "sf:..." wire payload from button click
    ReceivedAt     time.Time   `json:"received_at"`
}

type CardButtonSpec struct {
    Label           string `json:"label"`
    ActionHandle    string `json:"action_handle,omitempty"` // Compact <=32B wire token for interactive callback
    URL             string `json:"url,omitempty"`           // Mutually exclusive link button (e.g. ?node= deep link)
    Style           string `json:"style,omitempty"`         // "primary" | "danger" | "default"
    RequireFeedback bool   `json:"require_feedback,omitempty"`
}

type RunSummaryCardModel struct {
    RunID          string    `json:"run_id"`
    Namespace      string    `json:"namespace"`
    Status         string    `json:"status"`
    TotalNodes     int       `json:"total_nodes"`
    SucceededNodes int       `json:"succeeded_nodes"`
    RunningNodes   int       `json:"running_nodes"`
    WaitingNodes   int       `json:"waiting_nodes"`
    FailedNodes    int       `json:"failed_nodes"`
    ProgressBar    string    `json:"progress_bar"`
    RunURL         string    `json:"run_url,omitempty"`
    UpdatedAt      time.Time `json:"updated_at"`
}

type DecisionCardModel struct {
    CardID          string           `json:"card_id"`
    RunID           string           `json:"run_id"`
    Namespace       string           `json:"namespace"`
    NodeAddr        string           `json:"node_addr"`
    Epoch           uint64           `json:"epoch"`
    Kind            string           `json:"kind"` // "trap_human" | "trap_pr_closed" | "request_decision" | "pause_for_human"
    Title           string           `json:"title"`
    BodyMarkdown    string           `json:"body_markdown"`
    ShortCommitSHA  string           `json:"short_commit_sha,omitempty"`
    ArtifactCount   int              `json:"artifact_count,omitempty"`
    RequiresWebForm bool             `json:"requires_web_form,omitempty"` // True when 080a has_widget / widget_html != "" or multi-question / multi-select
    ReplyHint       string           `json:"reply_hint,omitempty"`
    NodeDeepLink    string           `json:"node_deep_link,omitempty"`
    Buttons         []CardButtonSpec `json:"buttons,omitempty"`
}

type DecisionResolutionView struct {
    RunID        string    `json:"run_id"`
    NodeAddr     string    `json:"node_addr"`
    Kind         string    `json:"kind"`
    StatusBadge  string    `json:"status_badge"` // "RESOLVED" | "INVALIDATED"
    SummaryText  string    `json:"summary_text"` // e.g. "已由 [张三-飞书] 选择「批准发布」" or "节点已产生新提交，本卡片已失效"
    NodeDeepLink string    `json:"node_deep_link,omitempty"`
    ResolvedAt   time.Time `json:"resolved_at"`
}

type FailureAlertModel struct {
    RunID             string          `json:"run_id"`
    Namespace         string          `json:"namespace"`
    NodeAddr          string          `json:"node_addr"`
    Epoch             uint64          `json:"epoch"`
    ReasonTitle       string          `json:"reason_title"`       // Already scrubbed via internal/redact
    RedactedTailLines []string        `json:"redacted_tail_lines"` // Max 8 lines, already scrubbed
    NodeDeepLink      string          `json:"node_deep_link,omitempty"`
    RerunButton       *CardButtonSpec `json:"rerun_button,omitempty"`
}

type Provider interface {
    Platform() Platform
    Run(ctx context.Context, onEvent func(context.Context, InboundEvent) error) error
    SendRunSummaryCard(ctx context.Context, target ChatSurface, model RunSummaryCardModel) (MessageRef, error)
    UpdateRunSummaryCard(ctx context.Context, msgRef MessageRef, model RunSummaryCardModel) error
    SendDecisionCard(ctx context.Context, target ChatSurface, model DecisionCardModel) (MessageRef, error)
    UpdateDecisionCardResolved(ctx context.Context, msgRef MessageRef, view DecisionResolutionView) error
    SendFailureAlertCard(ctx context.Context, target ChatSurface, model FailureAlertModel) (MessageRef, error)
    SendTextReply(ctx context.Context, target ChatSurface, replyToMsgID string, markdownText string) error
}

type ProviderFactory func(channelID string, settings map[string]string, secrets map[string]string) (Provider, error)
```

---

## 4. 必测 TDD Red → Green 用例清单（`internal/im/im_test.go`）

1. **`TestPrincipalAndSurfaceValidationRejectsDelimiterInjection`**：
   - 验证全部 7 个合法 `Platform` 通过，未知平台返回 `ErrInvalidPlatform`；
   - 验证 `TenantID` 或 `ImmutableUserID` 含 `"|"`、换行符或空白串时被拒绝，且修改 `DisplayHint` 完全不影响 `Principal.Key()`。
2. **`TestActionHandleCompactnessAndRoundTrip`**：
   - 连续生成 100 个 `decision` 与 `rerun` 句柄，断言字节长度全部 `<= 32`（远小于 Telegram 64B 上限），`ParseActionHandle` 100% 精确还原 `kind`、`handleID` 与 `optIdx`，篡改前缀或越界索引均返回 `ErrInvalidActionHandle`。
3. **`TestComputeCardFingerprintOrderIndependence`**：
   - 断言 `(sha, ["b", "a"])` 与 `(sha, ["a", "b"])` 生成完全相同的 16 位指纹；`sha` 改变 1 个字符或增删 1 个产物 ID 指纹立即变化。
4. **`TestBuildNodeDeepLinkAndProgressBar`**：
   - 含引号与括号的 Stage 5/6 动态节点地址（如 `dynamic_worker.slices["082"].worker`）经 `BuildNodeDeepLink` 编码后查询参数无损还原；`RenderProgressBar(18, 24)`、`RenderProgressBar(0, 0)`、`RenderProgressBar(30, 24)` 边界钳制正确。
