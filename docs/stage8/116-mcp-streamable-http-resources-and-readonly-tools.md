# 分片 116：`/mcp` Streamable HTTP 宿主、MCP Resources 与只读观测 Tools

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [mcp-and-sep3415-events-design.md](./mcp-and-sep3415-events-design.md) §2.1–§2.2、§3.1–§3.2。

## 1. 目标与边界

引入官方 Go SDK `github.com/modelcontextprotocol/go-sdk/mcp`，新建独立包 `internal/mcpserver`（严禁修改客户端包 `internal/mcp`），在 `sofa server` 挂载 `/mcp` Streamable HTTP 端点并实现 4 项 Resources 与 7 个只读观测 Tools：

1. **`/mcp` 路由保留、鉴权、`principal` 绑定与全方法 `Origin` 校验**：
   - 在 `internal/server/server.go` 的 `isReservedPublicPrefix` 追加 `"/mcp"`，将 `/mcp`（支持 `GET` / `POST` / `DELETE`）挂载至 `mcpserver.Handler`；
   - 鉴权链：先经 `mcpOriginMiddleware`（对 `GET` / `POST` / `DELETE` 全部方法：若存在非空 `Origin` 头则调用 `validateSameOriginHeader` 拒绝 `Origin: null` 与跨站源返回 `403`；无 `Origin` 头放行），再经 `bearerAuthMiddleware`（有令牌时向 `r.Context()` 注入 `principal = "token:" + sha256Hex[:16]`，`--dev` 免密回环注入 `principal = "dev-loopback"`）；
   - 在 `Server.StopPublic`（Stage 1 停机）中调用 `mcpHandler.Close()` 主动关闭所有活跃流式会话；从 MCP `initialize` 请求提取 `SanitizeClientName(clientInfo.name)` 绑定至会话上下文。
2. **4 项只读 MCP Resources / Templates**：
   - `sofa://runs/{run_id}/topology`（`application/json`，上限 `256 KiB`）：导出节点状态、`depends_on`、`parent_dynamic_addr`、分支/SHA 与阻塞摘要；
   - `sofa://runs/{run_id}/nodes/{node_addr}/timeline`（固定 `text/markdown`，上限 `256 KiB`）：调用 `session.FormatInterleavedTimeline` 导出有效轮次穿插记录；
   - `sofa://runs/{run_id}/artifacts/{artifact_id}`：先读内存 `PublishedArtifact.SizeBytes`（为 `0` 时调 `BlobStore.Stat`）——若 `> 16 MiB` 或路径/MIME 为 HTML（`.html` / `text/html`），**不下载或返回 HTML 源码**，仅返回 JSON 元信息与预览深链 `/runs/{run_id}?node={node_addr}`；`<= 16 MiB` 时读取验证 SHA-256 后经 `zip.NewReader` 解压：`type == "directory"` 返回前 `200` 项文件清单（路径 + 字节数），单文件 UTF-8 文本经 `io.LimitReader(entry, 65537)` 截取前 `64 KiB`（超限追加 `"\n...[TRUNCATED at 65536 bytes]"`）并按该 Run 敏感变量集做局部 `redactText`；
   - `sofa://workers/capacity`（`application/json`）：输出与 `GET /api/v1/workers` 同源的白名单算力水位、GPU 健康、Drain 预留与六维阻塞漏斗。
3. **7 个只读观测 Tools（复用写侧脱敏与 `SensitiveMark`）**：
   - `sofa_list_runs(namespace?, status?, limit?)`（`limit` 默认 `50`、上限 `200`）；
   - `sofa_get_run(run_id)`（硬锁 `reveal_sensitive = false`，敏感 `outputs` 显示 `"<sensitive>"`）；
   - `sofa_get_node(run_id, node_addr, include_hcl?)`（合并节点状态、`113` 脱敏配置投影及可选 `diverge` 可编辑 HCL）；
   - `sofa_query_node_logs(run_id, node_addr, epoch?, event_kind?, tail_lines?)`（环形尾窗流式读取，`tail_lines` 默认 `100`、硬上限 `200`，单行 `<= 4 KiB`）；
   - `sofa_list_decisions(namespace?, run_id?)`（按 `P0 > P1 > P2` 爆炸半径排序）；
   - `sofa_get_decision_brief(run_id, card_id, node_addr?)`（`O(1)` 返回题目、选项提示、`DecisionContextSnapshot` 与精确深链 `/decisions/{card_id}?run={run_id}&node={node_addr}`，不返回 `widget_html`）；
   - `sofa_list_vars(scope?, namespace?, run_id?)`（`sensitive = true` 恒 `value: null`）。

**前置依赖**：`115b`。

---

## 2. 涉及包与文件清单（6 个生产文件 + `go.mod`/`go.sum` + 1 个测试文件）

| 层级 | 文件路径 | 操作类型 | 核心职责 |
| :--- | :--- | :--- | :--- |
| 依赖声明 | `go.mod`、`go.sum` | Modify | 引入 `github.com/modelcontextprotocol/go-sdk` |
| MCP 服务端核心 | `internal/mcpserver/server.go`、`internal/mcpserver/resources.go`、`internal/mcpserver/tools_read.go` | Create | `mcp.Server` 与 `StreamableHTTPHandler` 封装、会话身份管理、`Close()`、4 项 Resources 与 7 个只读 Tools |
| Server 只读投影导出与接线 | `internal/server/handlers.go`、`internal/server/server.go`、`internal/server/auth.go` | Modify | 导出供 `mcpserver` 复用的只读投影方法、`isReservedPublicPrefix` 加入 `"/mcp"`、`mcpOriginMiddleware` 与 `StopPublic` 关流 |
| 单元测试 | `internal/mcpserver/mcpserver_read_test.go` | Create | 覆盖鉴权、全方法 `Origin` 校验、SPA 防穿透、`.zip` 产物大小/目录/HTML/截断门禁与 7 个只读 Tools |

---

## 3. 强制实现不变量（NON-NEGOTIABLE）

1. **禁止向 `ConfigActor` 拉取全量明文 Secret**：严格依赖已有的写侧 `068` 脱敏（注意存量占位符常量为全小写 `redact.Placeholder = "[redacted]"`）、`golden.SensitiveMark`（`"<sensitive>"`）以及单 Run 敏感变量局部清洗。
2. **`.zip` 产物防 OOM 与防二进制误读**：必须先判 `SizeBytes <= 16 MiB` 再调 `BlobStore.Get` 并经 `zip.NewReader` 打开内部文件条目，禁止对未解压的 `.zip` 字节流直接做文本判定，也禁止无大小上限调用 `io.ReadAll`。
3. **全方法 `Origin` 保护**：`GET /mcp`、`POST /mcp`、`DELETE /mcp` 均须通过 `mcpOriginMiddleware`（不能直接套用仅检查 `/api/v1/ws` 的旧 `requiresOriginCheck`）。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`TestMCPServer_AuthAllMethodOriginAndSPAIsolation`**：验证 ① 非 `--dev` 无令牌返回 `401`；② `GET /mcp` 与 `POST /mcp` 携带 `Origin: https://evil.example` 或 `Origin: null` 均返回 `403`，无 `Origin` 头正常握手；③ 启用 `UIHandler` 时请求未知 `/mcp/unknown` 返回 JSON `404` 而非前端 HTML。
2. **`TestMCPResources_ZipArtifactDirectoryHTMLAndSizeGuard`**：构造真实 `.zip` 产物写入 `BlobStore`，验证：① `SizeBytes = 20 MiB` 时零下载 `BlobStore` 直接返回元信息与 `/runs/{id}?node={addr}`；② `type == "directory"` 返回内部 `tree/` 文件清单；③ `.html` 单文件 ZIP 不返回 `<script>` 源码；④ `70 KiB` `.txt` 单文件 ZIP 精确解压截断于 `65536` 字节并附 `"\n...[TRUNCATED at 65536 bytes]"`；⑤ `timeline` MIME 固定为 `text/markdown`。
3. **`TestMCPReadTools_LogTailCapSensitiveMaskAndDecisionDeeplink`**：验证 `sofa_query_node_logs(tail_lines: 5000)` 钳制返回最新 `200` 行且保留写侧小写 `"[redacted]"`；`sofa_get_run` 敏感输出掩码为 `"<sensitive>"`；`sofa_list_vars` 敏感变量 `value: null`；`sofa_get_decision_brief` 返回 `/decisions/{card_id}?run={run_id}&node={node_addr}` 且不含 `widget_html`。
