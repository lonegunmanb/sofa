# 分片 076b：REST 查询剪枝缓存、WebSocket 话题过滤防踢断与静态资源缓存压缩

## 1. 目标与边界

本分片承接 `076a`，在 HTTP / WebSocket 服务层（`internal/server` 与 `internal/webui`）彻底根除打开 `/runs/:runId` 时的**全历史 `O(R × N)` 扫描风暴**、**节点详情 16 MB `.jsonl` 重复全量解析**、**全服流式 Token 洪泛踢断连接**与**静态资源零缓存**：

1. **`GET /api/v1/decisions` 活跃状态剪枝、轻量角标计数与去重负载（`internal/server/handlers.go`）**：
   - 当未传 `run_id` 且 `status=PENDING`（即 `App.vue` 顶栏角标请求）时，过滤 `ListRuns` 结果，**仅向处于活跃/可挂起状态（`RUNNING`、`WAITING_HUMAN`、`PAUSING`、`PAUSED`）的 Run** 发起查询（直接跳过全部历史 `SUCCEEDED`、`FAILED`、`DELETED` 的 Run），透传 `ListDecisionsReq{Status: statusFilter}` 并使用受限并发（上限 `8`）聚合结果；
   - 新增可选查询参数 `?count_only=true`（直接返回 `{ "count": <n> }`）与 `?exclude_widgets=true`（在返回卡片列表时清空单卡最高 `256 KiB` 的 `widget_html` 字段）：使 `App.vue` 顶栏刷新待办数字角标时既把数百次串行 Actor RPC 降至 **`0`～个位数次**，又彻底避免无谓传输和解析数 MB 的内联概念图 HTML 字符串。
2. **`GET /api/v1/runs/{run_id}/nodes/{node_id}` 自包含决策卡 + `SessionRuntime` 摘要缓存 + 日志尾部截断（`handlers.go` & `session_runtime.go`）**：
   - `handleGetNode` 将 `runState.TrapDecisions` 中 `NodeAddr == canonical` 的宿主 `trap` 决策卡一并合并入 `NodeDetailResponse.DecisionCards`（按 `ID` 去重），使 `worker` 与 `merge` 节点的单点详情查询 **100% 自包含全部关联决策卡**，前端抽屉/图内面板彻底告别全 Run 扫描的 `listDecisions` 调用；
   - `readSessionRuntime` 增加基于 `(runID, canonical, epoch)` 的有界内存缓存：当节点该轮已处于终态（或底层 `.jsonl` Blob 的 `Size` 未增长）时直接命中缓存返回 `sessionRuntimeDigest`，避免每次点开节点都从磁盘/S3 全量拉取最高 16 MB 的 `.jsonl` 逐行 `json.Unmarshal`；
   - `GET /api/v1/runs/{run_id}/nodes/{node_id}/logs` 新增可选查询参数 `?tail_lines=N`（`N > 0` 时仅返回按序拼接后的最后 `N` 行 NDJSON，并在发生截断时写入响应头 `X-Sofa-Logs-Truncated: true` 与 `X-Sofa-Logs-Total-Lines: <total>`，不传时保持全量流式输出 100% 向后兼容）；
   - 修复 `handleGetRun` 未对 `Nodes[].AfterSteps` 调用 `sanitizeSummaryAfterSteps` 的脱敏遗漏，并消除 `renderCtyValue` 中多余的 `json.Marshal` -> `json.Unmarshal` 往返（直接返回 `json.RawMessage(encoded)`）。
3. **`WSHub` 话题按需订阅（`?topics=`）与流式 Delta 弹性背压防断连（`internal/server/ws_hub.go`）**：
   - `/api/v1/ws` 新增可选查询参数 `?topics=sofa.run.events`（逗号分隔多话题，不传则默认订阅全部话题保持向后兼容）：使顶栏 `App.vue` 可仅订阅低频 `sofa.run.events`，彻底屏蔽全服所有活跃容器每秒数百帧的 `sofa-events` LLM token delta；
   - 将默认单客户端缓冲 `defaultWSClientBuffer` 从 `64` 提升至 `512`；当缓冲瞬时满载时，若待投递事件属于**可丢弃的流式增量帧**（`Topic == "sofa-events"` 且 `Type` 以 `"_delta"` 结尾或等于 `"tool_shell_output"`），仅丢弃该瞬时增量帧而**不调用 `c.cancel()` 踢断整条 WebSocket 连接**（对于 `sofa.run.events` 状态帧及非 delta 关键日志帧仍保持严格背压保护）。
4. **内嵌前端静态产物强缓存与 Gzip 压缩（`internal/webui/handler.go`）**：
   - 优先匹配静态资源路径再回退 SPA `index.html`（消除每次请求 `/assets/*` 都先读一遍内存 `index.html` 的冗余开销）；
   - 对 `/assets/*`（Vite 内容哈希文件名）返回 `Cache-Control: public, max-age=31536000, immutable`；对 SPA 入口 `index.html` 返回 `Cache-Control: no-cache` + 基于内容 SHA-256 的强 `ETag`（支持 `If-None-Match` -> `304 Not Modified`）；
   - 对文本类静态资源（`.js`、`.css`、`.html`、`.svg`、`.json`）在请求头 `Accept-Encoding` 含 `gzip` 时启用透明 Gzip 压缩输出（或构建预缓存压缩字节）。

**前置依赖**：`076a`（若 `060d` 已先合入，`handleGetNodeLogs` 的 `?tail_lines=` 在 `060d` 跨 Epoch 拼接流之上生效）。

---

## 2. 涉及包与文件清单（严格限定 5 个核心实现文件 + 单测）

- `internal/server/handlers.go`（扩展 `Backend.ListDecisions` 签名接收 `*run.ListDecisionsReq`、剪枝 `handleListDecisions`、补齐 `handleGetNode` `TrapDecisions` 与 `handleGetRun` 脱敏）
- `internal/server/session_runtime.go`（`sessionRuntimeDigest` 缓存与日志尾部行窗口辅助函数）
- `internal/server/ws_hub.go`（`?topics=` 过滤与流式 delta 免踢断背压）
- `internal/webui/handler.go`（静态资源 `Cache-Control`、`ETag`/`304` 与 `gzip`）
- `internal/server/server_test.go` & `internal/webui/handler_test.go`（补充单测）

---

## 3. 保姆级实现细则与防坑约束

1. **`Backend.ListDecisions` 签名平滑升级**：
   - 将 `Backend` 接口中的 `ListDecisions(ctx context.Context, runID string)` 升级为 `ListDecisions(ctx context.Context, runID string, req *run.ListDecisionsReq)`（传 `nil` 等价于查询全部状态），同步更新 `daprBackend` 与测试桩。
2. **`sessionRuntimeDigest` 缓存边界与防内存泄漏**：
   - 在 `Server` 上维护有界缓存（如最多保留 `512` 条 `(runID, canonical, epoch)` 记录，超出时淘汰最旧项）；
   - 通过 `BlobStore.Head`（或首次 `Get` 返回的 `Meta.Size` / `Meta.SHA256`）比对对象指纹：只要 `(Size, SHA256)` 与缓存项一致，直接返回缓存的 `sessionRuntimeDigest` 副本，实现 `O(1)` 内存命中。
3. **`?topics=` 过滤安全校验**：
   - 解析 `r.URL.Query().Get("topics")`：按 `,` 切分并 `TrimSpace`，过滤空串；当集合非空时，`wsClient` 仅接收 `topics[ev.Topic] == true` 的广播帧。
4. **静态资源 Gzip 与 `ETag` 细节**：
   - 嵌入式 `distFS` 文件集合在进程生命周期内恒定不变，可在 `webui.NewHandler()` 初始化时一次性预计算 `index.html` 的 `ETag`（如 `"\"sha256-..."\"`）与常用静态文件的 gzip 字节或流式压缩，设置 `Vary: Accept-Encoding`，并在 `304 Not Modified` 时不写响应体。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`internal/server/server_test.go`**：
   - **全局 `PENDING` 决策查询跳过历史终态 Run 与 `?count_only=true` / `?exclude_widgets=true`**：构造 5 个 `SUCCEEDED` Run、3 个 `FAILED` Run 与 1 个 `WAITING_HUMAN` Run（含 `widget_html`），请求 `GET /api/v1/decisions?status=PENDING&count_only=true`，断言 `Backend.ListDecisions` 仅对那 1 个 `WAITING_HUMAN` Run 调用且响应精确返回 `{"count": 1}`（零 `widget_html` 载荷传输）；
   - **`handleGetNode` 合并 `merge` 宿主 `TrapDecisions` + `SessionRuntime` 缓存命中**：验证 `GET /api/v1/runs/{id}/nodes/merge.main` 直接在 `decision_cards` 中返回挂起的 `trap_human` 卡片；连续两次请求同一节点的 `GET .../nodes/worker.a`（日志未变），断言底层日志 Blob 仅被读取 **1 次**；
   - **`?tail_lines=` 截断与响应头**：写入 100 行 `.jsonl` 日志，请求 `GET .../logs?tail_lines=20`，断言精确返回最后 20 行合法 NDJSON 且带 `X-Sofa-Logs-Truncated: true` 与 `X-Sofa-Logs-Total-Lines: 100`；
   - **WebSocket `?topics=sofa.run.events` 过滤与突发流式 Delta 不踢断**：连接 `/api/v1/ws?topics=sofa.run.events`，先后发布 1000 条 `sofa-events`（`assistant_message_delta`）与 1 条 `sofa.run.events`，断言客户端零断连、未收到任何 `sofa-events`，且准确收到最后那条 `sofa.run.events`。
2. **`internal/webui/handler_test.go`**：
   - 请求 `/assets/index-xxx.js`（带 `Accept-Encoding: gzip`），断言返回 `Cache-Control: public, max-age=31536000, immutable` 与 `Content-Encoding: gzip` 且解压内容完整；
   - 请求 `/` 获取 `ETag` 后带 `If-None-Match` 再次请求 `/`，断言返回 `304 Not Modified`。
