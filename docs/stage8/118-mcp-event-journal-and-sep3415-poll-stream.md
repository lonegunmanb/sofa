# 分片 118：`MCPEventJournalActor("global")`、零侵入状态差值采集与标准 `SEP-3415` `poll` / `stream`

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [mcp-and-sep3415-events-design.md](./mcp-and-sep3415-events-design.md) §4.1–§4.3。

## 1. 目标与边界

在不修改现有 `RunActor`、`NodeActor`、`ProcessRegistryActor` 代码的前提下，落地 `SEP-3415`（`io.modelcontextprotocol/events`）全局有界事件账本、进程内无锁读镜像以及 100% 符合规范的单订阅 `events/list`、`events/poll` 与 `events/stream`：

1. **有界单 Key 幂等账本 `MCPEventJournalActor("global")` + 进程内只读镜像**：
   - 在 `internal/actor/mcpjournal` 实现 `< 5ms` 短回合 Actor，单状态键持久化 `{JournalEpoch, NextSeq, Entries, RecentDedup}`（窗口上限 `MaxJournalEntries = 2048`、`MaxJournalAge = 72h`，按 `EventID` 幂等去重，编码游标 `v1:<journal_epoch>:<seq>`）；
   - 在 `internal/mcpserver/event_ingestor.go` 同步维护最近 `2048` 条的内存只读环形镜像，使常规 `events/poll` 与 `30s` 心跳在内存 `< 0.1ms` 返回，仅在冷启动或跨实例游标超前时回源 Actor。
2. **零 Actor 侵入的 6+1 类控制面事件采集（`EventIngestor`）**：
   - **Run / Decision / Node 差值投影**：挂接 `ws_hub.go` 的 `sofa.run.events` 回调（已在 `112` 先行失效缓存），读取最新 `GetRunState` + `ListDecisions` 与内存维护的 `lastObservedRunState` 对比，精确产出：
     1. `sofa.run.state_changed`（仅当 `prev_status != status` 时发射，含 `plan_sha256` 与 `failed_node_addrs[]`）；
     2. `sofa.decision.requested`（新出现的 `PENDING` `card_id`，不含 `question` 原文、`widget_html` 或 `priority`）；
     3. `sofa.decision.resolved`（原 `PENDING` 卡片变为 `ANSWERED` 或 `INVALIDATED`）；
     4. `sofa.node.attention_needed`（节点进入 `FAILED`、`FALLBACK_TRIGGERED` 或 `CurrentEpoch` 递增返工）；
   - **看板回帖捕获**：在 `ws_hub.go` 的 `sofa-events` 入口 `O(1)` 识别 `WorkerDaemon` 已发布的 `kind == "board_message"`（跳过其余全部 `*_delta`/`tool_*` 流式帧），结合缓存中的 Run `Namespace` 产出 `5. sofa.node.board_replied`；
   - **容量告警采样**：`EventIngestor` 后台每 `15s` 调用一次 `WorkerLister` 快照差值检测（配同键 `5m` 冷却窗口防刷屏，队列阻塞固定 `process_id = "global"`），产出 `6. sofa.cluster.capacity_alert`；
   - **标准聚合事件**：在 `events/list` 同步暴露第 7 个描述符 `sofa.control.event`（过滤参数 `event_names?[]`, `namespace?`, `run_id?`, `target_states?[]`），底层直接匹配同一账本序列，供多事件监听客户端以单请求单游标合规订阅。
3. **100% 标准对齐的 `SEP-3415` Wire 协议（`events_rpc.go`）**：
   - 握手声明：在 `capabilities.extensions["io.modelcontextprotocol/events"]`（及 `go-sdk` `Experimental` 镜像）返回 `{"listChanged": false}`；
   - `events/list`：返回 `{resultType: "complete", events: [...]}`，每项带 `"delivery": ["poll", "push"]`（`119` 再追加 `"webhook"`），**不声明** `"x-mcp-header"`；Streamable HTTP 请求头携带 `Mcp-Name` 时校验 `Mcp-Name == params.name`（不一致回 HTTP `400` + `-32020 HeaderMismatch`）；
   - `events/poll`：单订阅入参 `{name, arguments?, cursor, maxAgeMs?, maxEvents?}`（`cursor == nil` 返回 `events: []` 与当前尾部 `cursor`）；响应 `{resultType: "complete", events, cursor, truncated, hasMore, nextPollMs}`（`events[]` 内单条 `EventOccurrence` **不带** `cursor` 字段；活跃期 `nextPollMs = 5000`，空闲期 `30000`）；
   - `events/stream`：单订阅入参 `{name, arguments?, cursor, maxAgeMs?, heartbeatMs?}`；建流首帧（及中途发生环形截断缺口时）发送 `notifications/events/active {cursor, truncated, heartbeatMs, _meta: {"io.modelcontextprotocol/subscriptionId": req.id}}`；实时推送 `notifications/events/event`（含条目级 `cursor` 与 `_meta`），静默期每 `heartbeatMs`（默认 `30000ms`，钳制 `[5000, 60000]`）发送 `notifications/events/heartbeat`；通过 HTTP 流断开或 `notifications/cancelled` 取消（**不注册**不存在的 `events/unstream`），并在 `Server.StopPublic` 主动写出最终 `StreamEventsResult` 关流。

**前置依赖**：`116`。

---

## 2. 涉及包与文件清单（6 个生产文件 + 2 个测试文件）

| 层级 | 文件路径 | 操作类型 | 核心职责 |
| :--- | :--- | :--- | :--- |
| 事件账本 Actor | `internal/actor/mcpjournal/types.go`、`internal/actor/mcpjournal/actor.go` | Create | `MCPEventJournalActor("global")` 有界环形持久化、幂等去重与截断查询 |
| 差值采集与 SEP-3415 RPC | `internal/mcpserver/event_ingestor.go`、`internal/mcpserver/events_rpc.go`、`internal/mcpserver/server.go` | Create / Modify | 状态差值采集、进程内读镜像、7 个事件描述符、`events/list`、`events/poll`、`events/stream` 与停机关流 |
| PubSub 旁路与 Actor 注册 | `internal/server/ws_hub.go`、`internal/cli/server_cmd.go` | Modify | 将 `sofa.run.events` 与 `sofa-events`(`board_message`) 旁路送入 `EventIngestor`；注册 `MCPEventJournalActor` |
| 单元测试 | `internal/actor/mcpjournal/actor_test.go`、`internal/mcpserver/sep3415_events_test.go` | Create | 覆盖环形淘汰、差值投影、单订阅 Schema、`Mcp-Name` `-32020`、`notifications/events/active`、心跳与 `StopPublic` 关流 |

---

## 3. 强制实现不变量（NON-NEGOTIABLE）

1. **禁止高频帧入账**：`ws_hub.go` 对 `sofa-events` 必须在反序列化完整载荷前仅挑出 `"board_message"`，其余 `*_delta` / `tool_*` 直接跳过，零 Actor 调用开销。
2. **严守 `SEP-3415` 电文字段**：`events/poll` 返回的 `events[]` 元素内严禁序列化 `cursor` 字段，仅 `notifications/events/event` 携带条目级 `cursor`；所有 `notifications/events/*` 必须携带 `params._meta["io.modelcontextprotocol/subscriptionId"]`；过期游标正常返回 `truncated: true` 而不报 JSON-RPC Error（语法损坏的游标返回 `-32602`）。
3. **Payload Minimality**：任何事件载荷中禁止包含 `question`、`context`、`widget_html`、留言正文或 `error_message` 字符串。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`TestMCPEventJournal_IdempotentDedupEvictionAndTruncatedCursor`**：验证重复 `EventID` 幂等返回同一 `Seq`；写入 `2055` 条后持 `v1:<epoch>:1` 查询返回 `Truncated == true`、`HasMore` 分页正确，且重启 Actor 后纪元与序号连续。
2. **`TestEventIngestor_StateDiffBoardReplyAndCapacityCooldown`**：模拟 `sofa.run.events` 推进 `RUNNING -> WAITING_HUMAN -> RUNNING -> SUCCEEDED`、触发 `board_message` 及连续两次 `WorkerLister` 离线快照，验证精确生成对应 6 类事件且容量告警在 5 分钟冷却期内不重复刷屏。
3. **`TestSEP3415_PollStreamUmbrellaEventAndStopPublicDrain`**：验证 ① `events/poll(cursor: null)` 返回 `events: []` 与尾部 `cursor`；② `Mcp-Name` 头与 `params.name` 不一致返回 `400` + `-32020`；③ 订阅 `sofa.control.event` 的 `events/stream` 首帧收到 `notifications/events/active`，随后收到带 `_meta.subscriptionId` 的实时事件与 `30s` 心跳，且调用 `StopPublic` 在 `< 100ms` 内干净结束 SSE 连接不卡死。
