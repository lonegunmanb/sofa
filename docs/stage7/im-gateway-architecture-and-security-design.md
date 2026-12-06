# `[SUSPENDED]` sofa 多平台 IM 零信任交互网关架构与安全设计规范

> [!WARNING]
> **文档状态：`SUSPENDED`（已挂起冻结 — 2026-12-06）**
> 本设计及配套分片 `082`–`093` 当前已明确挂起，**严禁实现，且严禁在任何其他模块（含 MCP / SEP-3415）中引用、复用或依赖本规范中的任何类型、Actor 或流程设计**。

> **历史记录**：已完成 6 轮 `/grill-me` 底层架构与安全基线草拟（2026-12-01）；具体 IM 卡片消息交互 UI 排版与文案未定稿。
> **覆盖平台**：飞书 / Lark、Slack、Telegram、钉钉、Discord、企业微信、Microsoft Teams（全员支持免公网端口外连长连接）
> **适用范围**：`internal/im/`、`internal/actor/imregistry/`、`internal/actor/imlease/`、`internal/actor/config/`、`internal/server/`、`internal/cli/` 与 `web/src/views/SettingsView.vue`

---

## 1. 设计目标与 `/grill-me` 核心决策总表

本规范为 `sofa` 引入覆盖 **7 大主流即时通讯平台**的远程交互能力，使研发人员无需暴露任何内网控制面端口，即可在手机或桌面聊天软件中安全接收工作流运行看板、一键完成版本绑定人工审批（`DecisionCard` / `trap "human"` / `trap "github_pr"`）、向运行中节点发送日记插话（`HumanInterjection`）、克隆重跑历史任务（`fork`），并为全局自然语言管家预留统一入口。

| 决策维度 | 最终敲定方案 | 核心架构与安全理由 |
| :--- | :--- | :--- |
| **1. 进程形态与高可用单活模型** | 内置进 `sofa server`，采用 **`IMLeaseActor`（纯状态短租约）+ `IMConnectionManager`（进程级连接池）** 解耦架构 | 单二进制开箱即用；不违背 [Dapr Actor 短回合模型](https://docs.dapr.io/zh-hans/developing-applications/building-blocks/actors/actors-features-concepts/)，避免在 Actor 内跑野协程，同时保证多副本 `sofa server` 下每个机器人账号全局严格单活，彻底消除 Telegram `409 Conflict` 与企微互踢风暴。 |
| **2. 交互能力边界与管家对接** | **确定性控制面遥控器（卡片按钮 + 斜杠指令 + 节点插话 + 历史 Run `fork`）+ 统一自然语言管家转发口** | 高频控制与审批走零 LLM 介入的强类型 Actor RPC，从根源免疫控制面提示词注入；自由对话消息经门卫验明身份后转发给与 Web UI 共用的后端自然语言管家接口，IM 层不重复耦合管家内部逻辑。 |
| **3. 跨 7 平台审批降级与产物预览** | **高频动作一键点按钮 + 填理由统一“引用回复原卡片” + 复杂多选/内联 HTML 概念图及待审产物统一跳 `?node=` Web 画布深链** | 抹平 Telegram 内联键盘与企微无复杂内嵌表单的差异，避免维护 7 套弹窗状态机；待审代码、报告及 `080` `widget_html` 概念图绝不上传第三方聊天云端，统一跳回受控 Web UI 沙盒预览。 |
| **4. 配置作用域与凭据存储** | 完全对齐 **`Global -> Namespace` 两级继承覆盖**，机器人密钥复用 **`ConfigActor` Write-Only Secrets** | 个人使用只需配一次 `Global` 即全局生效；多团队可按 `Namespace` 分流专属项目群与审批权限；AppSecret / BotToken 加密落盘且 API 永不回显明文。 |
| **5. 大并发 DAG 防刷屏策略** | **1 张防抖原位刷新的 Run 主看板卡（4 秒合并窗口）+ 仅 `WAITING_HUMAN` / `FAILED` / 终态弹强提醒**（含 `alerts_only` 免打扰档） | 百节点并行拓扑下既能实时看进度，又不震爆手机、不触发 Telegram/Slack/飞书消息编辑限流；支持对高频定时 `Namespace` 切换为“仅卡点与报错推送”。 |
| **6. 个人与群聊零信任绑定模型** | **控制台反向签发 5 分钟单次绑定令（陌生人/陌生群 100% 静默）+ 群聊“认人不认群”** | 规避 [OpenClaw Issue #4995](https://github.com/openclaw/openclaw/issues/4995) 自动回复陌生人导致的存活探测与社工钓鱼；群绑定仅开启播报，群内点审批按钮或 `@bot` 发指令仍强制核验点击者本人的个人绑定身份与 `Namespace` 权限。 |

---

## 2. 六条零信任安全硬红线（防踩坑基线）

借鉴 [OpenClaw 安全访问控制架构](https://docs.openclaw.ai/gateway/security-access-control)、[Langfuse Slack OAuth 未鉴权绑定漏洞（GHSA-pvq7-vvfj-p98x）](https://github.com/langfuse/langfuse/security/advisories/GHSA-pvq7-vvfj-p98x)、[Trend Micro Agent 提示词注入审计报告](https://www.trendmicro.com/en/research/26/c/cisos-in-a-pinch-a-security-analysis-openclaw.html) 以及 [Teleport Slack 准入插件最小权限实践](https://goteleport.com/docs/identity-governance/access-requests/plugins/slack/)，`sofa` IM 子系统在代码层强制执行以下 6 条不可绕过的不变量：

1. **反向发起绑定与陌生流量绝对静默（Initiator Inversion）**：
   - 严禁采用“陌生人发私信自动回配对码”模式。仅已通过 `SOFA_API_TOKEN` 认证的管理员可在 Web UI 或 `sofa im bind` CLI 签发 **5 分钟有效、单次原子核销**的高熵随机口令（个人绑定令 `/bind sf_bind_<24位随机Base32>`，群聊绑定令 `/bind-group sf_grp_<24位随机Base32>`）。
   - 门卫收到未绑定私聊或未绑定群聊的任何消息时，若首条指令不匹配待核销口令，**直接静默丢弃并记录本地速率限制计数**，绝不向对方发送“未授权”或“请绑定”提示。
2. **不可变三元组身份锁定（杜绝昵称改名抢注与跨租户串门）**：
   - 严禁使用 `@username`、显示昵称或手机号作为鉴权依据（参考 [Slack 斜杠指令安全规范](https://docs.slack.dev/interactivity/implementing-slash-commands)）。
   - 所有个人身份统一归一化为不可变主键 **`(platform, tenant_id, immutable_user_id)`**，群聊统一归一化为 **`(platform, tenant_id, immutable_chat_id)`**；显示名仅作后台列表可读备注（`display_hint`）。
3. **群聊“认人不认群”与强制 `@bot` 门禁**：
   - 群聊完成 `/bind-group` 仅代表允许 `sofa` 将对应范围的 Run 看板与卡点卡片投递至该群。
   - 群内任意成员点击卡片上的“批准 / 打回 / 选择分支”按钮，或在群内 `@bot` 发送控制指令及自然语言管家请求时，门卫必须校验**点击者本人的 `(platform, tenant_id, immutable_user_id)`** 是否存在有效个人绑定记录且具备目标 Run 所属 `Namespace` 的 `operator` 角色；未单独绑定的群友点击按钮仅返回拒绝提示，原卡片保持待审状态不变。
   - 群聊中不带显式 `@bot` 提及的日常对话（除直接引用回复机器人发出的待审 `DecisionCard` 且发送人为已绑定 `operator` 外）一律在门卫入口直接丢弃，绝不送入控制面或自然语言管家。
4. **控制流与不可信文本流物理隔离**：
   - 审批按钮点击、`/pause`、`/resume`、`/rerun`、`/fork` 等指令由网关验权后直接映射为 `RunActor` / `NodeActor` / `Server` 的强类型 Go 方法调用，全程不经过任何大模型解析。
   - 针对正在运行节点的回复插话（`HumanInterjection`）固定绑定至目标 `(run_id, node_addr)`，写入节点日记时显式标记来源操作员备注名与不可信用户输入围栏，绝不拼接为系统级 Prompt。
   - 转发至共享自然语言管家的请求必须携带门卫签出的受限 `CallerIdentity{BindingID, Principal, AllowedNamespaces, Role}`，管家内部工具集继承相同的能力天花板。
5. **IM 通道能力天花板（Capability Ceiling）与全链路脱敏**：
   - **永久禁止项**：IM 通道（含斜杠指令与自然语言管家）**物理禁止**读取、创建、旋转或删除任何 `ConfigActor` 中的 `Secret` 及 `sensitive = true` 输入变量；**物理禁止**修改集群安全配置（如开启 `--allow-host-sandbox`、签发新的绑定令或管理 Worker 注册令牌）。
   - **外发文本强制脱敏**：所有推送至 IM 的节点失败摘要、门禁报错、管家回复与运行输出片段，在出站前统一经过 `sofa` Stage 6（分片 `068` `internal/redact.Redactor`）最长匹配敏感凭据脱敏器处理（同步涵盖 Git Basic Base64、SSH PEM 私钥及 `075` 敏感输入变量值），防止密钥明文落入第三方 IM 云端历史记录。
6. **出站长连接优先与入站兜底强验签**：
   - 7 大平台默认全员运行于免公网端口的出站模式（WebSocket / Stream / SignalR / Long Polling）。
   - 仅当企业生产环境的 Microsoft Teams 旧版机器人需启用可选 HTTPS 回调路由（`POST /api/v1/im/webhooks/msteams/{channel_id}`，独立挂载于 `SOFA_API_TOKEN` 鉴权组之外）时，服务端强制按 [Microsoft Teams 无 SDK 鉴权规范](https://learn.microsoft.com/en-us/microsoftteams/platform/agents-in-teams/connect-agent-without-sdk) 校验 `Authorization: Bearer` OpenID JWKS 签名、`iss`、`aud`（匹配当前渠道 `app_id`）、过期时间及 `serviceUrl` 一致性，校验失败一律返回 `401 Unauthorized`。

---

## 3. 多副本高可用单活连接与通知协调架构

为兼容单机嵌入式 SQLite 与多副本 `sofa server` 高可用部署（参考 [Dapr Placement 一致性哈希机制](https://docs.dapr.io/concepts/dapr-services/placement/)），将“分布式排他租约状态”与“长连接收发/通知防抖协程”彻底拆分为两层：

### 3.1 第一层：`IMLeaseActor`（纯状态短回合租约裁判）

- **Actor 类型与寻址**：`ActorType = "IMLeaseActor"`，`ActorID = "{channel_id}"`（每个启用的机器人渠道对应唯一租约实例；全局通知协调器使用保留 ID `"__im_coordinator__"`）。
- **严格遵循短回合契约**：`IMLeaseActor` 内部**不启动任何后台协程、不持有网络连接**，仅利用 Dapr Actor 单线程轮转语义与状态存储原子保存实现毫秒级租约裁决。
- **持久化状态结构（`internal/actor/imlease/types.go`）**：

```go
type LeaseState struct {
    ChannelID      string    `json:"channel_id"`
    HolderServerID string    `json:"holder_server_id"`
    ConfigHash     string    `json:"config_hash"`
    LeaseEpoch     uint64    `json:"lease_epoch"`
    ExpiresAt      time.Time `json:"expires_at"`
    UpdatedAt      time.Time `json:"updated_at"`
}
```

- **核心方法**：
  - `AcquireOrRenew(ctx, req{ServerID, ConfigHash, TTL}) -> resp{Granted, HolderServerID, LeaseEpoch, ExpiresAt}`：无租约或已过期时递增 `LeaseEpoch` 授予新持有者（默认 `TTL = 15s`）；同一 `ServerID` 原位续期并更新 `ConfigHash`；被其他未过期副本持有则返回 `Granted = false`。
  - `Release(ctx, req{ServerID, LeaseEpoch})`：优雅停机或渠道禁用时主动释放，使其他存活副本在下一轮对账立即接管，无需干等 15 秒。

### 3.2 第二层：`IMConnectionManager` 与跨副本 `IMNotificationCoordinator`

1. **`IMConnectionManager`（每 `5s` 对账续租）**：
   - 从 `IMRegistryActor` 读取已启用渠道列表及结合 `ConfigActor` Secret `UpdatedAt` 计算出的无明文摘要 `ConfigHash`；
   - 获得租约时才从 `ConfigActor` 内部接口解密读取凭据明文启动 `Provider.Run`；`ConfigHash` 变化时先关旧连再按新凭据重连；
   - 续租失败或返回 `Granted = false` 时立即 `cancel()` 并在 `2s` 内强制关闭底层连接；遭遇 Telegram `409 Conflict` 或企微 `Replaced` 时按 `2s -> 4s -> 8s`（`±20%` 抖动）指数退避。
2. **`IMNotificationCoordinator`（解决多副本 PubSub 竞争消费与防重复发卡）**：
   - 在多副本 `sofa server` 共享同一 Dapr `app-id` 的部署拓扑下，Dapr PubSub 默认将单条 `sofa.run.events` 投递给任意 1 台副本。为保证**零漏推且零重复发卡**：
     - 任意副本收到 `sofa.run.events`（或节点失败日志摘要）时，将待推送脏信号记录到 `IMRegistryActor`（轻量化待处理队列/Run 脏标记）；
     - 唯一持有 `IMLeaseActor("__im_coordinator__")` 租约的主协调器执行 4 秒防抖主看板刷新与即时告警/审批卡出站投递（单机模式下本机直通零额外跨网开销；多副本下即使接收 PubSub 的副本不是协调器主节点，也不会漏掉任何一次状态变更或 `DecisionCard`）。

---

## 4. 七大平台统一适配层与 Go SDK 选型矩阵

借鉴 MIT 协议开源项目 [`chenhg5/cc-connect`](https://github.com/chenhg5/cc-connect) 与 [`chenhg5/bot-connect`](https://pkg.go.dev/github.com/chenhg5/bot-connect) 的平台边界处理经验，直接选用各平台最轻量的官方/准官方 Go SDK 封装统一的 `internal/im/Provider` 接口。

### 4.1 平台协议、SDK 与不可变身份字段对照表

| 平台标识 (`platform`) | 推荐 Go 依赖包 | 免公网出站传输模式 | `tenant_id` 取值来源 | `immutable_user_id` 取值来源 | 卡片与原位编辑原语 |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **`feishu`**（飞书 / Lark） | `github.com/larksuite/oapi-sdk-go/v3`（含 `ws` 子包） | 官方 WebSocket 长连接 | 事件头 `tenant_key` | 发送者 `sender_id.open_id`（`ou_xxx`） | 飞书交互卡片 JSON（`card.action.trigger` 长连接回调 + `im.Message.Patch` 原位锁卡） |
| **`slack`** | `github.com/slack-go/slack` + `socketmode` | 官方 Socket Mode（`xapp-` + `xoxb-`） | `team_id`（企业网格拼 `enterprise_id:team_id`） | `user.id`（`U` 开头成员 ID） | Block Kit（`EventTypeInteractive` 按钮回调 + `UpdateMessage` 原位替换） |
| **`telegram`** | `github.com/go-telegram/bot`（零第三方依赖） | HTTPS Long Polling（`getUpdates`） | 固定常量 `"telegram"` | 数字 `from.id` 转十进制字符串 | MarkdownV2 + `InlineKeyboardMarkup`（`<= 32B` `sf:...` 短句柄防超 64B 上限 + `EditMessageText`） |
| **`dingtalk`**（钉钉） | `github.com/open-dingtalk/dingtalk-stream-sdk-go` | 官方 Stream 模式（WebSocket） | 企业 `chatbotCorpId` / `corpId` | 发送者 `senderStaffId`（兜底 `senderId`） | 钉钉互动卡片（Stream `card` 回调路由 + 互动卡片更新接口） |
| **`discord`** | `github.com/bwmarrin/discordgo` | Gateway WebSocket | 服务器 `guild_id`（私聊填 `"dm"`） | Snowflake 数字 `author.id` | Embeds + `MessageComponent` Buttons（`InteractionCreate` + `InteractionRespondEdit`） |
| **`wecom`**（企业微信） | `github.com/wenerme/go-wecom` | 智能机器人 WebSocket 长连接 | 企业 `aibotid` / `corpid` | 企微成员 `userid` | 模板卡片按钮交互 + 引用消息回复（`quote` 结构解析原卡关联 ID） |
| **`msteams`**（Teams） | `github.com/philippseith/signalr` + 标准库 OIDC 验签 | Teams Socket Mode（SignalR over WSS，按 `amer`/`emea`/`apac` 建连并在过期前 60s 无缝换连）+ 可选 HTTPS 回调 | `channelData.tenant.id`（Entra Tenant GUID） | `from.aadObjectId`（Entra Object GUID，严禁只存会话级 `from.id`） | Adaptive Cards `Action.Execute`（`invoke` 信封同步应答 + `PUT /v3/conversations/{cid}/activities/{aid}` 更新卡片） |

---

## 5. 四类 `DecisionCard` 跨 7 平台统一交互闭环（对齐 Stage 5 `053` 与 Stage 6 `080`）

所有待审卡片发出时均在 `IMRegistryActor` 记录消息引用与短动作句柄 `sf:<16位Base32>:<optIdx>` 到 `{RunID, NodeAddr, CardID, Kind, FingerprintSHA, Options}` 的双向映射：

| `DecisionCard.Kind` | IM 卡片展示元素 | 操作员在 IM 内的完成方式 | 后端安全校验与原位锁卡行为 |
| :--- | :--- | :--- | :--- |
| **`trap_human`**（`051`/`053` `trap "human"` 版本绑定审批） | 节点地址、`epoch`、简短 `commit_sha`、绑定产物数量摘要、动态 `trap_options` 按钮组（标注必填反馈项），以及 **「打开 DAG 画布审阅产物」** 深链（`/runs/{run_id}?node={node_addr}`） | ① `require_feedback == false` 的选项（如批准）：点击按钮秒过；<br>② `require_feedback == true` 的选项（如打回重改）：点击按钮会提示“请引用回复本卡片输入原因”，或直接**引用回复该卡片**发送 `<选项名/ID>: <修改意见>`（若仅有一个 `require_feedback` 打回项，直接引用回复文本即自动匹配该打回项）。 | 核验点击者该 `Namespace` `operator` 权限 → 核对记录中的 `FingerprintSHA` 与节点当前 `(CommitSHA, ArtifactIDs)` 一致（过期则拒绝并刷新卡片为 `已失效`）→ 调 `NodeActor.SubmitDecision` → 调 `UpdateDecisionCardResolved` 原位锁卡展示处理人与时间。 |
| **`trap_pr_closed`**（`052`/`053` PR 未合并关闭干预） | 被关闭的 PR 编号/URL 摘要、**「打回当前 Worker 继续修改」** 与 **「放弃并终止本次 Run」** 两个动作按钮及画布深链 | 点击对应动作按钮（或引用回复附带修改指导文本）。 | 验权通过后调用 `NodeActor.SubmitDecision` 恢复返工或终止 Run，并原位锁死卡片。 |
| **`request_decision`**（含 `080` 内联 `widget_html` 与多题多选扩展） | ① **单题单选且无 `widget_html`**：展示 `question`、`context`、各选项按钮（标 `★ 推荐`）及画布深链；<br>② **含 `widget_html`、多题（`len(questions) > 1`）或多选（`multi_select == true`）**：醒目标注 `📊 含交互概念图 / 多项结构化表单`，隐藏易误触的残缺按钮，突出展示 **「打开 Web 画布查看概念图并提交决策」** 深链按钮 | ① 简单单选：直接点按钮秒交，或引用回复卡片补充自定义回答；<br>② 复杂多选/概念图卡片：点击深链在受控 Web UI 沙盒（`DecisionCardItem.vue`）审阅并提交（Web 端提交后 IM 卡片同步收到事件原位更新为 `已在 Web 端完成决策`）。 | 验权提交 `NodeActor.SubmitDecision`，无论是 IM 端还是 Web UI 端完成回答，均通过事件联动调用 `UpdateDecisionCardResolved` 原位锁卡防重复点击。 |
| **`pause_for_human`**（暂停等待人工指示） | 暂停原因 `pause_reason`、节点上下文及画布深链，底部提示“直接引用回复本卡片以继续执行” | 操作员直接**引用回复该卡片消息**输入指示文本。 | 通过 `ReplyToMsgID` 查出绑定 `CardID`，验权后提交 `answer_text` 恢复节点并原位更新卡片为 `已回复`。 |
