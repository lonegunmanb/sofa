# 分片 089：国内办公双通道适配器（飞书 / Lark WebSocket + 钉钉 Stream 模式）

> **⚠️ 强制前置门禁（STOP BEFORE `/speckit-specify` OR CODING）**：
> 本分片直接实现 **飞书交互卡片与钉钉互动卡片的视觉结构、按钮与原位锁卡 UI**。在启动本分片规格编写或编码前，**必须确认已完成针对 IM 卡片消息交互 UI 的专项 `/grill-me` 定稿**；若尚未完成，Agent **必须立即停下并提醒用户先执行 `/grill-me` 对齐卡片交互细节**！

## 1. 目标与边界

1. 引入 `github.com/larksuite/oapi-sdk-go/v3`（含 `ws` 与 `event/dispatcher/callback` 子包）新建 `internal/im/providers/feishu`：
   - 免公网官方 WebSocket 长连接（同时支持国内飞书 `open.feishu.cn` 与国际版 Lark `open.larksuite.com` 域名切换）；
   - 不可变身份提取：`tenant_id = event.Header.TenantKey`，`immutable_user_id = sender.SenderId.OpenId`（`ou_xxx`，绝不用手机号或姓名），会话 `immutable_chat_id = message.ChatId`（`chat_type == "p2p"` 为私聊，`"group"` 为群聊）；
   - 飞书交互卡片 JSON 构建、`card.action.trigger` 长连接同步回调响应及 `im.V1.Message.Patch` 跨群原位锁卡。
2. 引入 `github.com/open-dingtalk/dingtalk-stream-sdk-go` 新建 `internal/im/providers/dingtalk`：
   - 免公网官方 Stream 模式长连接；
   - 不可变身份提取：`tenant_id = chatbotCorpId`（兜底配置的 `corp_id`），`immutable_user_id = senderStaffId`（企业内部应用固定工号 ID，外部兜底 `senderId`），`conversationType == "1"` 为单聊、`"2"` 为群聊（`conversationId`）；
   - 钉钉互动卡片 / ActionCard 构建、Stream 卡片回调处理与互动卡片原位状态更新。
3. 配套本地模拟 HTTP + WebSocket 回环单测，零公网依赖。

**前置依赖**：`082`。

---

## 2. 涉及包与文件清单（严格限定 6 个源码/测试文件 + `go.mod`）

- `internal/im/providers/feishu/provider.go`（新增）
- `internal/im/providers/feishu/cards.go`（新增）
- `internal/im/providers/feishu/provider_test.go`（新增）
- `internal/im/providers/dingtalk/provider.go`（新增）
- `internal/im/providers/dingtalk/cards.go`（新增）
- `internal/im/providers/dingtalk/provider_test.go`（新增）
- `go.mod` / `go.sum`

---

## 3. 保姆级实现细则与防坑约束

### 3.1 飞书 / Lark 适配器防坑细则（`internal/im/providers/feishu/`）

1. **配置字段与国际版 Lark 兼容**：
   - `settings["app_id"]`（必填，如 `cli_xxx`），`secrets["app_secret"]`（必填）；
   - `settings["domain"]`：默认 `"feishu"`（`lark.FeishuBaseUrl`），填 `"lark"` 时切为 `lark.LarkBaseUrl`，填 `http://...` / `https://...` 自定义地址时直接透传（既支持私有化飞书部署，又方便单测注入本地 `httptest.Server`！）。
2. **飞书 `@bot` 占位符清洗与引用回复提取**：
   - 飞书群消息文本中 `@机器人` 会被替换为占位符（如 `"@_user_1 /runs"`），同时 `message.Mentions` 数组包含每个占位符 `Key` 对应的 `Id.OpenId`；
   - 启动连接前调一次获取机器人信息（或比对 `mention.Id.OpenId == botOpenID` / 在机器人仅接收 `@` 消息模式下识别自身 mention）判定 `IsBotMentioned`，并将自身占位符 `@_user_k` 从 `Text` 中替换清除后再交给 `Gatekeeper` 解析指令；
   - 引用回复识别：当用户在飞书内“回复（Reply）”某张审批卡片时，`message.ParentId` 指向被回复原卡片的 `message_id`（`om_xxx`），直接将其填入 `InboundEvent.ReplyToMsgID`！
   - 事件幂等防重：飞书长连接偶发网络抖动重推同一 `event_id`，维护最近 512 个 `Header.EventID` 的环形去重缓存。
3. **卡片按钮回调与跨会话原位锁卡**：
   - 交互卡片按钮设置 `"value": {"action_handle": "sf:..."}`，外跳深链按钮使用 `"multi_url": {"url": model.NodeDeepLink}`；
   - `OnP2CardActionTrigger` 收到点击时提取 `event.Operator.OpenId`、`event.Context.OpenChatId`、`event.Context.OpenMessageId` 与 `action_handle` 同步调用 `onEvent`；
   - `UpdateRunSummaryCard` 与 `UpdateDecisionCardResolved` 统一调用 `client.Im.V1.Message.Patch`（传入 `message_id` 与新卡片 JSON 字符串），这样即使卡片是在 Web UI 被批完，或者同时发到了 2 个飞书群，都能主动把所有群里的飞书卡片原位锁死！

### 3.2 钉钉 Stream 适配器防坑细则（`internal/im/providers/dingtalk/`）

1. **配置字段与连接接口抽象**：
   - `settings["client_id"]`（即 AppKey，必填）、`secrets["client_secret"]`（即 AppSecret，必填）、可选 `settings["card_template_id"]` / `settings["robot_code"]` 及单测用自定义 Endpoint 覆盖；
   - 将底层 Stream 客户端与 OpenAPI HTTP 调用收敛在薄接口 `dingStreamTransport` 后，使单测无需连真实 `api.dingtalk.com` 即可完整驱动消息回调、卡片点击与卡片更新请求。
2. **群聊 `@bot` 与引用消息提取**：
   - 钉钉 `BotCallbackDataModel` 自带布尔字段 `IsInAtList`：群聊（`ConversationType == "2"`）直接以 `data.IsInAtList` 作为 `IsBotMentioned` 权威判据；
   - 若消息携带 `repliedMsgId`（或原卡片 `outTrackId` 引用），填入 `ReplyToMsgID`；
   - 互动卡片唯一业务追踪号 `outTrackId` 设为确定性 `"sofa-card-" + uuid/seq` 并存入 `MessageRef.MessageID`，按钮回调 `RegisterCardCallbackRouter` 收到 `ActionHandle` 与操作人 `StaffId`/`UserId` 后触发 `onEvent`，结案后通过互动卡片更新接口将按钮组替换为已决状态栏。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`TestFeishuProviderLarkDomainSwitchMentionPlaceholderAndCardPatch`**：
   - 本地模拟飞书 Token、消息发送、`Patch` 更新与 `P2MessageReceiveV1` / `P2CardActionTrigger` 事件分发：
     1. 验证 `"@_user_1 /pause run-9"` 自动剥离 `@_user_1` 并提取 `(tenant_key, ou_xxx)`；
     2. 验证重复 `event_id` 仅触发 1 次 `onEvent`；
     3. 验证引用回复 `parent_id = "om_card_1"` 准确映射为 `ReplyToMsgID`，且 `UpdateDecisionCardResolved` 发出 `PATCH /open-apis/im/v1/messages/om_card_1`。
2. **`TestDingTalkStreamProviderCallbackStaffIDAndCardUpdate`**：
   - 本地模拟钉钉机器人文本回调与互动卡片按钮回调：验证群聊 `IsInAtList == false` 时 `IsBotMentioned == false`、优先取 `senderStaffId` 作为 `ImmutableUserID`（缺失时回退 `senderId`），以及卡片原位更新载荷正确性。
