# 分片 086：`IMNotificationCoordinator` 单活通知编排、4 秒防抖主看板与异常脱敏强提醒

> **⚠️ 强制前置门禁（STOP BEFORE `/speckit-specify` OR CODING）**：
> 本分片开始涉及 **IM 主看板卡、四类 `DecisionCard` 与报错告警卡的文案组装及消息交互 UI**。在启动本分片规格编写或编码前，**若用户尚未就具体 IM 卡片消息交互 UI 完成专项 `/grill-me` 定稿，Agent 必须立即停下并主动提醒用户先过一轮 IM 卡片交互 UI 的 `/grill-me`**，严禁未经确认直接按草稿默认排版固化实现！

## 1. 目标与边界

1. 新建 `internal/im/coordinator`，统一编排 Run 生命周期事件与节点卡点/报错向已绑定群聊（`IMGroupRoute`）及操作员私聊（可选个人订阅）的出站投递。
2. 彻底解决多副本 `sofa server` 下 **Dapr PubSub 竞争消费与单活推送的路由对齐问题**：
   - 任意收到 `sofa.run.events`（或 Web 端 `POST /api/v1/decisions/{id}/respond` 联动完成信号）的副本，将轻量级待通知事件写入 `IMRegistryActor` 有界出站信号队列（单机且本机即协调器主节点时可直接唤醒本地刷盘通道实现毫秒级直通）；
   - 全局仅持有 `IMLeaseActor("__im_coordinator__")` 租约的唯一协调器消费信号并执行外发，确保多副本下**既不因 PubSub 分流漏掉任何一张审批卡，也绝不把同一张卡片重复发 3 遍**。
3. 严格执行两档防刷屏策略（按 `GroupRoute.NotifyMode -> Channel.NotifyMode` 继承，默认 `"dashboard"`，可选 `"alerts_only"`）：
   - **`dashboard` 主看板模式**：Run 启动发送唯一 1 张 `RunSummaryCard`；中间普通节点迁移仅标记内存脏状态，由 **4 秒防抖定时器（且单会话强制 `<= 1 次/秒` 编辑限流令牌桶）** 合并调用 `UpdateRunSummaryCard` 原位刷新进度；
   - **强通知三事件（两档均生效，支持 Thread 的平台自动挂入主看板 `MessageRef.ThreadID`）**：
     1. `WAITING_HUMAN`：生成 `<= 32B` 短动作句柄登记 `IMCardRecord` 并发送 `DecisionCard`（若含 `080` `widget_html != ""`、多题或多选，自动置 `RequiresWebForm = true` 引导跳 `?node=` 画布）；当卡片在 Web UI 或 CLI 被回答时，联动原位锁死 IM 侧全部已发卡片！
     2. `FAILED` / Stall Watchdog：提取最后最多 8 行错误摘要，经 `068` `internal/redact.Redactor` 强制脱敏后发送 `FailureAlertCard`（附 `?node=` 深链与 `sf:rerun:<handleID>` 单节点重跑按钮）；
     3. Run 终态（`SUCCEEDED` / `FAILED`）：立即刷新主看板终态（`alerts_only` 档位下若 Run `FAILED` 发出汇总告警）。

**前置依赖**：`068`, `082`, `083`, `085`。

---

## 2. 涉及包与文件清单（严格限定 4 个文件）

- `internal/im/coordinator/types.go`（新增）
- `internal/im/coordinator/coordinator.go`（新增）
- `internal/im/coordinator/coordinator_test.go`（新增）
- `internal/actor/imregistry/{types.go,actor.go}`（仅补充有界 `EnqueueOutboundSignal` / `DrainOutboundSignals` 与 `IMRunDashboardRef` 读写方法）

---

## 3. 保姆级实现细则与防坑约束

### 3.1 协调器配置与核心接口（`internal/im/coordinator/types.go`）

```go
package coordinator

import "time"

const (
    CoordinatorLeaseID      = "__im_coordinator__"
    DefaultDebounceInterval = 4 * time.Second
    MinSurfaceEditInterval  = 1 * time.Second
    MaxFailureTailLines     = 8
    MaxFailureLineRunes     = 240
)

type Config struct {
    ServerID         string
    DebounceInterval time.Duration // Default 4s
    LeaseTTL         time.Duration // Default 15s
    PollInterval     time.Duration // Default 2s fallback drain + immediate local wake
    Clock            func() time.Time
}
```

### 3.2 关键防刷屏、防重复与跨端锁卡细则（`internal/im/coordinator/coordinator.go`）

1. **幂等去重键（Idempotency Guard）**：
   - 对强通知事件计算确定性幂等键：
     - 决策卡：`"dec:" + runID + ":" + nodeAddr + ":" + cardID`（若 `IMRegistryActor` 中已存在同 `cardID` 的 `IMCardRecord`，绝不二次发卡，防止协调器故障转移重启后重发）；
     - 节点报错卡：`"fail:" + runID + ":" + nodeAddr + ":e" + strconv.FormatUint(epoch, 10)`（同一轮 `epoch` 失败只报 1 次；重跑递增 `epoch` 后若再次失败可正常发出新轮次报错卡）。
2. **`080a` 结构化/概念图决策卡自动识别**：
   - 构造 `im.DecisionCardModel` 时，判定 `requiresWebForm := card.HasWidget || strings.TrimSpace(card.WidgetHTML) != "" || len(card.Questions) > 1 || (len(card.Questions) == 1 && card.Questions[0].MultiSelect)`；
   - 当 `requiresWebForm == true` 时：不生成残缺的单选按钮，将 `RequiresWebForm` 设为 `true`，`BodyMarkdown` 顶部追加 `"📊 本决策包含交互概念图或多项结构化问题，请点击下方按钮在受控 Web 画布中审阅并提交。"`，仅保留指向 `/runs/{run_id}?node={node_addr}` 的 URL 按钮。
3. **Web UI / CLI 回答后的跨端原位锁卡联动**：
   - 当收到节点从 `WAITING_HUMAN` 恢复（或 `DecisionCard` 变为 `ANSWERED` / `INVALIDATED`）事件，且对应 `IMCardRecord.Resolved == false` 时，协调器自动调用 `UpdateDecisionCardResolved` 将此前发往各 IM 群/私聊的待审卡片原位刷为 `已在控制台完成处理`（或 `已失效`），避免群友对着已在 Web 端批过的卡片二次空点。
4. **4 秒防抖与单群 1 次/秒令牌限速**：
   - 50 个节点在 1 秒内连续完成时，`dirtyRuns[runID]` 仅置位 1 次；4 秒窗口到期时拉取一次 `Run` 最新各状态节点计数，刷新 `RunSummaryCard`；
   - 若同一个项目群同时跑着 5 个活跃 Run，按 `surface.RouteKey()` 维护 `lastEditAt`，相邻两次 `UpdateRunSummaryCard` 间隔不足 `1s` 的延后至下一拍，避免触发 Telegram `429 Too Many Requests` 或 Slack 速率限制；
   - Run 进入终态（`SUCCEEDED` / `FAILED`）时跳过 4s 等待立即执行最终一次面板刷新并释放内存脏表项。
5. **报错尾部裁剪与强制 `068` 脱敏**：
   - 节点失败文本按换行切分去空行后最多取最后 `8` 行（每行超 `240` 字符截断加 `…`），**必须在拼入 `FailureAlertModel` 之前调用该 `Namespace`/`Run` 对应的 `redact.Redactor.Scrub`**，确保任何容器/Git/模型密钥明文零出站。

---

## 4. 必测 TDD Red → Green 用例清单（`internal/im/coordinator/coordinator_test.go`）

1. **`TestDashboardModeCoalesces50NodeTransitionsIntoSingleCardAndDebouncedEdits`**：
   - 模拟 1 个含 50 节点的 Run 在 2 秒内高频上报 100 次节点状态迁移，断言 `SendRunSummaryCard` 严格只调用 **`1`** 次，4 秒防抖窗口内 `UpdateRunSummaryCard` 合并为 **`1`** 次，终态到达时最终刷新为 `50/50 SUCCEEDED`。
2. **`TestAlertsOnlyModeSuppressesSummaryCardButDeliversDecisionAndRedactedFailure`**：
   - `notify_mode = "alerts_only"` 下普通节点流转与 `SUCCEEDED` 零消息；进入 `WAITING_HUMAN` 立即发 `DecisionCard`；节点 `FAILED` 且错误含 `sk-live-secret999` 时，发出的 `FailureAlertCard` 中仅含 `[redacted]` 且不超过 8 行。
3. **`TestMultiReplicaPubSubFanInDeliversOnceViaLeaderCoordinator`**：
   - 模拟事件随机落入非 Leader 副本 `coordB.IngestRunEvent`，断言由持有 `__im_coordinator__` 租约的 `coordA` 唯一发出卡片，`coordB` 出站调用数为 `0`，且故障切换 `coordB` 接管后已发过的同 `card_id` 不重复重发。
4. **`TestDecisionCardWithWidgetHTMLOrMultiSelectSetsRequiresWebFormAndSyncsWebResolution`**：
   - 含 `widget_html` 或 `multi_select: true` 的 `DecisionCard` 发卡时 `RequiresWebForm == true` 且仅带 `?node=` 链接按钮；模拟用户在 Web UI 提交回答触发状态更新后，IM 侧原卡片自动被调用 `UpdateDecisionCardResolved` 锁死。
