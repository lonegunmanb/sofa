# 分片 087：海外与极客双通道适配器（Telegram Long Polling + Discord Gateway WebSocket）

> **⚠️ 强制前置门禁（STOP BEFORE `/speckit-specify` OR CODING）**：
> 本分片直接实现 **Telegram 与 Discord 的卡片排版、按钮布局与原位锁卡交互 UI**。在启动本分片规格编写或编码前，**必须确认已完成针对 IM 卡片消息交互 UI 的专项 `/grill-me` 定稿**；若尚未完成，Agent **必须立即停下并提醒用户先执行 `/grill-me` 对齐卡片交互细节**！

## 1. 目标与边界

1. 引入 `github.com/go-telegram/bot` 实现 `internal/im/providers/telegram`：
   - 免公网 HTTPS Long Polling（`getUpdates`）；
   - 不可变身份提取：`tenant_id = "telegram"`，`immutable_user_id = strconv.FormatInt(from.ID, 10)`，`immutable_chat_id = strconv.FormatInt(chat.ID, 10)`（支持 Supergroup `MessageThreadID` 子话题挂载）；
   - MarkdownV2 严格转义渲染 + `InlineKeyboardMarkup`（按钮 `CallbackData` 直接填入 `082` `<= 32B` `sf:...` 短句柄，外跳深链填 `URL` 按钮）、`CallbackQuery` 应答（`answerCallbackQuery` 消转圈）与 `editMessageText` 原位锁卡；
   - 准确识别 HTTP `409 Conflict`（多实例抢轮询）包装可识别错误供 `085` 抖动退避平滑收敛，且**任何报错日志/返回值严禁包含 `/bot<TOKEN>/` URL 明文**！
2. 引入 `github.com/bwmarrin/discordgo` 实现 `internal/im/providers/discord`：
   - Gateway WebSocket 长连接（按需开启最小 `IntentsGuildMessages | IntentsDirectMessages | IntentsMessageContent`）；
   - 不可变身份提取：服务器群聊 `tenant_id = m.GuildID`（私聊固定 `"dm"`），Snowflake 数字串 `author.ID` 与 `channel_id`；
   - Rich Embeds + `ActionsRow` Buttons（`CustomID = sf:...` 或 `Link` 样式深链按钮）、`InteractionCreate` 按钮回调响应与 `ChannelMessageEditComplex` 原位锁卡、`MessageReference` 引用回复解析及子线程挂载。
3. 全部单测通过本地 `httptest.Server`（及本地 WS 测试桩）完成离线回环验证，零外网依赖。

**前置依赖**：`082`。

---

## 2. 涉及包与文件清单（严格限定 6 个源码/测试文件 + `go.mod`）

- `internal/im/providers/telegram/provider.go`（新增）
- `internal/im/providers/telegram/cards.go`（新增）
- `internal/im/providers/telegram/provider_test.go`（新增）
- `internal/im/providers/discord/provider.go`（新增）
- `internal/im/providers/discord/cards.go`（新增）
- `internal/im/providers/discord/provider_test.go`（新增）
- `go.mod` / `go.sum`

---

## 3. 保姆级实现细则与防坑约束

### 3.1 Telegram 适配器防坑细则（`internal/im/providers/telegram/`）

1. **配置与密钥字段约定**：
   - `secrets["bot_token"]`（必填）；可选 `settings["api_base_url"]`（用于企业自建 Bot API 代理及单测注入 `httptest.Server.URL`）。
2. **错误中 Token URL 强制剥离（高危红线！）**：
   - Telegram HTTP API 路径形如 `https://api.telegram.org/bot123456:ABC-DEF/getUpdates`。标准 `net/http` 网络错误（`*url.Error`）会直接把完整含 Token 的 URL 拼进 `err.Error()`！
   - 适配器所有方法返回 `error` 前**必须通过 `sanitizeTelegramError(err, botToken)` 将 `botToken` 替换为 `[redacted]`**，绝不允许 Bot Token 流入 `IMConnectionManager.LastError` 或服务端日志！
3. **MarkdownV2 安全转义与 64B 按钮校验**：
   - 实现 `EscapeMarkdownV2(s string) string` 转义 `_*[]()~`>#+-=|{}.!\` 全部保留字符，防止节点名中的 `_`（如 `worker.default.my_task`）或括号导致 Telegram 返回 `400 Bad Request: can't parse entities` 丢卡！
   - 群聊 `@bot` 判定：在 `Run` 启动时调用 `getMe` 缓存机器人自身 `botUsername` 与 `botID`；群消息中仅当 `entities` 含匹配 `@<botUsername>` 的 `mention` / `bot_command@<botUsername>`（或 `text_mention` 命中 `botID`）时设置 `IsBotMentioned = true`；
   - 引用回复提取：若 `msg.ReplyToMessage != nil`，设置 `ReplyToMsgID = strconv.Itoa(msg.ReplyToMessage.ID)`；
   - `CallbackQuery` 处理：收到按钮点击时先调 `answerCallbackQuery` 防止客户端按钮一直转圈，随后构造 `InboundEvent{ActionHandle: cq.Data, Sender: Principal{PlatformTelegram, "telegram", strconv.FormatInt(cq.From.ID, 10), ...}}` 回调上层。

### 3.2 Discord 适配器防坑细则（`internal/im/providers/discord/`）

1. **配置与密钥字段约定**：
   - `secrets["bot_token"]`（必填，自动标准化 `"Bot "` 前缀）；可选 `settings["api_base_url"]` 与自定义 WS 拨号器供单测回环。
2. **不可变 Snowflake 身份与防自环过滤**：
   - **必须忽略 `m.Author.Bot == true` 或 `m.Author.ID == selfBotID` 的机器人自身消息**，防止自问自答死循环；
   - 私聊判定：`m.GuildID == ""` 时 `Surface.IsGroup = false, TenantID = "dm"`；否则 `Surface.IsGroup = true, TenantID = m.GuildID`；
   - 群聊 `@bot` 判定：检查 `m.Mentions` 中是否包含 `selfBotID`，并从 `Text` 中清理 `<@selfBotID>` / `<@!selfBotID>` 标记；
   - 引用回复提取：若 `m.MessageReference != nil && m.MessageReference.MessageID != ""`，设置 `ReplyToMsgID = m.MessageReference.MessageID`。
3. **每行最多 5 个按钮自动分行（Discord `ActionsRow` 限制）**：
   - Discord 单个 `ActionsRow` 最多容纳 `5` 个 Button，每个消息最多 `5` 行；构造 `DecisionCard` 按钮组（含末尾 `Link` 样式 `?node=` 深链按钮）时自动按每 5 个切片装入多个 `ActionsRow`；
   - `InteractionCreate`（`InteractionApplicationCommand` / `InteractionMessageComponent`）：收到按钮点击后立即返回 `InteractionResponseDeferredMessageUpdate`（3 秒内应答 Discord 网关要求），再将 `ActionHandle = data.CustomID` 与点击者 `Member.User.ID`（私聊取 `Interaction.User.ID`）送入 `onEvent`；后续 `UpdateDecisionCardResolved` 通过 `ChannelMessageEditComplex` 将按钮数组置空或仅保留深链 `Link` 按钮，彻底锁死原卡。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`TestTelegramProviderLoopbackMarkdownV2CallbackAndTokenSanitization`**：
   - 用本地 `httptest.Server` 模拟 `getMe`、`getUpdates`、`sendMessage`、`editMessageText` 与 `answerCallbackQuery`：
     1. 含 `worker.default.build_app["0"]` 特殊字符的 `DecisionCard` 发送不报实体解析错误，且生成的 `callback_data` 实测 `< 32` 字节；
     2. 模拟用户点击按钮与引用回复消息，`onEvent` 收到精确十进制数字 `ImmutableUserID`（忽略 `@username` 改名）与 `ReplyToMsgID`；
     3. 模拟服务端断开或返回 `409 Conflict`，断言返回的 `error` 字符串中**绝对不包含 `bot_token` 明文**。
2. **`TestDiscordProviderGatewayLoopbackEmbedButtonsAndMentionGate`**：
   - 本地模拟 Discord REST + Gateway WS：验证机器人忽略自身消息、群聊 `<@botID>` 识别、超 5 个选项自动拆多行 `ActionsRow`、按钮点击 `DeferredMessageUpdate` 应答及 `UpdateDecisionCardResolved` 原位移除交互按钮。
