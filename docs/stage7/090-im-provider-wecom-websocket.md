# 分片 090：企业微信智能机器人 WebSocket 长连接与模板卡片适配器

> **⚠️ 强制前置门禁（STOP BEFORE `/speckit-specify` OR CODING）**：
> 本分片直接实现 **企业微信 `template_card` 模板卡片布局与引用回复交互 UI**。在启动本分片规格编写或编码前，**必须确认已完成针对 IM 卡片消息交互 UI 的专项 `/grill-me` 定稿**；若尚未完成，Agent **必须立即停下并提醒用户先执行 `/grill-me` 对齐卡片交互细节**！

## 1. 目标与边界

1. 引入 `github.com/wenerme/go-wecom`（或对齐企微智能机器人官方 WSS 帧协议封装无 CGO 客户端）新建 `internal/im/providers/wecom`，支持免公网端口的企业微信智能机器人出站长连接（`aibotid` + `secret` 握手认证与心跳保活）。
2. 严格提取企微不可变身份三元组：
   - `tenant_id`：取企业 `corpid`（若智能机器人仅下发 `aibotid` 则固定拼 `"wecom:" + aibotid`）；
   - `immutable_user_id`：固定取企业通讯录不可改名的 `from.userid`；
   - `immutable_chat_id`：群聊（`chattype == "group"`）取 `chatid`，单聊（`chattype == "single"`）取 `"dm:" + from.userid`。
3. 实现模板卡片交互与 `quote` 引用回复关联：
   - 构建企微按钮交互型 `template_card`（`button_interaction` 携带 `sf:...` 短句柄作为按钮 `key`，底部跳转列表携带 `?node=` 深链）；
   - 解析企微特有的 `quote` 引用消息结构（通过原卡片 `msgid` 或卡片首行隐藏锚点标识匹配 `ReplyToMsgID`），使“引用回复卡片输入打回理由 / 恢复暂停”体验与其他 6 个平台 100% 一致；
   - 准确识别企微同账号顶号断连码（`Replaced` / 异地重连踢出），返回可分类错误配合 `085` 抖动退避与单活租约防互踢。

**前置依赖**：`082`。

---

## 2. 涉及包与文件清单（严格限定 3 个源码/测试文件 + `go.mod`）

- `internal/im/providers/wecom/provider.go`（新增）
- `internal/im/providers/wecom/cards.go`（新增）
- `internal/im/providers/wecom/provider_test.go`（新增）
- `go.mod` / `go.sum`

---

## 3. 保姆级实现细则与防坑约束

### 3.1 连接握手、心跳与互踢码处理（`internal/im/providers/wecom/provider.go`）

1. **配置与密钥约定**：
   - `settings["bot_id"]`（智能机器人 `aibotid`，必填）、可选 `settings["corp_id"]`、可选 `settings["ws_url"]`（默认企微官方智能机器人 WSS 端点，单测注入本地 `httptest` WebSocket URL）；
   - `secrets["secret"]`（机器人长连接 Secret，必填，任何报错中严禁打印该 Secret 明文）。
2. **群聊 `@bot` 门禁与引用结构提取**：
   - 企微智能机器人在群聊中默认仅推送 `@机器人` 的消息（或推送带 `@RobotName` 前缀的文本）：适配器同时检查消息体 `@` 元数据并剥离首部 `@机器人名` 前缀，群聊消息显式标记 `IsBotMentioned`；
   - 当用户长按某张审批模板卡片选择「引用」并发送修改意见时：
     1. 若下发帧包含 `quote.msgid`，直接赋给 `InboundEvent.ReplyToMsgID`；
     2. 若部分客户端版本引用卡片仅回传卡片标题摘要文本（不含原 `msgid`），在发出的 `DecisionCard` 副标题固定嵌入短锚点 `[#sf:<handleID>]`，适配器正则提取到该锚点时自动合成虚拟关联或填充对应消息引用，双保险确保企微手机端与桌面端引用回复 100% 命中！
3. **`Replaced` 互踢保护**：
   - 当收到服务端踢下线帧（如另一连接抢占同一 `aibotid`）时，**绝不在 `Provider.Run` 内部死循环毫秒级重连**（否则两台机器毫秒级互踢会瞬间打爆企微频率限制），而是立即返回包装后的 `ErrSessionReplaced` 交由外层 `085` `IMConnectionManager` 先复核 `IMLeaseActor` 租约归属再按抖动退避处理！

### 3.2 模板卡片按钮与原位替换（`internal/im/providers/wecom/cards.go`）

1. **`button_interaction` 卡片限制**：
   - 企微单个按钮交互卡片按钮数存在平台上限（通常最多 4～6 个按钮）：若选项不超过上限则逐项渲染按钮（`key = sf:<handleID>:<idx>`）；若超限或 `RequiresWebForm == true`（含 `080` `widget_html`/多选题），自动收敛为正文编号说明 + `jump_list` 打开 `/runs/{run_id}?node={node_addr}` Web 画布按钮；
   - 收到 `template_card_event` 点击帧时，在协议规定超时内回写响应包更新卡片按钮为不可点状态，并在跨会话 `UpdateDecisionCardResolved` 时调用企微更新模板卡片接口同步把 `replace_name` 置为 `已由 [<operator>] 处理`。

---

## 4. 必测 TDD Red → Green 用例清单（`internal/im/providers/wecom/provider_test.go`）

1. **`TestWeComProviderWSHandshakeButtonEventAndQuoteReply`**：
   - 启动本地模拟企微智能机器人 WebSocket Server：
     1. 校验 `aibotid + secret` 握手帧与周期 `ping` 保活；
     2. 发送 `DecisionCard` 后模拟客户端推送 `template_card_event`（携带 `event_key = "sf:..."` 与点击者 `from.userid`）及带 `quote` 引用结构的打回理由消息，断言 `onEvent` 精确还原不可变三元组与 `ReplyToMsgID`；
     3. 模拟服务端下发 `Replaced` 顶号帧，断言 `Provider.Run` 立即退出并返回 `errors.Is(err, ErrSessionReplaced)`（零内部盲目重连）。
