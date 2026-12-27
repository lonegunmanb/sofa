# 分片 293b：`GET /api/v1/events`（JSON/SSE/Origin 防护）、双 WS 协议头、`nib/client` 事件 SDK 与服务端 CLI 接线

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§4.4）与前置分片 [293a-event-journal-store-backends.md](./293a-event-journal-store-backends.md)、[285c-nib-server-and-client-streaming-interact-api.md](./285c-nib-server-and-client-streaming-interact-api.md)、[291a-multi-principal-auth-and-endpoint-isolation.md](./291a-multi-principal-auth-and-endpoint-isolation.md)、[291b-workers-ws-and-task-events-isolation.md](./291b-workers-ws-and-task-events-isolation.md)。
> **所属阶段**：Stage 17 Track C（外部控制器可靠游标事件日志第 2 片：HTTP/SSE 查询流端点、停机生命周期解耦、双 WebSocket 子协议演进、`nib/client` SDK 与 `cmd/nib server` 配置接线）
> **前置依赖**：`285c`、`291a`、`291b`、`293a`。
> **工作量预算**：`C=3 (GET /events JSON+SSE+ACL+Origin/StopPublic 解耦 / 双 WS nib.v1+sofa.v1 协议头 / nib/client 事件 SDK 与 CLI 接线), B=2 (HTTP/SSE/WS 线协议 + nib/client 与 cmd/nib 入口), L=3 (实测存量非测试代码: nib/server/auth.go(207) + ws.go(250) + server.go(581) + nib/client/ws.go(140) + cmd/nib/server_cmd.go(318) = 1,496 LOC，叠加 291a/291b/292a 约 ~1,700 LOC 落入 L=3；另新建 event_journal_http.go 与 client/events.go), S=2 (SSE 延迟发头/Subscribe-Before-Snapshot/Last-Event-ID/每轮 gap/流中 error/StopPublic 与 Stop 停机分层 + 双 WS 兼容回落), G=0 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **实现 `GET /api/v1/events`（JSON 游标分页 + 延迟发头 SSE 实时流 + Namespace/Origin 强防护）与 `StopPublic`/`Stop` 停机分层（新建 `nib/server/event_journal_http.go` + 扩展 `nib/server/{server,auth}.go`）**：
     - **`nib/server/auth.go` 补齐 SSE Anti-CSRF Origin 防护**：在 `requiresOriginCheck(r)`（`L151-162`）的 `http.MethodGet` 分支增加 `|| r.URL.Path == "/api/v1/events"`，防止 `--dev` 回环模式下浏览器跨站 `EventSource` 劫持；
     - **`nib/server/server.go` 配置、路由与停机解耦**：
       - `Config` 新增 `EventJournal EventJournalStore`（为空时默认 `NewMemoryEventJournalStore(EventJournalConfig{Clock: cfg.Clock})`）、可选 `SSEKeepaliveInterval time.Duration`（`<= 0` 默认 `15s`）与 `SSEPollInterval time.Duration`（`<= 0` 默认 `500ms`，为多副本 `DaprEventJournalStore` SSE 提供有界轮询兜底）；
       - `Server` 持有独立 SSE 停流信号 `sseDone chan struct{}`（配 `sseCloseOnce sync.Once`），导出 **`func (s *Server) EventJournal() EventJournalStore`**（镜像 `Hub() *WSHub`），并在 `mountAuthedRoutes` 挂载 `authed.Get("/events", s.handleEvents)`；
       - **严格分离 `StopPublic` 与 `Stop` 生命周期**：
         - `StopPublic(ctx)`：仅关闭 `s.sseDone`（立即唤醒退出所有挂起的 SSE 流，使 `pubHTTP.Shutdown` 瞬间完成而不触发 5s 超时），**绝不调用 `EventJournal.Close()`**（保证公网停流期间在途内部 Actor/PubSub 回调仍可正常 `Append` 落盘）；
         - `Stop(ctx)`：先关闭 `s.sseDone`、关闭公网 HTTP 与内部 Dapr 监听及 `s.actorBus.Shutdown()`，**最后**（且置于 `if !notStarted` 之外）幂等调用 `s.cfg.EventJournal.Close()`，确保未调用 `Start()` 的单测调 `Stop(ctx)` 也零句柄泄漏（避免 Windows `t.TempDir()` 清理失败）；
     - **新建 `nib/server/event_journal_http.go` 实现 `handleEvents`**：
       - **鉴权与 Namespace/`AdminOnly` 纵深白名单隔离**：读取 `principal := principalFromContext(r.Context())`（`nil` 返 `401 UNAUTHORIZED`）；经 `parseRequestQuery(w, r)` 解析查询参数；若显式提供非空 `namespace` 且 `!principal.AllowsNamespace(ns)` 立即返 `403 FORBIDDEN_NAMESPACE`；构造 `EventJournalQuery.Allow` 谓词：
         1. `ev.AdminOnly == true` → 仅 `principal.IsAdmin() && principal.IsWildcard()`；
         2. `ev.Namespace != ""` → 仅 `principal.AllowsNamespace(ev.Namespace)`；
         3. 显式 3 项集群节点白名单 `ev.Type ∈ {"worker.drained", "worker.taints_cleared", "worker.liveness_changed"}`（镜像 `291b` 的 `WSHub.HandleWorkerLifecycle` 白名单，防止未来新增 `worker.*` 漏标 `AdminOnly` 时泄露）→ 放行所有已认证主体；
         4. 其余空 `Namespace` 事件 → Fail-Closed 仅 `principal.IsWildcard()`；
       - **参数与模式协商**：解析 `after_cursor`（非负 `uint64`）、`limit`（`0` 默认 `100`，`1..500`，负值或 `>500` 返 `400 INVALID_INPUT`）、`namespace`/`service`/`owner_kind`/`owner_id`/`run_id`/`task_id`（均 `TrimSpace`）、`types`（逗号分隔并去空白丢空项，同 `parseWSTopics`）、`follow`（`?follow=invalid` 返 `400 INVALID_INPUT`；显式 `?follow=false` 即使 `Accept` 含 `text/event-stream` 也保持 JSON；显式 `?follow=true` 或未指定 `follow` 且 `r.Header.Values("Accept")` 含 `text/event-stream` 则进入 SSE）；
       - **JSON 模式（`!wantsSSE`）**：单次调用 `EventJournal.ListAfter(ctx, query)`；失败返回 `502 EVENT_JOURNAL_ERROR`（`writeAPIError`），成功返回 `200 OK` + `client.EventPage`；
       - **SSE 模式（`wantsSSE`）**：
         - **`Last-Event-ID` 优先级**：仅当 `!q.Has("after_cursor") || strings.TrimSpace(q.Get("after_cursor")) == ""` 且 `rawID := strings.TrimSpace(r.Header.Get("Last-Event-ID")); rawID != ""` 时解析为 `uint64` 作为初始 `cursor`（非法返 `400 INVALID_INPUT`；显式 `?after_cursor=0` 优先于陈旧 `Last-Event-ID`）；
         - **停机守卫 + Subscribe-Before-Snapshot + 延迟发头**：
           1. 先检查 `select { case <-s.sseDone: writeAPIError(w, http.StatusServiceUnavailable, "SERVER_SHUTTING_DOWN", "server shutting down"); return; default: }`；
           2. 调用 `wakeup, unsub := s.cfg.EventJournal.Subscribe(); defer unsub()`；
           3. **在写出 `200 OK` 响应头之前**执行首轮 `ListAfter(ctx, query)`：若首轮失败，直接 `writeAPIError(w, http.StatusBadGateway, "EVENT_JOURNAL_ERROR", err.Error())` 返回（客户端收到标准 `*APIError`）；
           4. 首轮成功（即便 `len(page.Events) == 0`）后立即写出 `200 OK` + `Content-Type: text/event-stream` + `Cache-Control: no-cache` + `X-Accel-Buffering: no` 并经 `http.NewResponseController(w).Flush()` 刷头；
         - **推流循环（每轮 `gap` + 流中错误处理）**：
           - 每一轮均检查 `if page.Gap`：输出 `event: gap\ndata: <json(client.EventGap{EarliestCursor: page.EarliestCursor, RequestedAfterCursor: cursor})>\n\n`（使用**当前循环的 `cursor`**，绝非初始请求值）并 `Flush()`；
           - 逐条输出 `id: <ev.Cursor>\nevent: <ev.Type>\ndata: <json(ev)>\n\n` 并 `Flush()`；随后推进 `cursor = page.NextCursor`（即使 `len(page.Events) == 0`）；
           - 后续轮次 `ListAfter` 失败时：**严禁再调 `writeAPIError`**；若 `ctx.Err() != nil` 或 `s.sseDone` 已关闭直接干净退出，否则输出 `event: error\ndata: {"code":"EVENT_JOURNAL_ERROR","message":...}\n\n` + `Flush()` 后退出；
           - 若 `len(page.Events) == limit` 立即进入下一轮排空积压，否则阻塞等待 `ctx.Done()` / `s.sseDone` / `wakeup` / `pollTicker` / `keepaliveTicker`（输出 `: keepalive\n\n` + `Flush()`）。
  2. **实现 `nib.v1`/`sofa.v1` 双 WebSocket 子协议兼容演进（`nib/server/{auth,ws}.go`、`nib/client/ws.go`）**：
     - **`nib/server/auth.go`**：新增常量 `NibWebSocketSubprotocol = "nib.v1"`、`NibWebSocketBearerPrefix = "nib.bearer."`（保留 `WebSocketSubprotocol = "sofa.v1"`、`WebSocketBearerPrefix = "sofa.bearer."`）；升级 `extractWebSocketAuth(r)`（首行守卫 `if r == nil { return "", "", false }`）返回 `(token, negotiatedSubprotocol string, hasToken bool)`：同时识别 `nib.v1` 与 `sofa.v1`（两者均提议时优先 `"nib.v1"`，仅提议 `"sofa.v1"` 时返回 `"sofa.v1"`），并兼容 `Authorization: Bearer`、`nib.bearer.<b64>` 与 `sofa.bearer.<b64>`；
     - **`nib/server/ws.go`**：`websocketSubprotocols` 在 `negotiatedSubprotocol != ""` 时将其放入 `AcceptOptions.Subprotocols` 回显；
     - **`nib/client/ws.go`**：保留 `WebSocketSubprotocol = "sofa.v1"` / `WebSocketBearerPrefix = "sofa.bearer."`，导出 `NibWebSocketSubprotocol = "nib.v1"` / `NibWebSocketBearerPrefix = "nib.bearer."` 与 `(*EventStream).Subprotocol() string`；`WatchEvents` 提议 `["nib.v1", "sofa.v1"]`（带 Token 时附 `nib.bearer.<b64>` 与 `Authorization: Bearer`），对新版服务端协商 `"nib.v1"`，对旧版服务端及 `nib/client/wait_test.go` mock 无缝回落 `"sofa.v1"`。
  3. **实现 `nib/client/events.go` SDK、`cmd/nib/server_cmd.go` 启动接线与完整分层单测**：
     - 新建 `nib/client/events.go` 冻结查询编码、SSE 解析与方法签名：
       - `EventFilter` → `url.Values` 编码规则：`AfterCursor > 0` 写 `after_cursor`、`Limit != 0` 写 `limit`（允许透传负/超限值测试服务端 `400` 校验）、非空去空白的 `namespace`/`service`/`owner_kind`/`owner_id`/`run_id`/`task_id`、去空白非空逗号拼接 `types`；`StreamEvents` 额外附加 `follow=true`；
       - `func (c *Client) ListEvents(ctx context.Context, filter EventFilter) (*EventPage, error)`；
       - `func (c *Client) StreamEvents(ctx context.Context, filter EventFilter, onEvent func(JournalEvent) error, onGap func(EventGap) error) error`（复用 `285c` 的 `Timeout: 0` `streamingHTTPClient`，携带 `Accept: text/event-stream`，非 `200` 经 `decodeAPIError` 返回 `*APIError`；以 `4 MiB` `bufio.Scanner` 按标准 SSE 解析：去除 `:` 后可选单个前导空格、多行 `data:` 以 `\n` 拼接、忽略 `:` 注释行、在空行**及 EOF 尾缓冲**派发完整帧；`event: gap` 安全调用非 nil `onGap`、`event: error` 解码并返回 `*APIError`、其余事件解码 `JournalEvent` 安全调用非 nil `onEvent`；JSON 解码错、`scanner.Err()` 或回调返回非 nil 错时立即关闭连接并返回错误）；
     - 在 `cmd/nib/server_cmd.go` 新增标志并在 `ensureStateDir`/`BlobStore`/`daprhost` 初始化前严格校验：
       - `--event-journal-backend`（默认 `"file"`，仅接受 `"file"` 或 `"dapr"`，未知值拒绝启动）、`--event-journal-max-events`（默认 `50000`，`<= 0` 拒绝）、`--event-journal-max-age`（默认 `168h`，`<= 0` 拒绝）；
       - 在 `newServerBundle` 按模式注入 `FileEventJournalStore`（`<state-dir>/nib-events.jsonl`）或 `DaprEventJournalStore`（`DaprStateClientAdapter{ClientProvider: provider}`）；若 `server.New` 失败立即 `_ = eventJournal.Close()`，并在 `runManagedServer`/`runExternalServer` 中 `newServerBundle` 之后的失败路径（`startServerBlobGC`/`StartInternal`）调用 `stopServer(srv, nil, ...)` 防止 Windows 句柄泄漏；
     - 新增三份分层测试：
       - `nib/server/event_journal_http_test.go`：覆盖 JSON 分页与 `ListAfter` 报错 `502`、跨 NS/`AdminOnly`/集群 3 事件白名单隔离、显式 `namespace` 越权 `403`、跨站 `Origin` 拦截 `GET /api/v1/events`、`?follow=invalid` (`400`) 与 `?follow=false` 覆盖 `Accept`、SSE 首轮失败延迟发头返 `502`、中途失败发 `event: error`、`Last-Event-ID`（含显式 `?after_cursor=0` 优先于陈旧 `Last-Event-ID`）、**中途 `gap` 帧使用当前 `cursor`**、`StopPublic` 返 `503`/退出 SSE 但不关存储 vs `Stop` 最终关闭、双 WS 协议互通；
       - `nib/client/events_test.go`：覆盖 `EventFilter` 查询编码、`Client.ListEvents`、`Client.StreamEvents`（多行 `data:`/EOF 尾帧/`event: gap`/`event: error -> *APIError`/早停/超时 `0`）与 `WatchEvents` 双 WS 协议协商及 `Subprotocol()`；
       - `cmd/nib/server_cmd_events_test.go`（`package main`，严格遵守 `[NIB001]`）：覆盖 `--event-journal-{backend,max-events,max-age}` 非法值快速失败及 `newServerBundle` `"file"`/`"dapr"` 注入与优雅关闭零泄漏。
- **严禁触碰的禁区**：
  - 严禁在 `StopPublic()` 中提前关闭 `EventJournalStore`；
  - 严禁删除 `sofa.v1`/`sofa.bearer.` 兼容常量或破坏 `nib/client/wait_test.go` 与 `nib/server/auth_test.go`；
  - 严禁在本片修改 `TaskActor` 域/生成代码或 `ProcessRegistry` 入库逻辑（由紧邻分片 `293c` 完成）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/server/event_journal_http.go` | 实现 `GET /api/v1/events`（参数/模式协商、白名单 ACL、JSON 分页、延迟发头 Subscribe-Before-Snapshot/每轮 `gap`/流中 `error` SSE） |
| Modify | `nib/server/server.go` | `Config` 新增 `EventJournal`/`SSE*Interval`、导出 `EventJournal()`、挂载 `GET /events` 与 `StopPublic`（仅关 `sseDone`）/`Stop`（最终关存储）分层停机 |
| Modify | `nib/server/auth.go` | `requiresOriginCheck` 纳入 `GET /api/v1/events`；新增 `NibWebSocket*` 常量并升级 `extractWebSocketAuth`（含 `r == nil` 守卫）兼容 `nib.v1`/`sofa.v1` |
| Modify | `nib/server/ws.go` | `websocketSubprotocols` 回显协商后的 `nib.v1` 或 `sofa.v1` 子协议 |
| Modify | `nib/client/ws.go` | 导出 `NibWebSocket*` 与 `(*EventStream).Subprotocol()`；`WatchEvents` 提议 `["nib.v1", "sofa.v1"]` 与 `nib.bearer.` |
| Create | `nib/client/events.go` | 实现 `EventFilter` 查询编码、`Client.ListEvents` 与 `Timeout: 0` `Client.StreamEvents`（标准 SSE 解码、`onEvent`/`onGap`/`event: error` 与早停） |
| Modify | `cmd/nib/server_cmd.go` | 新增 `--event-journal-{backend,max-events,max-age}` 启动校验、按模式注入存储并补齐失败路径关闭防句柄泄漏 |
| Create | `nib/server/event_journal_http_test.go` | 覆盖 `GET /events` JSON/SSE（延迟发头、流中 `error`、中途 `gap`、`Last-Event-ID`）、Origin/ACL 防护、`StopPublic`/`Stop` 分层与双 WS 协议 |
| Create | `nib/client/events_test.go` | 覆盖 `EventFilter` 编码、`Client.ListEvents`、`Client.StreamEvents`（多行 `data:`/EOF/`gap`/`error`/早停）与 `WatchEvents` 双 WS 协议协商 |
| Create | `cmd/nib/server_cmd_events_test.go` | `package main` 覆盖 `--event-journal-*` 启动校验、`newServerBundle` 双后端注入与停机关闭零泄漏 |

---

## 3. 实施要点与验收门禁

1. **流式安全、防 CSRF 与停机分层铁律**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；`GET /api/v1/events` 必须纳入 `requiresOriginCheck`；SSE 必须先验 `sseDone`、先 `Subscribe()`、先完成首轮 `ListAfter()` 再发 `200 OK` 头，后续轮次出错走 `event: error` 绝不调 `writeAPIError`，且每轮检查 `page.Gap` 并传当前循环 `cursor`；`StopPublic()` 只关闭 `sseDone`、绝不关闭 `EventJournalStore`，`Stop()` 在内部监听与 `actorBus` 排空后再幂等关闭 `EventJournalStore`。
2. **验收命令**：
   - `go test -race ./nib/server/... ./nib/client/... ./cmd/nib/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
