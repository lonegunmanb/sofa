# 阶段十一（Stage 11）开发总纲：基于原生 Session Fork 的只读旁路提问（Sidecar Ask）

> **面向下游开发与 QC Agent 的强制阅读说明（NON-NEGOTIABLE）**：
> - 阶段十一围绕 [Issue #33](https://github.com/lonegunmanb/sofa/issues/33) 交付基于**底层 Harness 原生 Session Fork** 的只读旁路提问能力（Sidecar Ask）：仅限节点 `RUNNING` 期间、每节点单旁路会话、允许只读工具（容器模式使用独立 `/workspace:ro` 只读容器）、复用源会话 `(harness, model, model_provider)`、异步流式推送（REST + WebSocket）并同步提供 CLI 与 MCP 入口。
> - **明确不包含 Web UI 设计与前端代码**：本阶段严禁修改 `web/**`（UI 由独立 Agent 基于本阶段冻结的 REST + WebSocket 契约另行设计与实现）。
> - **零降级伪装红线**：对不支持原生 fork 的 Harness（`copilot`、`agy`），协议层必须如实回报 `supports_session_fork = false`，API 返回结构化不支持错误（`422` `UNSUPPORTED_CAPABILITY`），**严禁**用文本 Transcript 拼接冒充原生 Fork。
> - **跨模块隔离与存量保护红线（违反任意一条立即阻断提交）**：
>   1. 严禁新增 Dapr Actor；严禁修改 `RunActor`、`MergeActor`、`ProcessRegistryActor`、`MCPEventJournalActor`、`contracts/actors/**`、`internal/actor/gen/**`、`verification/tla/**` 与 `internal/third_party/wontonsched/**`；
>   2. 严禁修改主节点共享容器结构（`NodeContainerSpec`），旁路容器必须按需独立启停；
>   3. 严禁将任何旁路提问/回答写入主节点 `nodeLogPipeline`、`TimelineSeq`、`diary-messages` 或主审计日志；
>   4. 在为任一切片执行 `/speckit-specify`、`/speckit-plan`、`/speckit-tasks` 或编写任何生产/测试代码之前，必须逐字通读本总纲、设计真源 [sidecar-ask-native-fork-design.md](./sidecar-ask-native-fork-design.md) 以及对应编号的保姆级分片蓝图（`168`–`174`）。
> - **单切片严格按序交付**：必须按 `168 → 169 → 170 → 171 → 172 → 173 → 174` 拓扑顺序逐片实现、跑通 `gofmt` + `go vet ./...` + `go test ./... -count=1`（含对应插件 Python/Go 测试），每完成一片立即独立 `git commit` & `git push`。

---

## 保姆级微切片开发顺序与索引（`168`–`174`，共 7 个独立闭环切片）

| 切片编号 | 蓝图文档 | 核心交付范围（严格单领域闭环） | 前置依赖 |
| :---: | :--- | :--- | :---: |
| **`168`** | [168-harness-proto-and-runtime-session-fork.md](./168-harness-proto-and-runtime-session-fork.md) | `harness.proto` 新增 `supports_session_fork = 9` 与 `fork_from_session_id = 20`；Go/Python proto 重新生成；`internal/harness/runtime` 互斥校验与透传；`copilot`/`agy` 显式宣告不支持并拒绝 fork；同步 `docs/harness-plugin-contract.md` | 无 |
| **`169`** | [169-plugin-claude-and-codex-native-fork.md](./169-plugin-claude-and-codex-native-fork.md) | `sofa-harness-claude`（角色共享 `CLAUDE_CONFIG_DIR` + `fork_session=True`）与 `sofa-harness-codex`（跨进程共享 `CODEX_HOME` + `thread/fork`）原生 Fork 实现与并发测试 | `168` |
| **`170`** | [170-worker-runner-live-session-registry-and-sidecar-executor.md](./170-worker-runner-live-session-registry-and-sidecar-executor.md) | `internal/worker/runner`：活跃 Epoch 会话元数据登记表 `LiveSessionRegistry` 与只读旁路执行器 `SidecarExecutor`（独立 `/workspace:ro` 容器 + Host 只读模式，零 `host_tools`、空 `mcp_servers`） | `168` |
| **`171`** | [171-worker-daemon-sidecar-manager-and-rpc.md](./171-worker-daemon-sidecar-manager-and-rpc.md) | `internal/worker/daemon`：每节点单旁路会话管理器 `SidecarManager`（同角色防重入、切角色/`reset`/`DELETE` 一步抢占取消 + `opMu` 串行锁、多轮追问、单轮硬超时与空闲超时回收、流式滑窗脱敏、`sofa.node.sidecar` PubSub 发布、内存问答历史）+ `sidecar_ask`/`sidecar_get`/`sidecar_reset` 3 个 Dapr RPC 服务端处理器与客户端调用封装 | `170` |
| **`172`** | [172-control-plane-rest-and-websocket-sidecar-api.md](./172-control-plane-rest-and-websocket-sidecar-api.md) | `internal/server`：`POST/GET/DELETE /api/v1/runs/{run_id}/nodes/{node_id}/sidecar-ask`（实时返回各角色 `supports_session_fork` 与会话历史）、`server.Backend` / `CachingBackend` 接线、以及 `WSHub` `sofa.node.sidecar` 主题透传与流式背压保护 | `171` |
| **`173`** | [173-cli-sofa-runs-ask-streaming-command.md](./173-cli-sofa-runs-ask-streaming-command.md) | `internal/cli`：`sofa runs ask <run_id> <node_id> "<question>" [--role work\|qc] [--reset] [--json]`，Subscribe-Before-Send 流式输出与标准退出码 | `172` |
| **`174`** | [174-mcp-sidecar-ask-tools-and-caller-fencing.md](./174-mcp-sidecar-ask-tools-and-caller-fencing.md) | `internal/mcpserver`：默认开启 `sofa_sidecar_ask` / `sofa_sidecar_get` / `sofa_sidecar_reset` 只读旁路工具，复用 `CallerSource` `<mcp_agent_*>` 提示词围栏 | `172` |
