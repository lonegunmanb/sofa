# 分片 174：MCP 只读旁路提问工具集与 `CallerSource` 围栏（`internal/mcpserver`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [sidecar-ask-native-fork-design.md](./sidecar-ask-native-fork-design.md)（尤其 D8）及 Stage 8 `CallerSource` 围栏规范。
> **前置依赖**：`172`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 在 `internal/mcpserver` 中注册 3 个**默认开启**的只读旁路工具（不需要额外 opt-in fuse 开关，受 Worker 侧单会话 + 串行锁 + 空闲超时 + `:ro` 容器保护）：
     - **`sofa_sidecar_ask`**：
       - 入参：`run_id`（必填）、`node_id`（必填）、`question`（必填）、`session_role`（可选 `"work"|"qc"`）、`reset`（可选 `bool`）、`timeout_seconds`（可选，默认 `120`，上限 `300`）；
       - 安全围栏：在提交给控制面前，使用既有 Stage 8 `CallerSource` 围栏机制将 `question` 包装为 `<mcp_agent_...>` 隔离块（防止外部 MCP Agent 通过旁路提问注入系统指令）；
       - 行为：调用 `SidecarAsk` 提交提问并等待该 `turn_id` 完成（监听旁路完成事件或短间隔轮询 `SidecarGet` 直到 `completed`/`failed` 或超时），返回结构化 JSON：`{turn_id, sidecar_session_id, source_role, source_session_id, status, answer, tool_events}`；
     - **`sofa_sidecar_get`**：
       - 入参：`run_id`（必填）、`node_id`（必填）；
       - 返回节点旁路能力状态（`running`、`supported`、`roles`）、当前活跃旁路会话及内存历史 `turns`；
     - **`sofa_sidecar_reset`**：
       - 入参：`run_id`（必填）、`node_id`（必填）；
       - 关闭并回收当前节点的旁路会话，返回 `{closed: bool}`。
  2. **结构化错误映射**：
     - `UNSUPPORTED_CAPABILITY`、`SIDECAR_BUSY`、`NODE_NOT_RUNNING`、`SESSION_NOT_FOUND` 均映射为清晰的 MCP 错误响应（保留机器可读错误码与原因说明）。
- **严禁触碰的禁区**：
  - 严禁修改 `internal/actor/**`、`internal/worker/**`、`web/**`；
  - 严禁让旁路工具修改任何主节点状态或写入 `MCPEventJournalActor` 主审计流。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/server/mcp_port.go`（或 MCP 端口接口所在文件） | 扩展端口接口增加 `SidecarAsk` / `SidecarGet` / `SidecarReset` |
| Create | `internal/mcpserver/tools_sidecar.go` | 注册 `sofa_sidecar_ask`、`sofa_sidecar_get`、`sofa_sidecar_reset`，接线 `CallerSource` 围栏与等待逻辑 |
| Modify | `internal/mcpserver/server.go` | 挂载旁路工具注册（默认开启） |
| Create | `internal/mcpserver/tools_sidecar_test.go` | 单测覆盖默认开启、`<mcp_agent_*>` 围栏包装、正常问答完成、`UNSUPPORTED_CAPABILITY`/`SIDECAR_BUSY`/`NODE_NOT_RUNNING` 错误映射与超时处理 |

---

## 3. 核心契约与验收标准

1. **默认开启校验**：在未设置任何 `SOFA_MCP_ALLOW_*` 开关的默认配置下，`tools/list` 必须包含 `sofa_sidecar_ask`、`sofa_sidecar_get`、`sofa_sidecar_reset`。
2. **提示词围栏校验**：单测断言发往下游 `SidecarAsk` 的 `question` 已被 Stage 8 既有 `CallerSource` 围栏函数包裹，不包含未转义的闭合标签注入。
3. **测试验证**：`gofmt` + `go vet ./...` + `go test ./internal/mcpserver/... ./internal/server/... -count=1` + 全仓 `go test ./... -count=1` 全绿。
