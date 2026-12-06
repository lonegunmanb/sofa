# 阶段七（Stage 7）开发总纲：控制面 Actor 异步消息解耦架构（注：主线 A `082`–`093` IM 网关已挂起 SUSPENDED）

> [!WARNING]
> **主线 A（`082`–`093` 多平台 IM 零信任交互网关）状态：`SUSPENDED`（已挂起）**
> 用户尚未决定是否内置支持 IM，**`082`–`093` 全部切片与 [im-gateway-architecture-and-security-design.md](./im-gateway-architecture-and-security-design.md) 当前处于挂起冻结状态**。在未收到用户显式解冻指令前，**严禁开发 `082`–`093`，且任何新功能（如 MCP Server / SEP-3415）均严禁引用、复用或依赖 `082`–`093` 中的任何设计、类型或 Actor**。

> **面向开发与 QC Agent 的强制阅读说明**：
> 阶段七包含以下主线，全部拆解为每个仅涉及单一包层或单一组件（严格控制在 3～6 个核心文件）的保姆级微切片，确保自举开发 Agent（含中小上下文编码模型）在有限上下文内高成功率交付：
> 1. **主线 A — `[SUSPENDED]` 多平台 IM 零信任交互网关（`082`–`093`，共 12 个微切片 — 已挂起冻结，禁止执行或依赖）**：详见 [im-gateway-architecture-and-security-design.md](./im-gateway-architecture-and-security-design.md)（仅作归档备查）；
> 2. **主线 B — 控制面 Actor 异步消息解耦、短回合状态机与无锁读取投影（`106`–`112` 含 `108b`，共 8 个微切片，零前端/IM 门禁阻塞，可随时独立推进）**：必须完整阅读本总纲、[actor-async-messaging-and-lock-free-reads-design.md](./actor-async-messaging-and-lock-free-reads-design.md) 及对应编号分片蓝图。
>
> 在为任一活跃切片执行 `/speckit-specify`、`/speckit-plan`、`speckit-tasks` 或编写代码之前，严格按文档给定的包路径、接口签名、双模兼容开关与 Red → Green TDD 用例落地，**严禁自行发明替代架构或跨分片合并提前实现后续功能**。

---

## 1. `[SUSPENDED]` 主线 A 归档：`/grill-me` 与零信任安全冻结的 12 条核心设计契约（已挂起）

1. **单二进制内置 + `IMLeaseActor`（纯状态短租约）与 `IMConnectionManager`（进程级连接池）物理拆层**：
   - IM 网关直接内置于 `sofa server`，兼容单机 SQLite 与多副本分布式部署；
   - `IMLeaseActor("{channel_id}")` 严格遵守 Dapr Actor 短回合单线程契约，**内部零后台协程、零网络连接**，仅通过状态存储原子读写实现 `15s` TTL 排他租约抢占、续期、`LeaseEpoch` 递增与优雅停机 `Release`（不依赖 Alpha 且不支持 SQLite 的 Dapr Distributed Lock）；
   - `IMConnectionManager` 挂载于 `sofa server` 进程生命周期，每 `5s` 对账续租，仅在持有有效租约时解密拉取机器人凭据建连；发现 `ConfigHash` 变更（含引用的 `ConfigActor` Secret `UpdatedAt` 旋转）先关旧连再建新连；一旦失锁在 `2s` 内强制关闭底层连接，配合 `2s -> 4s -> 8s`（`±20%` 随机抖动）退避重试，彻底消除滚动升级期间 Telegram `409 Conflict` 与企微 `Replaced` 互踢风暴。
2. **七大主流平台免公网出站长连接全覆盖（含 Teams 可选强验签 Webhook 兜底）**：
   - 全员默认运行于无需暴露任何公网入站端口的出站模式：飞书/Lark（官方 WS）、Slack（Socket Mode）、Telegram（HTTPS Long Polling）、钉钉（官方 Stream）、Discord（Gateway WS）、企业微信（智能机器人 WS）、Microsoft Teams（SignalR Socket Mode 按 `amer`/`emea`/`apac` 建连并在过期前 `60s` 无缝换连）；
   - 仅当企业旧版 Teams 机器人需启用入站回调 `POST /api/v1/im/webhooks/msteams/{channel_id}` 时，强制在独立于 `SOFA_API_TOKEN` 的专属路由上执行 Bot Framework OpenID JWKS 签名、`iss`、`aud == app_id`、`exp`/`nbf` 与 `serviceUrl` 一致性校验，任何不匹配一律返回 `401 Unauthorized`。
3. **反向发起绑定与陌生流量 100% 静默（Initiator Inversion）**：
   - 严禁陌生人发私信自动回配对码（规避存活探测与社工钓鱼）；
   - 仅通过 `SOFA_API_TOKEN` 认证的管理员可在 Web UI 或 `sofa im bind` / `sofa im bind-group` 签发 **5 分钟有效、仅存 SHA-256 哈希、单次原子核销**的高熵口令（`/bind sf_bind_<24位Base32>`、`/bind-group sf_grp_<24位Base32>`）；
   - 门卫收到未绑定私聊或未绑定群聊的任何非有效核销口令消息时，**100% 静默丢弃并仅递增本地限流计数**，绝不回复“未授权”或“请绑定”。
4. **不可变三元组身份锁定（杜绝改名抢注与跨租户串门）**：
   - 严禁使用 `@username`、显示昵称、邮箱或手机号做鉴权；
   - 个人身份唯一主键固定为 **`(platform, tenant_id, immutable_user_id)`**（其中 Teams 强制使用 Entra `from.aadObjectId` 而绝不只信会话级 `from.id`），群聊表面固定为 **`(platform, tenant_id, immutable_chat_id)`**；显示名仅作 `display_hint` 后台可读备注。
5. **群聊“认人不认群”与强制 `@bot` 门禁**：
   - `/bind-group`（仅限已绑定的全局 `operator` 执行）仅开启向该群投递指定作用域（`Global` 或 `Namespace`）Run 看板与告警卡片的权限；
   - 群内任意成员点击卡片按钮或 `@bot` 发送指令/自然语言请求时，门卫必须逐次核验**点击者本人的 `(platform, tenant_id, immutable_user_id)`** 已完成个人绑定且具备目标 `Namespace` 所需角色（`operator` / `viewer`）；
   - 群聊中未显式 `@bot` 的日常对话（除已绑定 `operator` 直接引用回复机器人发出的待审 `DecisionCard` 外）一律在门卫入口直接丢弃。
6. **确定性控制流与不可信文本流物理隔离 + 自然语言管家统一转发口**：
   - 卡片按钮点击与 `/pause`、`/resume`、`/rerun`、`/fork`、`/diverge` 等斜杠指令验权后直接映射为 `RunActor` / `NodeActor` / `Server` 强类型 Go 调用，全程零 LLM 介入；
   - 运行中节点插话（`/interject` 或子线程回复）写入 `NodeActor` 日记时强制携带操作员备注名与不可信用户输入围栏，绝不拼接为系统 Prompt；
   - 非 `/` 开头且非引用回复待审卡的已授权对话封装为带能力边界 `CallerIdentity{BindingID, Principal, Role, AllowedNamespaces}` 的 `ButlerTurnRequest`，统一转发至与 Web UI 共用的 `ButlerService.HandleTurn` 接口。
7. **IM 通道能力天花板（Capability Ceiling）与 `068` 全链路出口脱敏**：
   - IM 通道（含斜杠指令与自然语言管家）**物理禁止**读取、创建、更新或删除任何 `ConfigActor` 中的 `Secret` 及 `sensitive = true` 输入变量（`/fork` 若尝试覆盖 `sensitive = true` 变量直接拦截并引导回 Web UI），**物理禁止**开启 `--allow-host-sandbox`、签发新绑定令或管理 Worker 注册令牌；
   - 所有发往 IM 的报错摘要、门禁输出与管家回复统一经过 Stage 6 分片 `068`（`internal/redact.Redactor`）最长匹配敏感凭据脱敏器清洗，严防密钥明文落入第三方聊天云端。
8. **完整对齐 Stage 5/6 四类 `DecisionCard` 与安全沙盒预览深链**：
   - 完整覆盖现行全部决策卡类型：
     1. `DecisionKindTrapHuman`（`051`/`053` `trap "human"`）：渲染动态多选项 `trap_options`，核对 `(CommitSHA, ArtifactIDs)` 指纹防过期误批；命中 `require_feedback == true` 的选项若无文本则轻提示“直接引用回复本卡片输入原因”；
     2. `DecisionKindTrapPRClosed`（`052`/`053` PR 未合并关闭干预）：提供「打回当前 Worker 继续修改」与「放弃并终止本次 Run」按钮；
     3. `DecisionKindRequestDecision`（含 `080a` 扩展）：单题单选且无内联 HTML 时直接渲染选项按钮（标 `★ 推荐`）并支持引用回复补充文本；当含 **`has_widget == true`（或 `widget_html != ""`）、多题（`len(questions) > 1`）或多选（`multi_select == true`）** 时，自动降级显示结构化提示徽标并引导点击 `/runs/{run_id}?node={node_addr}`（或 `/decisions/{card_id}?run={run_id}&node={node_addr}`）深链在 Web UI 沙盒完成交互；
     4. `DecisionKindPauseForHuman`：引导操作员直接引用回复原卡片恢复执行；
   - 待审代码与 HTML 产物绝不上传第三方聊天服务器，统一通过 `/runs/{run_id}?node={node_addr}` 跳回受控 Web UI 沙盒预览；每次决策完成后调用 `UpdateDecisionCardResolved` 原位锁卡防重按。
9. **跨 7 平台兼容的 `<= 32` 字节短动作句柄（规避 Telegram 64B `callback_data` 硬上限）**：
   - 发卡时在 `IMRegistryActor` 登记短句柄 `sf:<16位随机Base32>:<optIdx>`（恒 `<= 32` 字节，远低于 Telegram `callback_data` 64B 与 Discord `custom_id` 100B 限制），回调时由服务端反查还原完整 `{RunID, NodeAddr, CardID, ExpectedFingerprintSHA, OptionID}`。
10. **单活通知编排与 4 秒防抖原位刷新看板（`IMNotificationCoordinator`）**：
    - 解决多副本 `sofa server` 下 Dapr PubSub 竞争消费与重复推送矛盾：任意副本收到 `sofa.run.events` / 关键 `sofa-events` 后将脏状态同步至单活协调器（持有 `IMLeaseActor("__im_coordinator__")` 租约），确保每条通知全局只发 1 次且零漏推；
    - 支持 `Global -> Namespace` 两级 `notify_mode`（默认 `"dashboard"`，可选 `"alerts_only"`）：`dashboard` 模式下每个 Run 仅发 1 张 `RunSummaryCard`，普通节点状态流转按 **4s 防抖窗口（单会话每秒最多 1 次编辑）** 原位更新文本进度条；仅 `WAITING_HUMAN`、`FAILED`/Stall Watchdog（附脱敏后最后 8 行报错 + `?node=` 深链 + 单节点重跑按钮）与 Run 终态发强通知（支持子线程平台自动挂入主卡 `ThreadID`）。
11. **`Global -> Namespace` 配置继承与 `ConfigActor` Write-Only Secret 引用**：
    - `IMChannelConfig` 仅持久化非敏感元数据与指向 `ConfigActor` Write-Only Secret 的 `secret_refs` 键名，任何 `GET /api/v1/im/*` 接口永不回显凭据明文；`ConfigHash` 纳入所引用 `SecretMeta.UpdatedAt` 以无明文感知密钥轮换。
12. **CLI 与 Web UI 一体化运维体验**：
    - 提供 `sofa im` 全套子命令（`channel`、`bind`、`bind-group`、`bindings`、`groups`）与 `SettingsView.vue` 的 `IM Channels & Bindings` 可视化面板（7 平台实时连接状态灯、只写密钥录入、5 分钟倒计时绑定令弹窗、已绑人员/群聊一键吊销）。

---

## 2. `[SUSPENDED]` 阶段七主线 A 微切片索引（`082`–`093` — 全部挂起冻结，禁止执行或引用）

| 编号 | 设计文档 | 核心交付物（单切片严格控制在 3～6 个核心文件） | 前置依赖 |
| :--- | :--- | :--- | :--- |
| **082** | [082-im-domain-types-and-provider-contract.md](./082-im-domain-types-and-provider-contract.md) | `internal/im`：7 平台枚举、不可变三元组 `Principal`/`ChatSurface`、卡片视图模型、`<= 32B` 短动作句柄编码器与统一 `Provider` 接口 | Stage 6（`081b`） |
| **083** | [083-im-registry-actor-and-bind-tokens.md](./083-im-registry-actor-and-bind-tokens.md) | `internal/actor/imregistry`（及 `ConfigActor` 密钥版本摘要辅助）：渠道配置、5 分钟 SHA-256 单次绑定令原子核销、个人绑定表、群路由表与卡片句柄账本 | `082` |
| **084** | [084-im-zero-trust-gatekeeper-and-command-router.md](./084-im-zero-trust-gatekeeper-and-command-router.md) | `internal/im/gatekeeper`：陌生人静默丢弃、群聊 `@bot` 与“认人不认群”门卫、4 类 `DecisionCard` 按钮/引用回复闭环、斜杠指令集（含敏感 `/fork` 拦截）、`068` 脱敏与 `ButlerService` 转发口 | `068`, `075`, `080a`, `082`, `083` |
| **085** | [085-im-lease-actor-and-connection-manager.md](./085-im-lease-actor-and-connection-manager.md) | `IMLeaseActor`（15s 短回合排他租约与优雅释放）+ `IMConnectionManager`（5s 对账、`ConfigHash` 热更新、失锁 2s 断连、抖动退避与双 `daprd` 故障转移集成测试） | `082`, `083` |
| **086** | [086-im-notification-coordinator-and-debounce-dashboard.md](./086-im-notification-coordinator-and-debounce-dashboard.md) | `internal/im/coordinator`：跨副本单活通知协调、`dashboard`（4s 防抖原位更卡、单群 1 次/秒限速）与 `alerts_only` 分流、子线程挂载及 `068` 报错尾部脱敏推送 | `068`, `082`, `083`, `085` |
| **087** | [087-im-provider-telegram-and-discord.md](./087-im-provider-telegram-and-discord.md) | `internal/im/providers/{telegram,discord}`：`go-telegram/bot` Long Polling（MarkdownV2 + 64B 内联按钮 + `409` 识别）与 `discordgo` Gateway WS 适配器及本地回环测试 | `082` |
| **088** | [088-im-provider-slack-socketmode.md](./088-im-provider-slack-socketmode.md) | `internal/im/providers/slack`：`slack-go/socketmode` 免公网长连接、Block Kit 看板/审批卡渲染、`block_actions` 原位锁卡与 `thread_ts` 子线程回环测试 | `082` |
| **089** | [089-im-provider-feishu-and-dingtalk.md](./089-im-provider-feishu-and-dingtalk.md) | `internal/im/providers/{feishu,dingtalk}`：飞书/Lark 官方 WS（`card.action.trigger` + `Patch` 原位锁卡）与钉钉官方 Stream 互动卡片适配器及回环测试 | `082` |
| **090** | [090-im-provider-wecom-websocket.md](./090-im-provider-wecom-websocket.md) | `internal/im/providers/wecom`：`go-wecom` 企业微信智能机器人 WS 长连接、模板卡片按钮交互、`quote` 引用回复关联解析与 `Replaced` 退避测试 | `082` |
| **091** | [091-im-provider-msteams-signalr-and-oidc-webhook.md](./091-im-provider-msteams-signalr-and-oidc-webhook.md) | `internal/im/providers/msteams`：SignalR 多区域建连与过期前 60s 无缝换连、Bot Framework OIDC JWKS 强验签器、Entra `aadObjectId` 身份锁定与 Adaptive Cards 更新 | `082` |
| **092** | [092-server-im-rest-api-and-runtime-wiring.md](./092-server-im-rest-api-and-runtime-wiring.md) | `internal/server` 组装 7 平台网关生命周期、`/api/v1/im/*` 管理 REST 接口、独立于 `SOFA_API_TOKEN` 的 Teams OIDC Webhook 路由挂载及 `docs/architecture-contract.md` 同步 | `084`–`091` |
| **093** | [093-cli-im-commands-and-webui-settings-panel.md](./093-cli-im-commands-and-webui-settings-panel.md) | `sofa im` CLI 全家桶命令与 Vue 3 `SettingsView.vue` 的 `IM Channels & Bindings` 管理页（含 Vitest 单测与 `internal/webui/dist/` 重构建） | `092` |

---

## 3. 主线 B：控制面 Actor 异步消息解耦、短回合状态机与无锁读取投影（`106`–`112`，含 `108b`）

完整架构审计与设计规范见 **[actor-async-messaging-and-lock-free-reads-design.md](./actor-async-messaging-and-lock-free-reads-design.md)**。本主线无需任何人工 UI `/grill-me` 门禁，旨在彻底根除 Dapr Actor 外层 Turn-Based Lock 引发的跨 Actor 同步环路死锁、读路径饥饿（`sofa runs get` 卡顿）、裸 Goroutine 越界写状态与慢速 Git I/O 锁阻塞：

| 编号 | 设计文档 | 核心交付物（单切片严格控制在 3～6 个核心文件） | 前置依赖 |
| :--- | :--- | :--- | :--- |
| **106** | [106-actor-relay-envelope-and-bus.md](./106-actor-relay-envelope-and-bus.md) | `internal/protocol` + `internal/actor/relay`：`BoundaryRegistryToOwner`、`OutboxEnvelope`、毒丸回执分类器、`30s` 根 `ctx` 单飞合并 `WakeEnvelope` 与带 `NewTurnLockedInvoker` 的 `RelayBus` | 无 |
| **107** | [107-merge-actor-async-outbox-and-fast-enqueue.md](./107-merge-actor-async-outbox-and-fast-enqueue.md) | `internal/actor/merge`：队首接力 `PendingAcks` + `AckOutbox`（同 `MergeEpoch` 刷新 `LatestTargetSHA`）、全 4 个入口极速唤醒 `TryDispatch` 及禁用反向 `RegisterManagedBranch` | `106` |
| **108** | [108-node-actor-async-outbox-and-fast-intake.md](./108-node-actor-async-outbox-and-fast-intake.md) | `internal/actor/node`：修复 `upsertPendingEventAck` 吞 `TrapAnswer` 漏洞、队首接力 `PendingEventAcks` + `AckOutbox` 与全 4 个唤醒入口极速返回 `StatusQueuedSlot` | `106` |
| **108b** | [108b-node-branch-local-fencing-and-ledger-sync.md](./108b-node-branch-local-fencing-and-ledger-sync.md) | `internal/actor/node` + `internal/actor/run`：`NodeActor` 本地零 RPC 分支归属/保护源栅栏、`NodeEvent` 原子捎带 `RegisteredBranches` 合入账本与重排 `DeleteRun` 无死角回收 | `106`, `108` |
| **109** | [109-registry-actor-durable-dead-outbox-and-prober.md](./109-registry-actor-durable-dead-outbox-and-prober.md) | `internal/actor/registry`：持久化 `PendingDeadAcks` Outbox + `AckOutbox` 替代裸协程，及带单调 `ProbeNonce` 栅栏防重叠双扣的锁外健康探测 `ReportProbeResults` | `106` |
| **110** | [110-run-actor-pure-reducers-and-self-rework-fix.md](./110-run-actor-pure-reducers-and-self-rework-fix.md) | `internal/actor/run`：物理删除两处 `GetMergeState`；修复 `routeTrapReworkLocked` 与 `applyTrapPRClosedAnswerLocked` 自返工 `FallbackAdvancing`；纯归约收口、防 `WAITING_HUMAN` 隐身守卫、锁外 `publishRunProjectionEvent` 与双保险 `RecoverActiveRuns` | `106` |
| **111** | [111-run-actor-async-git-and-task-executor.md](./111-run-actor-async-git-and-task-executor.md) | `internal/actor/run`：零明文落盘 `PendingGitOp` + 锁外 `TaskDispatcher`（保持 `StatusPending` 防僵死、支持 `serialized_worker` `InitialBaseSHA`）、修复 `OnAfterStepResult` 持锁 RPC 与并发防倒退 `dispatches` | `107`, `108`, `110` |
| **112** | [112-server-relay-wiring-and-run-state-cache.md](./112-server-relay-wiring-and-run-state-cache.md) | `internal/server` + `internal/cli`：全链路装配 `RelayBus` 与 `TaskDispatcher`，21 方法代数 `gen` 防回填 `CachingBackend` + 未命中穿透重试、`StopPublic` 五段式优雅停机及真实 Dapr 集成测试 | `107`–`111` |

---

## 4. 体验与可观测性增强切片（`113`+）

| 编号 | 设计文档 | 核心交付物（单切片严格控制在核心文件边界内） | 前置依赖 |
| :--- | :--- | :--- | :--- |
| **113** | [113-node-worker-config-projection-and-webui-panel.md](./113-node-worker-config-projection-and-webui-panel.md) | `internal/actor/node` + `internal/server` + `web/src/components/{NodeConfigTab,NodeInlinePanel}.vue`：节点 Worker 完整配置结构化投影（含 `PENDING` 态 `.sofaplan` 静态解析与零密钥脱敏）、面板顶部精简芯片（`model`/`harness`/`sandbox`）、`Config` Tab 与按需懒加载 `Effective HCL` | 无 |
| **114** | [114-worker-host-ip-and-webui-display.md](./114-worker-host-ip-and-webui-display.md) | `internal/sysinfo` + `internal/cli` + `internal/server` + `web/src/views/WorkersView.vue`：Worker 主 IP 自动探测（路由出口 + 虚拟网卡过滤）、`--advertise-ip` / `SOFA_WORKER_ADVERTISE_IP` 覆盖、`sanitizedAttributes` 白名单放行、`sofa workers` `IP` 列与 Web UI 卡片头部 `hostname` / `ip` 展示及搜索 | 无 |
