# 分片 080b：服务端拓扑爆炸半径定级、真 `O(1)` 单卡深链寻址与零外联票据沙盒端点

> **上位规范**：执行本分片前必须先通读 [decision-command-center-design.md](./decision-command-center-design.md) §2.2、§2.4、§2.5 与 §4。

## 1. 目标与边界

1. **修复 `POST /api/v1/decisions/{id}/respond` 多题载荷丢参断层**：
   - 在 `internal/server/handlers.go` 的 `handleRespondDecision` 请求体解码中补齐 `Answers map[string]node.DecisionAnswer` 并完整透传给 `s.cfg.Backend.SubmitDecision`；扩展 `ErrInvalidDecision` 到 `400 Bad Request` 的细化映射（覆盖未知题号、单选传多项、选项不在集合内、超出字节上限等校验错误）。
2. **新增真 `O(1)` 单条决策深链查询端点 `GET /api/v1/decisions/{id}`**：
   - 支持可选参数 `?run_id=`（兼容别名 `?run=`）与 `?node_addr=`（兼容别名 `?node=`）；
   - 当同时携带 `run_id` 与 `node_addr` 时：调用 `GetRunState(ctx, runID)`（先查 `TrapDecisions`），若未命中则**仅单点调用 `GetNodeState(ctx, runID, canonicalNodeAddr)`** 精确匹配 `card_id`——即使所属 Run 已处于 `SUCCEEDED` / `FAILED` 且拥有 80 个节点，也绝不触发全节点 `ListDecisions` 扇出；
   - 若仅传 `run_id` 则调 `GetRunState` + `ListDecisions(ctx, runID, nil)`；均未传时回退 `locateDecisionOwner`；命中后统一经 `enrichDecisionCard` 富化返回。
3. **新增概念图短效 HMAC 票据与零外联 CSP 内容端点**：
   - `POST /api/v1/runs/{run_id}/decisions/{card_id}/widget-ticket`（Bearer 鉴权，可选 `?node_addr=`）：校验卡片存在且含概念图（`card.HasWidget || card.WidgetHTML != ""`），复用 `s.MintPreviewTicket(runID, "decision-widget:"+cardID, s.cfg.PreviewTicketTTL)` 签发短效票据；
   - `GET /api/v1/runs/{run_id}/decisions/{card_id}/widget`（支持 Bearer 或 `?ticket=` 校验 `"decision-widget:"+cardID`）：从 `s.cfg.BlobStore` 按 `card.WidgetBlobKey` + `card.WidgetSHA256` 读取 HTML（无 `WidgetBlobKey` 时回退内存 `card.WidgetHTML`），强制设置响应头：
     - `Content-Security-Policy: ArtifactPreviewCSP`（`sandbox allow-scripts; default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data: blob:; font-src data:; connect-src 'none'; form-action 'none'; frame-ancestors 'self'`）
     - `Origin-Agent-Cluster: ?1`
     - `Referrer-Policy: no-referrer`
     - `X-Content-Type-Options: nosniff`
     - `Cache-Control: private, no-store`
     - `Content-Type: text/html; charset=utf-8`
4. **增强 `GET /api/v1/decisions` 拓扑爆炸半径计算（含 `ParentDynamicAddr`）与多维筛选排序**：
   - 利用 `RunState.Nodes`（`076a` 已导出 `DependsOn` 与 `ParentDynamicAddr`）一次性构建 Run 级正向依赖图（含 `child.CanonicalAddress -> child.ParentDynamicAddr` 动态分片汇聚边），为每张卡富化 `namespace`、`blocking_count`、`blocking_nodes`（最多 4 个样本）与客观 `priority`（`"P0" | "P1" | "P2"`），并确保 `trap_human` / `trap_pr_closed` 自动补齐 `category = "release-gate"`；
   - 支持 `?namespace=`、`?category=`、`?tag=`、`?priority=`、`?status=`、`?run_id=`、`?count_only=true`、`?exclude_widgets=true`，并按 `priority`（`P0 -> P1 -> P2`）、`blocking_count` 降序、`created_at` 升序、`card_id` 升序稳定排序。

**前置依赖**：`076a`, `076b`, `080a`。

---

## 2. 涉及包与文件清单（严格限定 3 个文件）

- `internal/server/server.go`
- `internal/server/handlers.go`
- `internal/server/server_test.go`

> **严禁越界修改**：本分片直接复用 `internal/server/auth.go` 现成的 `ArtifactPreviewCSP`、`MintPreviewTicket` 与 `VerifyPreviewTicket`（无需改动 `auth.go`），不触碰 Actor 或前端文件。

---

## 3. 保姆级实现细则与防坑约束

### 3.1 路由注册位置（`internal/server/server.go`）

1. 在免 Bearer 头（支持 `?ticket=` 或 Bearer 双通道鉴权）的公开受控路由区（紧邻 `/runs/{run_id}/artifacts/{artifact_id}/content`）：
   ```go
   api.Get("/runs/{run_id}/decisions/{card_id}/widget", s.handleDecisionWidgetContent)
   ```
2. 在 `authed`（强制 `bearerAuthMiddleware`）路由组内：
   ```go
   authed.Get("/decisions/{id}", s.handleGetDecision)
   authed.Post("/runs/{run_id}/decisions/{card_id}/widget-ticket", s.handleMintDecisionWidgetTicket)
   ```

### 3.2 含 `ParentDynamicAddr` 的爆炸半径算法（`enrichDecisionCardsForRun`）

1. **构建正向邻接表**：
   - 遍历 `runState.Nodes` 建立 `byAddr[n.CanonicalAddress] = n`；
   - 对每个节点 `n`：
     - 遍历 `dep ∈ n.DependsOn`：追加 `dependents[dep] = append(dependents[dep], n.CanonicalAddress)`；
     - 若 `n.ParentDynamicAddr != ""`：追加隐式汇聚边 `dependents[n.CanonicalAddress] = append(dependents[n.CanonicalAddress], n.ParentDynamicAddr)`！
2. **下游未完成节点 BFS 与 `P0/P1/P2` 判定**：
   - 从 `card.NodeAddr` 出发 BFS 遍历 `dependents`（跳过起点自身；若某节点是纯 `dynamic_worker` 父占位壳且同时存在展开子实例，避免虚增计数，仅统计尚未处于 `"SUCCEEDED"` 的实际下游节点）；
   - 记录 `blockingCount` 与前 `4` 个 `blockingNodes`；
   - 检查是否存在下游可达 `merge` 节点，且该 `merge` 的所有其他上游前置节点均已完成或仅剩当前链路未完成（`soleBlockerOfMerge`）；
   - 定级规则：
     - `P0`：`card.Kind == DecisionKindTrapHuman || card.Kind == DecisionKindTrapPRClosed || soleBlockerOfMerge || blockingCount >= 3`；
     - `P1`：非 `P0`，且 `blockingCount >= 1 || card.Category == DecisionCategorySecurity || card.Category == DecisionCategoryArchitecture`；
     - `P2`：其余情况。
3. **默认不内联大 HTML**：
   - 在 `handleListDecisions` 与 `handleGetDecision` 返回 JSON 前，只要 `card.WidgetBlobKey != ""`（或传了 `?exclude_widgets=true`），确保 `card.HasWidget = card.HasWidget || card.WidgetHTML != ""` 并清空 `card.WidgetHTML = ""`，让 JSON 响应永远保持极小体积。

### 3.3 票据作用域隔离防串用

- 概念图票据统一使用资源键 `"decision-widget:" + cardID` 调用 `s.MintPreviewTicket(runID, "decision-widget:"+cardID, s.cfg.PreviewTicketTTL)` 与 `s.VerifyPreviewTicket(ticket, runID, "decision-widget:"+cardID)`：
  - 这样既零改动复用 `previewTicketSigner`，又从密码学签名上保证**制品预览票据（`artifact_id`）永远无法拿去访问决策概念图，反之亦然，且跨 `run_id` / 跨 `card_id` 100% 拒绝**！

---

## 4. 必测 TDD Red → Green 用例清单（`internal/server/server_test.go`）

1. **`POST /api/v1/decisions/{id}/respond` 多题 `answers` 透传与非法输入 `400` 校验**：
   - 提交含多选数组与备注的 `answers` JSON，断言 `Backend.SubmitDecision` 精确收到完整 `Answers` 映射并返回 `200 OK`；提交未知题号时返回 `400 Bad Request`。
2. **`GET /api/v1/decisions/{id}?run=...&node=...` 真 `O(1)` 寻址（含已归档 `SUCCEEDED` Run 与 `ANSWERED` 卡片）**：
   - 构造已完结 Run，请求 `/api/v1/decisions/card-1?run=run-done&node=worker.a`，断言仅调用 `GetRunState` 与 `GetNodeState("run-done", "worker.a")`（`Backend.ListDecisions` 调用次数严格为 **`0`**），且准确返回富化后的 `ANSWERED` 卡片。
3. **动态分片 `ParentDynamicAddr` 穿透定级 + 多维过滤排序**：
   - 构造 `dynamic_worker.slices["0"]`（`ParentDynamicAddr: "dynamic_worker.slices"`）与下游 `merge.main`（`DependsOn: ["dynamic_worker.slices"]`，其余分片均已 `SUCCEEDED`），断言该子分片挂起的决策卡被准确判定为 `blocking_count >= 1` 且 `priority == "P0"`（而非误判 `P2`）；
   - 验证 `?namespace=`、`?category=security`、`?tag=s3-zero-cred`、`?priority=P0` 过滤与稳定排序。
4. **概念图短效票据与 `ArtifactPreviewCSP` + `Origin-Agent-Cluster` 零外联头校验**：
   - 未带 Token/票据或拿普通 `artifact` 票据请求 `/api/v1/runs/{run}/decisions/{card}/widget` 返回 `401 Unauthorized`；
   - 调 `/widget-ticket` 换取票据后请求 `/widget?ticket=...`，断言返回 `200 OK`、完整 HTML 字节，且响应头精确包含 `Content-Security-Policy: <ArtifactPreviewCSP>`（含 `connect-src 'none'`）、`Origin-Agent-Cluster: ?1`、`Referrer-Policy: no-referrer` 与 `X-Content-Type-Options: nosniff`。
