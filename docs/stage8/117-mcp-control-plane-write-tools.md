# 分片 117：MCP 全量控制面写操作 Tools（11 个）与跨作用域敏感变量硬围栏

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [mcp-and-sep3415-events-design.md](./mcp-and-sep3415-events-design.md) §2.2–§2.4、§3.2。

## 1. 目标与边界

在 `internal/mcpserver` 注册与 CLI/REST 1:1 对齐的 **11 个控制面写操作 Tools**，全部复用 `internal/server` 共享编排入口，自动注入握手阶段的 `CallerSource{Kind: "mcp", ClientName}`，并在 JSON-RPC 协议层精确返回 `-32024 Forbidden`（跨级敏感变量写保护）与 `-32025 ResourceExhausted`（可选派生保险丝超限）：

1. **生命周期与单次票据提包 Tools（5 个）**：
   - `sofa_mint_plan_upload(namespace?)`：调用 `Server.CheckMCPRunQuota(ctx, 1)`，通过后签发含预分配 `run_id` 的 5 分钟 HMAC 票据，返回 `{upload_url, run_id, expires_at}`；
   - `sofa_fork_run(run_id, vars?)`：锁定继承原 Run `namespace`、`persist_scope = ""`、`new_custom = nil`；先查 `forkVarSensitivity`（覆盖 Plan Schema、`global` 与 `namespace`），若 `vars` 含任何 `sensitive = true` 键立即返回顶层 JSON-RPC `-32024`；通过 `CheckMCPRunQuota(ctx, parent.MCPLineageDepth+1)` 后派生新 Run（记录 `CreatedBy = mcp`, `MCPLineageDepth = parent + 1`）；
   - `sofa_pause_run(run_id, mode)`（`"planned"` | `"immediate"`）、`sofa_resume_run(run_id)`、`sofa_delete_run(run_id)`。
2. **节点重跑、完整 `diverge` 与看板留言 Tools（3 个）**：
   - `sofa_rerun_node(run_id, node_addr)`；
   - `sofa_diverge_node(run_id, node_addr, override_mode?, hcl_override?, base_mode?)`：`override_mode` 支持 `"merge"`（默认）| `"replace"`；`base_mode` 严格对齐存量合法常量 **`"base"`（默认）| `"work_head"`**；校验 `CheckMCPRunQuota(ctx, parent.MCPLineageDepth+1)` 并记录 `CreatedBy = mcp`, `MCPLineageDepth = parent + 1`；
   - `sofa_post_board_message(run_id, node_addr, message, wait_for_confirmation?)`：注入 `CallerSource` 调用 `EnqueueInterjection`（若目标节点处于挂有待决卡的 `WAITING_HUMAN` 态，按 `115a` 规则返回错误引导改调 `sofa_respond_decision`）。
3. **4 类决策卡统一答复与跨作用域非敏感 `Vars` 维护 Tools（3 个）**：
   - `sofa_respond_decision(run_id, card_id, node_addr?, selected_option?, answer_text?, answers?)`：复用 `115b` 的 `Server.RespondDecision` 自动路由 `RunActor.SubmitTrapDecision`（`merge` `trap_human` & `trap_pr_closed`）或 `NodeActor.SubmitDecision`（`request_decision` & `pause_for_human` & worker `trap_human`），无需多余 SHA 参数（`card_id` 已唯一绑定当轮产出，失效卡片返回冲突错误）；
   - `sofa_upsert_vars(scope, namespace?, entries)` 与 `sofa_delete_var(scope, namespace?, name)`：仅限 `global` 或 `namespace` 作用域；执行前**同时拉取 `global` 与目标 `namespace` 两级 `ListVars` 元数据**——若入参存在 `sensitive: true`，或目标变量名在任一作用域已标记为 `sensitive = true`，立即拒绝并返回顶层 JSON-RPC `-32024 Forbidden`。

**前置依赖**：`115b`, `116`。

---

## 2. 涉及包与文件清单（5 个生产文件 + 1 个测试文件）

| 层级 | 文件路径 | 操作类型 | 核心职责 |
| :--- | :--- | :--- | :--- |
| Server 共享 `fork`/`diverge` 入口 | `internal/server/vars_handlers.go`、`internal/server/diverge_handlers.go` | Modify | 提取导出方法 `Server.ForkRun` 与 `Server.DivergeNode`（接收 `CallerSource` 与 `nextLineageDepth`；HTTP 入口传零值重置深度为 `0`） |
| MCP 协议错误与写工具 | `internal/mcpserver/errors.go`、`internal/mcpserver/tools_write.go` | Create | JSON-RPC 顶层错误拦截映射（`-32024` / `-32025`）与全部 11 个控制面写 Tools |
| MCP 宿主挂载 | `internal/mcpserver/server.go` | Modify | 注册 11 个写 Tools 并接入 JSON-RPC 协议层错误包装中间件 |
| 单元测试 | `internal/mcpserver/mcpserver_write_test.go` | Create | 覆盖全部 11 个写工具、4 类决策卡、跨作用域敏感变量劫持拦截（`-32024`）与派生保险丝（`-32025`） |

---

## 3. 强制实现不变量（NON-NEGOTIABLE）

1. **协议级 JSON-RPC 错误码精确透出**：官方 `go-sdk/mcp` 的 `AddTool` 默认将普通 handler `error` 转为 `CallToolResult{IsError: true}`（HTTP 200 业务文本错误）而非 JSON-RPC 顶层 `error: {code: -32024 | -32025, data: ...}`。必须在 `internal/mcpserver/errors.go` 通过 `Server.AddReceivingMiddleware`（拦截 `tools/call` 返回的特定哨兵错误并构造底层 `*jsonrpc.Error` 返回）确保客户端收到真实的 JSON-RPC `error.code == -32024` / `-32025` 及结构化 `error.data`。
2. **跨作用域敏感遮蔽零绕过**：当 `global` 存在 `sensitive = true` 的变量 `X` 时，禁止通过 `sofa_upsert_vars(scope: "namespace", name: "X", sensitive: false)` 在 `namespace` 层用明文遮蔽劫持 `X`；反之当 `namespace` 已存在 `sensitive = true` 的 `Y` 时，也禁止通过 `scope: "global"` 操作 `Y`。
3. **对齐存量枚举常量**：`sofa_diverge_node` 的 `base_mode` 枚举值必须严格为 `"base"` 与 `"work_head"`，不得使用不存在的 `"original_base"`。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`TestMCPWriteTools_FullLifecycleDivergeAndAllFourDecisionKinds`**：通过官方 MCP Client 完整跑通 `sofa_mint_plan_upload` → 上传运行 → `sofa_post_board_message` → 分别答复 `request_decision`（多题 `answers`）、`pause_for_human`、worker `trap_human`、merge `trap_human` 与 `trap_pr_closed`（及重提已失效旧 `card_id` 报错）→ `sofa_diverge_node(base_mode: "work_head")` → `pause` / `resume` / `rerun` / `delete`。
2. **`TestMCPWriteTools_CrossScopeSensitiveVarsRejectedWithJSONRPC32024`**：在 `global` 预置 `sensitive = true` 变量 `db_pass`，验证：① `sofa_fork_run` 覆盖 `db_pass` 返回顶层 JSON-RPC `code == -32024`；② `sofa_upsert_vars(scope: "namespace", entries: [{name: "db_pass", value: "plain", sensitive: false}])` 跨级遮蔽尝试返回 `-32024`；③ `sofa_delete_var(scope: "global", name: "db_pass")` 返回 `-32024`；④ 操作普通变量 `log_level` 正常成功。
3. **`TestMCPWriteTools_LineageAndActiveRunFuseReturnsJSONRPC32025`**：设置 `MaxLineageDepth = 2`，连续两次 MCP `sofa_diverge_node` 成功，第三次调用收到顶层 JSON-RPC `code == -32025` 且 `data.limit == "mcp_lineage_depth"`；随后走 HTTP `POST /api/v1/runs/{id}/fork`（模拟人类操作）成功创建 `MCPLineageDepth == 0` 的新 Run。
