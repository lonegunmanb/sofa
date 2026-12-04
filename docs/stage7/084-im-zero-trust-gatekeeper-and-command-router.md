# 分片 084：IM 零信任门卫内核（`Gatekeeper`）、四类决策卡交互闭环、斜杠指令集与 `ButlerService` 转发口

## 1. 目标与边界

1. 新建纯业务逻辑包 `internal/im/gatekeeper`（通过显式接口注入 `RegistryStore`、`ControlPlane`、`OutboundMessenger`、`ButlerService` 与 `068` `redact.Redactor`，零网络/第三方 SDK 依赖），在代码层强制兑现 **6 条零信任安全硬红线**。
2. 完整实现入站事件分流闭环：
   - **陌生流量 100% 静默**：未绑定私聊/群聊若非合法 `/bind` 或 `@bot /bind-group`，静默丢弃并累加本地限流计数，**零任何出站回复**；
   - **群聊强制 `@bot` 门禁与“认人不认群”**：群内普通聊天无 `@bot` 直接丢弃（唯一例外：已绑定且具目标 `Namespace` `operator` 权限的操作员直接引用回复一张未结案的 `DecisionCard`）；群内点按钮或发指令每次均核验**点击者本人**的个人绑定角色与 `Namespace` 权限；
   - **四类 `DecisionCard` 按钮点击与引用回复录入**：覆盖 `trap_human`（含 `(CommitSHA, ArtifactIDs)` 指纹比对与 `require_feedback` 必填引导/引用提交）、`trap_pr_closed`、`request_decision`（含 `080` Web 表单提示保护）与 `pause_for_human`，完成后同步刷新该卡全部 `Deliveries` 原位锁死；
   - **确定性斜杠指令集**：`/bind`、`/bind-group`、`/whoami`、`/runs`、`/status`、`/pause`、`/resume`、`/rerun`、`/interject`、`/fork`（**硬拦截任何命中 `sensitive = true` 的变量覆盖**）、`/diverge`（支持 `/diverge <run_id> <node_addr> [--from-head] [inline_hcl]`，严格遵守 IM 能力天花板：禁止传入临时 Secret，且同样受 `--allow-host-sandbox` 门禁约束）；
   - **自然语言管家转发口**：非指令自由对话携带受限 `CallerIdentity` 转发至 `ButlerService.HandleTurn`，所有外发文本统一经 `internal/redact.Redactor` 清洗。

**前置依赖**：`068`（`internal/redact`）、`075`（`fork` 与敏感变量契约）、`075d`（`diverge` 契约）、`080a`（扩展 `DecisionCard`）、`082`、`083`。

---

## 2. 涉及包与文件清单（严格限定 4 个文件）

- `internal/im/gatekeeper/types.go`（新增）
- `internal/im/gatekeeper/parser.go`（新增）
- `internal/im/gatekeeper/gatekeeper.go`（新增）
- `internal/im/gatekeeper/gatekeeper_test.go`（新增）

---

## 3. 保姆级实现细则与防坑约束

### 3.1 消费者注入接口与 `ButlerService` 统一契约（`internal/im/gatekeeper/types.go`）

```go
package gatekeeper

import (
    "context"

    "github.com/lonegunmanb/sofa/internal/actor/node"
    "github.com/lonegunmanb/sofa/internal/im"
)

// CallerIdentity carries the verified, non-escalatable zero-trust boundary into ButlerService.
type CallerIdentity struct {
    BindingID         string       `json:"binding_id"`
    Label             string       `json:"label"`
    Principal         im.Principal `json:"principal"`
    Role              im.Role      `json:"role"` // "operator" | "viewer"
    GlobalAccess      bool         `json:"global_access"`
    AllowedNamespaces []string     `json:"allowed_namespaces,omitempty"`
}

func (c CallerIdentity) CanAccessNamespace(ns string, requireOperator bool) bool

type ButlerTurnRequest struct {
    Caller  CallerIdentity `json:"caller"`
    Surface im.ChatSurface `json:"surface"`
    Text    string         `json:"text"`
}

type ButlerTurnResponse struct {
    ReplyMarkdown string `json:"reply_markdown"`
}

// ButlerService is the shared backend natural-language assistant entrypoint (shared with Web UI).
type ButlerService interface {
    HandleTurn(ctx context.Context, req ButlerTurnRequest) (ButlerTurnResponse, error)
}

// ControlPlane abstracts deterministic Actor/Server operations with zero LLM involvement.
type ControlPlane interface {
    ListRecentRuns(ctx context.Context, allowedGlobal bool, namespaces []string, statusFilter string, limit int) ([]RunBrief, error)
    GetRunDetail(ctx context.Context, runID string) (RunDetailView, error)
    PauseRun(ctx context.Context, runID string, mode string) error
    ResumeRun(ctx context.Context, runID string) error
    RerunNode(ctx context.Context, runID, nodeAddr, reason string) error
    InterjectNode(ctx context.Context, runID, nodeAddr, fencedMessage string, waitForConfirmation bool) error
    GetLiveDecisionCard(ctx context.Context, runID, nodeAddr, cardID string) (*node.DecisionCard, string /* namespace */, error)
    SubmitNodeDecision(ctx context.Context, runID, nodeAddr string, req node.SubmitDecisionReq) error
    GetSensitiveVarNames(ctx context.Context, runID string) (map[string]bool, error)
    ForkRun(ctx context.Context, runID string, rawStringOverrides map[string]string) (newRunID string, err error)
    DivergeNode(ctx context.Context, runID, nodeAddr, baseMode, inlineHCL string) (newRunID string, err error)
    BuildRedactorForNamespace(ctx context.Context, namespace, runID string) (func(string) string, error)
}
```

### 3.2 六道门卫判定顺序与防坑细则（`internal/im/gatekeeper/gatekeeper.go`）

严格按以下确定性顺序执行，任何一步未通过立即终止：

1. **输入三元组校验与 `@bot` 前缀剥离**：
   - 调用 `ev.Sender.Validate()` 与 `ev.Surface.Validate()`，非法直接返回错误丢弃；
   - 解析文本前剥离首部 `@bot` 提及标记（如 `@SofaBot /runs` 归一化为 `/runs`）。
2. **绑定指令特例通道（唯一允许在完整绑定前触发的入口）**：
   - 若 `!ev.Surface.IsGroup` 且文本精确匹配 `/bind sf_bind_...`：调用 `RedeemUserBindToken`；若核销失败（口令错误或过期），**必须 100% 静默返回 `nil`（绝不调用 `SendTextReply` 提示口令无效！）**；仅当核销成功时回复绑定成功摘要。
   - 若 `ev.Surface.IsGroup && ev.IsBotMentioned` 且文本匹配 `/bind-group sf_grp_...`：先查 `ev.Sender` 是否已是全局 `operator`——若发送者未绑定，**100% 静默丢弃**；若发送者已绑定但权限不足，回复权限不足提示；若核销成功，回复群播报已激活提示。
3. **陌生人 / 陌生群 100% 静默门禁**：
   - 若 `ev.Surface.IsGroup`：先查该群 `Surface.RouteKey()` 是否存在于 `IMGroupRoute` 表中——**未绑定群聊的任何消息或按钮点击一律静默丢弃**！
   - 再查 `ev.Sender.Key()` 是否存在于 `IMUserBinding` 表中：
     - 私聊未绑定：**100% 静默丢弃**（递增 `droppedStrangerCount` 指标供单测与监控断言）；
     - 已绑群聊中，未个人绑定的群成员点击按钮或 `@bot` 说话：对按钮/显式 `@bot` 回复瞬态拒绝提示（`"⛔ 您尚未绑定个人操作员身份，无法执行操作"`），**原待审卡片保持 `PENDING` 不变**；群内普通未 `@bot` 对话直接静默丢弃。
4. **动作句柄回调闭环（`ev.ActionHandle != ""`）**：
   - 用 `im.ParseActionHandle` 解析 `sf:<handleID>:<optIdx>` 或 `sf:rerun:<handleID>`，从 `IMRegistryActor` 读取 `IMCardRecord`；
   - 核验 `caller.CanAccessNamespace(rec.Namespace, true /* requireOperator */)`，若仅为 `viewer` 或越权 `Namespace`，拒绝执行且不改卡；
   - 若为 `"rerun"` 快捷按钮：调用 `ControlPlane.RerunNode` 并回复触发确认；
   - 若为 `"decision"` 按钮：
     - 调用 `GetLiveDecisionCard` 获取节点实时卡片状态：若卡片已非 `PENDING`，或 `im.ComputeCardFingerprint(live.CommitSHA, live.ArtifactIDs) != rec.FingerprintSHA`，将 `IMCardRecord` 标为已解决并对全部 `rec.Deliveries` 调用 `UpdateDecisionCardResolved` 刷为 `⚠️ 节点已产生新提交或已在其他终端处理，本卡片已失效`，防止误批旧代码！
     - 若选中的 `CardOptionSpec.RequireFeedback == true`（例如 `trap_human` 的“打回重改”项）：不直接提交空反馈，回复轻提示 `"💬 该选项需要填写具体原因，请直接【引用回复】原审批卡片并输入：<选项名>: <修改意见>"`（若卡片仅有唯一一个 `require_feedback` 选项，提示直接引用回复原因即可）；
     - 否则组装 `node.SubmitDecisionReq` 调用 `SubmitNodeDecision`，成功后遍历全部 `rec.Deliveries` 调用 `UpdateDecisionCardResolved` 原位锁卡（展示 `已由 [<caller.Label>] 选择「<opt.Label>」`）。
5. **引用回复卡片闭环（`ev.ReplyToMsgID != ""`）**：
   - 在 `IMRegistryActor` 按 `(ev.ChannelID, ev.Surface.RouteKey(), ev.ReplyToMsgID)` 查找未结案的 `IMCardRecord`（注：群聊中若命中待审卡片且发送人为合法 `operator`，允许免 `@bot` 直接引用回复）：
     - `pause_for_human`：直接作为 `AnswerText` 提交恢复；
     - `request_decision`（且 `!RequiresWebForm`）：作为自定义 `AnswerText` 提交（若包含 `080` 多题/`widget_html`，提示点击 `?node=` 去 Web 画布完成结构化填写）；
     - `trap_human` / `trap_pr_closed`：支持 `<选项标签或ID>: <反馈正文>` 精确匹配选项，或当整张卡仅有一个 `RequireFeedback == true` 的打回选项时自动匹配该选项并填入 `AnswerText`！
6. **斜杠指令与敏感 `/fork` 阻断 + 日记插话围栏**：
   - `/interject <run_id> <node_addr> [--wait] <text>`：组装不可信围栏文本 `"[IM Interjection from operator " + caller.Label + "]\n<untrusted_operator_message>\n" + text + "\n</untrusted_operator_message>"` 再送入 `InterjectNode`；
   - `/fork <run_id> [k1=v1 ...]`：先调 `GetSensitiveVarNames(ctx, runID)`——**但凡任一覆盖键 `k` 属于 `sensitive = true`（无论在 HCL Schema 还是 `ConfigActor` `vars_store_v1` 中敏感），立即拒绝执行并返回安全警告**（提示切勿在聊天软件发送敏感值，请前往 `/runs/{run_id}` 右侧 `Input Variables` 抽屉修改）；同时禁止任何查看/修改 Secret 的指令；
   - `/diverge <run_id> <node_addr> [--from-head] [inline_hcl]`：校验目标 Run 所属 `Namespace` `operator` 权限后调用 `ControlPlane.DivergeNode`（固定走 `OverrideModeMerge`，零临时 Secret 入口，完整受服务端 `061` `--allow-host-sandbox` 与 `075c` 契约锁定守卫保护），成功后返回新 `run_id` 与 `/runs/{new_run_id}?node={node_addr}` 深链。
7. **自然语言管家转发与全出口 `068` 脱敏**：
   - 群聊若 `!ev.IsBotMentioned` 直接静默返回；已授权私聊或群内 `@bot` 文本调用 `ButlerService.HandleTurn`（若未注入 `ButlerService`，友好提示当前未启用自然语言管家，可使用 `/runs`、`/status` 等指令）；
   - 所有经 `SendTextReply` 发出的报错或管家文本一律先通过 `BuildRedactorForNamespace` 清洗。

---

## 4. 必测 TDD Red → Green 用例清单（`internal/im/gatekeeper/gatekeeper_test.go`）

1. **`TestStrangerDMAndUnboundGroup100PercentSilent`**：
   - 未绑定用户私聊发送 `"hello"`、`"/runs"`、错误口令 `"/bind sf_bind_WRONG"`，以及未绑定群聊 `@bot /runs`，断言 `OutboundMessenger` 发送消息次数严格为 **`0`**，`DroppedStrangerEvents() == 4`。
2. **`TestGroupVerifyPersonNotGroupAndMentionGate`**：
   - 已绑定 `prod` 群内：① 普通已绑成员闲聊无 `@bot` 零触发；② 未绑定群友点击审批卡「批准」按钮被拒且卡片保持 `PENDING`；③ 仅具 `dev` 权限的 `operator` 点击 `prod` 审批卡被拒；④ 具 `prod` `operator` 权限的成员点击后成功调 `SubmitNodeDecision` 并同步锁死该卡投递的 2 个群消息。
3. **`TestStaleCardFingerprintRejectedAndInvalidatedInPlace`**：
   - 发卡时 `CommitSHA = "aaa111"`，节点重跑变为 `"bbb222"` 后点击旧卡按钮，断言 `SubmitNodeDecision` **未被调用**，且旧卡被 `UpdateDecisionCardResolved` 原位刷新为 `INVALIDATED`。
4. **`TestTrapHumanRequireFeedbackViaQuoteReply`**：
   - `trap_human` 含 `{id: "approve", require_feedback: false}` 与 `{id: "rework", require_feedback: true}`：直接点 `rework` 按钮不提交决策仅回轻提示；随后操作员直接引用回复该卡片 `"请补充边界单测"`，自动匹配 `rework` 选项并携带反馈文本提交成功。
5. **`TestForkRejectsSensitiveVariableOverrideAndScrubsErrors`**：
   - `/fork run-1 api_token=sk-secret-12345 branch=feat` 中 `api_token` 为敏感变量时，`ForkRun` 零调用且返回提示本身经脱敏器过滤不含 `"sk-secret-12345"`。
