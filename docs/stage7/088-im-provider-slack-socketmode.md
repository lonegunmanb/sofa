# 分片 088：Slack Socket Mode 免公网长连接与 Block Kit 交互卡片适配器

> **⚠️ 强制前置门禁（STOP BEFORE `/speckit-specify` OR CODING）**：
> 本分片直接实现 **Slack Block Kit 看板/审批卡片排版与子线程交互 UI**。在启动本分片规格编写或编码前，**必须确认已完成针对 IM 卡片消息交互 UI 的专项 `/grill-me` 定稿**；若尚未完成，Agent **必须立即停下并提醒用户先执行 `/grill-me` 对齐卡片交互细节**！

## 1. 目标与边界

1. 引入 `github.com/slack-go/slack`（含 `slackevents` 与 `socketmode` 子包）新建 `internal/im/providers/slack`，通过官方 Socket Mode（`xapp-` App-Level Token + `xoxb-` Bot User OAuth Token）建立纯出站 WSS 长连接，无需任何公网 Webhook URL。
2. 严格提取 Slack 不可变身份三元组：
   - `tenant_id`：普通工作区取 `team_id`（`T...`）；Enterprise Grid 场景若 `enterprise_id` 非空则取 `enterprise_id + ":" + team_id`；
   - `immutable_user_id`：固定取 `U...` / `W...` 成员 ID，严禁使用可变 Display Name；
   - `immutable_chat_id`：取频道/私聊 ID（`C...` / `G...` / `D...`，`D` 开头或 `channel_type == "im"` 判定 `IsGroup = false`，其余频道/多人会话判定 `IsGroup = true`）。
3. 实现完整 Block Kit 卡片与子线程挂载闭环：
   - `SendRunSummaryCard` 返回 `MessageRef{MessageID: ts, ThreadID: ts}`，使后续同 Run 的 `DecisionCard` 与 `FailureAlertCard` 自动通过 `MsgOptionTS(target.ThreadID)` 聚合在该 Run 主看板卡的子线程下，保持主频道极度清爽；
   - `EventTypeInteractive`（`block_actions`）回调立即 `Ack(*evt.Request)`，提取 `action.Value`（`sf:...` 短句柄）与点击者 `payload.User.ID` 送入门卫；
   - `UpdateRunSummaryCard` 与 `UpdateDecisionCardResolved` 调用 `UpdateMessage` 原位替换 Block Kit 结构锁死已审卡片。

**前置依赖**：`082`。

---

## 2. 涉及包与文件清单（严格限定 3 个源码/测试文件 + `go.mod`）

- `internal/im/providers/slack/provider.go`（新增）
- `internal/im/providers/slack/blocks.go`（新增）
- `internal/im/providers/slack/provider_test.go`（新增）
- `go.mod` / `go.sum`

---

## 3. 保姆级实现细则与防坑约束

### 3.1 凭据校验与连接生命周期（`internal/im/providers/slack/provider.go`）

1. **双 Token 格式强校验**：
   - `secrets["app_token"]` 必须以 `"xapp-"` 开头；`secrets["bot_token"]` 必须以 `"xoxb-"` 开头，缺失或前缀错配（如把两个填反）在构造阶段直接返回清晰配置错误（不打印 Token 值本身！）；
   - 支持 `settings["api_url"]` 覆盖 API 基址（用于单测注入本地 `httptest.Server` 模拟 `apps.connections.open`、`auth.test`、`chat.postMessage` 与 `chat.update`）。
2. **启动自检与机器人自身过滤**：
   - `Run(ctx, onEvent)` 启动时先调 `auth.test` 获取 `botUserID` 与默认 `teamID`；
   - 处理 `EventsAPI` 中的 `MessageEvent` / `AppMentionEvent` 时：
     - **严禁重复触发**：Slack 群内 `@bot hello` 会同时投递一条 `app_mention` 和一条普通 `message` 事件！统一约定：**忽略 `bot_id != ""`、`sub_type != ""`（如 `message_changed`、`bot_message`）的消息；在群聊中若同时订阅了 `message.channels` 与 `app_mention`，按 `(channel, ts)` 做最近 256 条内存去重**，确保同一句话绝不触发两次命令或管家对话！
     - 群聊 `@bot` 判定：文本包含 `"<@" + botUserID + ">"`（或事件本身为 `AppMentionEvent`）时 `IsBotMentioned = true`，并在传入 `InboundEvent.Text` 前剥离开头的 `<@botUserID>`；
     - 引用/子线程回复关联：在 Slack 中，用户回复某张 `DecisionCard` 通常是在该卡片所在消息下点“Reply in thread”（`ev.ThreadTimeStamp != ""` 且 `ev.TimeStamp != ev.ThreadTimeStamp`）。当 `ThreadTimeStamp` 非空时将其填入 `ReplyToMsgID`（若卡片本身发在主看板的子线程内，则同时支持用户 `@bot` 引用链接或回复该子线程最新待审卡）。
3. **Slash Commands Socket Mode 兼容**：
   - 若管理员在 Slack App 后台额外配置了原生 Slash Command（`EventTypeSlashCommand`），适配器同样立即 `Ack` 并将其拼装为等价的 `InboundEvent{Text: cmd.Command + " " + cmd.Text, IsBotMentioned: true}` 无缝复用同一套 `084` `Gatekeeper` 逻辑！

### 3.2 Block Kit 渲染规范（`internal/im/providers/slack/blocks.go`）

1. **Slack `mrkdwn` 转义**：
   - Slack `mrkdwn` 使用 `&amp;`、`&lt;`、`&gt;` 转义 `&`、`<`、`>`（否则节点地址或报错中的 `<nil>`、`vector<int>` 会被误解析为用户/频道链接），并提供单行链接语法 `<url|打开 DAG 画布审阅产物>`。
2. **按钮 `ActionID` 唯一性**：
   - 同一个 `ActionBlock` 内每个 `ButtonBlockElement` 的 `ActionID` 必须唯一（如 `"sofa_btn_0"`, `"sofa_btn_1"`, `"sofa_btn_link"`），交互按钮将 `sf:...` 短句柄放在 `btn.Value` 中，外跳深链按钮设置 `btn.URL = model.NodeDeepLink`；
   - `UpdateDecisionCardResolved` 将原 `ActionBlock` 替换为 `ContextBlock`（展示 `✅ RESOLVED · <view.SummaryText>`）加可选单个画布深链按钮，彻底移除可点击审批按钮。

---

## 4. 必测 TDD Red → Green 用例清单（`internal/im/providers/slack/provider_test.go`）

1. **`TestSlackTokenPrefixValidationWithoutLeakingSecrets`**：
   - 传反 `xoxb-` 与 `xapp-` 或传空串时立即报错，且错误消息不含任何传入密钥子串。
2. **`TestSlackSocketModeLoopbackDedupBlockActionsAndThreadMounting`**：
   - 启动本地模拟 `apps.connections.open` WebSocket 服务与 Web API `httptest.Server`：
     1. 验证同一条 `@bot /status run-1` 即使先后到达 `message` 和 `app_mention` 两个信封，`onEvent` 仅触发 **`1`** 次；
     2. 验证 `SendRunSummaryCard` 返回 `ThreadID == ts`，后续 `SendDecisionCard` 请求体携带 `thread_ts` 挂入子线程；
     3. 模拟推送 `block_actions` 交互帧，断言服务端收到 Socket Mode `ack` 帧、`onEvent` 拿到精确 `(team_id, U_USER_ID, sf:...)`，且调用 `UpdateDecisionCardResolved` 发出 `chat.update` 移除交互按钮。
