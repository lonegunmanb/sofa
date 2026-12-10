# Stage 11 设计真源：基于原生 Session Fork 的只读旁路提问（Sidecar Ask）

> **关联需求**：[Issue #33](https://github.com/lonegunmanb/sofa/issues/33)（经 `/grill-me` 决策收敛与 Claude / Codex 实机并发实验验证）。
> **定位**：本文档是 Stage 11（切片 `168`–`174`）的唯一上位架构真源。**本文档不包含 Web UI 视觉与组件设计**（UI 由独立 Agent 基于本设计冻结的 REST + WebSocket 契约另行设计与实现）。

---

## 1. 背景与核心目标

当前节点在 `RUNNING` 态支持通过留言板（`diary-messages` / `sofa_post_message`）向主会话插话，但该机制会直接写入主会话上下文并可能触发门禁，干扰主力 Agent 的原有推理轨迹。

**Sidecar Ask（旁路提问）** 提供「**零干扰只读监工**」能力：
1. 在节点 `RUNNING` 期间，基于底层 Harness 原生 Session Fork 能力，从正在运行（或本 Epoch 已产生）的主会话分叉出一个**独立、只读**的旁路会话；
2. 用户（经 REST/WebSocket、CLI 或 MCP）在该旁路会话中自由提问与多轮追问，旁路模型继承原会话完整上下文、工具调用记录与 Prompt Cache，并可调用只读工具翻看当前工作区，**绝不写入原 Session 历史、绝不阻塞主 `RunTurn`、绝不修改 `/workspace`、绝不污染主节点 `TimelineSeq` 与 `diary-messages`**；
3. 对不支持原生 Fork 的 Harness（如 `copilot`、`agy`），**不做文本 Transcript 拼接降级**——协议层如实宣告 `supports_session_fork = false`，API 返回明确的不支持错误，供上层 UI 隐藏旁路控件。

---

## 2. 冻结的核心架构决策（D1–D8）

### D1. 纯原生 Fork 语义 + 能力自省（零降级伪装）
- 扩展 `proto/sofa/harness/v1/harness.proto`：
  - `GetCapabilitiesResponse` 新增 `bool supports_session_fork = 9;`
  - `OpenSessionRequest` 新增 `string fork_from_session_id = 20;`
- 校验规则：`fork_from_session_id` 与 `resume_session_id` **互斥**，同时非空时 `internal/harness/runtime` 与插件侧均直接返回参数错误。
- 四大内置插件支持矩阵（已通过真机并发实验验证）：
  - **`sofa-harness-claude`**：`supports_session_fork = true`。通过 `claude-agent-sdk` 的 `ClaudeAgentOptions(resume=fork_from_session_id, fork_session=True)` 原生分叉出全新 `session_id`。
  - **`sofa-harness-codex`**：`supports_session_fork = true`。通过 `codex app-server` JSON-RPC `thread/fork` 跨进程从源 `CODEX_HOME` 分叉出全新 `threadId`。
  - **`sofa-harness-copilot`**：`supports_session_fork = false`。收到非空 `fork_from_session_id` 直接返回 `ERROR_CATEGORY_UNSUPPORTED_CAPABILITY`。
  - **`sofa-harness-agy`**：`supports_session_fork = false`。收到非空 `fork_from_session_id` 直接返回 `ERROR_CATEGORY_UNSUPPORTED_CAPABILITY`。

### D2. 跨进程共享 Session Store 目录约束（实测前置条件）
真机并发实验确认：
- **Claude**：跨进程 `fork_session=True` 要求旁路进程能读取源会话的 `.jsonl`（位于 `<CLAUDE_CONFIG_DIR>/projects/<cwd-hash>/<source_session_id>.jsonl`），并向同目录写入 `<new_session_id>.jsonl`；且旁路与源会话的 `working_directory`（容器内均为 `/workspace`）必须完全一致。
  - 因此 `sofa-harness-claude` 须将 Provider/Env 模式下的 `CLAUDE_CONFIG_DIR` 从 per-session 子目录收敛为**按角色共享的 `<session_store_directory>/claude-config`**（Host 登录模式沿用宿主机 `~/.claude`）。
- **Codex**：跨进程 `thread/fork` 要求旁路 `codex app-server` 读取源 thread 所在的 `CODEX_HOME`（Provider/Env 模式下位于 `session_store_directory` 下的源会话 `codex-home`；Host 登录模式沿用宿主机 `CODEX_HOME`）。**严禁对共享的源 `CODEX_HOME/config.toml` 调用 `writeConfig` 覆写**；旁路会话必须在独立新建的 `sessions/<new_token>` 目录启动自身桥接 Socket，并通过 `codex app-server -c key=value` 命令行覆盖参数（由结构化 Provider 字段直接渲染，严禁反解析 TOML 字符串）注入只读 `sandbox_mode="read-only"`、Provider 表与旁路专属 Hook/MCP Socket 路径，关闭时仅清理旁路自身 `sessions/<new_token>` 目录。

### D3. 生命周期严格限定在节点 `RUNNING` 期间
- 仅在节点处于 `RUNNING` 态且对应 Worker 进程活跃执行该 `(run_id, node_addr, epoch)` 时允许旁路提问。
- 不将 `session-store` 归档到 BlobStore；节点离开 `RUNNING` 或当前 Epoch 结束时，旁路会话随 `execRoot` 与容器自动回收，后续调用返回 `409 Conflict`（`NODE_NOT_RUNNING`）。

### D4. 目标会话选择策略
- 请求可选传 `session_role`（`"work"` | `"qc"`，忽略大小写；省略时默认选择该节点当前活跃阶段的 session）。
- 若显式指定 `session_role`（例如节点已进入 `qc` 阶段，但用户想回头向本 Epoch 的 `work` session 提问），只要该角色在本 Epoch 已产生过 `session_id` 且其 Harness 支持 fork，即允许定位并 fork 该角色的 `session-store`；若该角色本 Epoch 尚未启动过会话，返回 `404 Not Found`（`SESSION_NOT_FOUND`）。

### D5. 每节点单旁路会话 + 串行防重入 + 自动回收
- 每个活跃 `(run_id, node_addr, epoch)` 在 Worker 上**同一时刻至多维护 1 个活跃旁路会话**：
  - **多轮追问**：首次提问触发原生 fork 建立旁路会话；后续同一 `session_role` 的提问复用该旁路会话顺序执行 `RunTurn`。
  - **同角色防重入 vs 一步抢占重置**：当旁路会话已有 `RunTurn` 在途（或正在执行首次容器启动 / `OpenSession` 握手）时：
    - 若新 `POST` 请求**未携带 `reset: true`** 且目标 `session_role`（解析默认值后）与当前旁路会话源角色**相同**，立即返回 `409 Conflict`（`SIDECAR_BUSY`），绝不排队也不并发拉起第二个进程；
    - 若请求为 **`POST` 携带 `reset: true`**、**`POST` 切换到不同 `session_role`** 或 **`DELETE .../sidecar-ask`**，则在每节点生命周期串行锁（`opMu`）下执行**一步抢占**：立即 `cancel` 在途 `RunTurn` context、安全 `CloseSession` 并销毁旧旁路容器、发布 `sidecar.session_closed` 事件、清空内存历史，随后（对 `POST`）立即从目标源会话最新状态重新 fork。
  - **双超时与全路径自动回收**：单轮 `RunTurn` 强制受 `DefaultSidecarTurnTimeout`（默认 `10m`，可配置）有界超时保护；轮次结束后空闲超时（默认 `10m`，可配置）、主节点 Epoch 结束、Generation Fence 旋转（`selfFenceAndRotate`）或 Worker 关闭时，自动 `CloseSession` 并移除旁路容器，彻底防止僵尸进程与内存泄漏。

### D6. 固定复用源会话的模型与 Provider
- 旁路会话**固定继承被 fork 源会话的 `(harness, model, profile, reasoning_effort, model_provider, harness_env, harness_options)`**，不新增 HCL 配置块、不支持单次请求覆盖模型，保证 100% 兼容原生 fork 并最大化命中 Prompt Cache。

### D7. 强只读隔离：容器模式独立只读容器 + 宿主机双保险
- **容器模式（`docker` / `podman` / `nerdctl` / `katacontainer` / `gvisor`）**：
  - 不复用主节点共享容器（不改动 `NodeContainerSpec` 与主容器端口），而是为旁路会话启动一个**独立的轻量只读容器**（随首次 fork 按需启动，Re-fork / 空闲超时 / Epoch 结束时销毁）：
    - `/workspace`：**`:ro` 只读挂载**（内核级禁写，保证 Codex 只读 shell / `git diff` 与 Claude `Read`/`Grep`/`Glob` 均绝对无法篡改工作区）；
    - `/.sofa/artifacts`、`.sofa/imports`、`/.sofa/bundle`、`/.sofa/harness`：**`:ro` 只读挂载**；
    - `/.sofa/session-store`：挂载源角色的 `session-store` 目录（`:rw`，供底层 CLI 写入新 fork UUID 的会话文件）；
    - 独立回环随机端口（非 Linux `-p 127.0.0.1::19500`）或独立 UDS（Linux）；
    - `permission_mode = "read_only"`，**不传任何 `host_tools`（零 `sofa_*` / `go_tool` / `external_tool`）且 `mcp_servers` 为空**；
    - 严禁触发 `wontonsched` 槽位申请，不占用调度配额。
- **Host 模式（`sandbox.runtime = "host"`）**：
  - 直接在宿主机拉起旁路插件进程，`permission_mode = "read_only"`，零 `host_tools`、空 `mcp_servers`；
  - 宿主机 `PreToolUse` 门禁对 Claude 执行严格 `isReadOnlyBuiltInTool` 白名单拦截；Codex 传入 `sandbox = "read-only"` 启用其原生 OS 沙箱。

### D8. 异步流式推送 + 内存历史 + 零主线污染
- **REST API**：
  - `POST /api/v1/runs/{run_id}/nodes/{node_id}/sidecar-ask` → 校验状态与能力后，经 Dapr 调用目标 Worker 的 `sidecar_ask` RPC，立即返回 `202 Accepted`（含 `turn_id`、`sidecar_session_id`、`source_role`、`source_session_id`）。
  - `GET /api/v1/runs/{run_id}/nodes/{node_id}/sidecar-ask` → 查询节点旁路能力状态（各角色是否 `supports_session_fork`）、当前活跃旁路会话元数据及 Worker 内存保留的完整问答历史（供前端刷新恢复与 CLI/MCP 轮询）。
  - `DELETE /api/v1/runs/{run_id}/nodes/{node_id}/sidecar-ask` → 主动关闭并回收当前旁路会话（用于显式 Reset / Re-fork）。
- **WebSocket 流式推送**：
  - 新增独立 PubSub / WebSocket 主题 **`sofa.node.sidecar`**（与主日志 `sofa-events` / `daemon.EventsTopic` 物理隔离）；
  - 推送事件类型：`sidecar.turn_started`、`sidecar.delta`、`sidecar.reasoning_delta`、`sidecar.tool_start`、`sidecar.tool_complete`、`sidecar.turn_completed`、`sidecar.turn_failed`、`sidecar.session_closed`；
  - 所有旁路文本与工具输出同样经过 `internal/redact.Redactor` 脱敏后再发布与入内存；
  - **绝对红线**：严禁向 `nodeLogPipeline`、BlobStore 主日志、`NodeActor.TimelineSeq` 或 `diary-messages` 写入任何旁路事件。
- **CLI 与 MCP 入口**：
  - CLI：`sofa runs ask <run_id> <node_id> "<question>" [--role work|qc] [--reset] [--json]`，采用 Subscribe-Before-Send（先订阅 `sofa.node.sidecar` 再发 `POST`）避免丢首包，实时流式输出并在本轮完成时退出。
  - MCP：默认开启只读工具 `sofa_sidecar_ask`（异步提交后内部等待本轮完成或超时返回最终回答，且使用既有 `CallerSource` `<mcp_agent_*>` 提示词隔离围栏包装问题文本）、`sofa_sidecar_get`、`sofa_sidecar_reset`。

---

## 3. 系统边界与存量保护红线

1. **零新增 Actor、零状态机与调度器侵入**：
   - 严禁新增 Dapr Actor；
   - 严禁修改 `RunActor`、`MergeActor`、`ProcessRegistryActor`、`MCPEventJournalActor`、`contracts/actors/**`、`internal/actor/gen/**`、`verification/tla/**` 与 `internal/third_party/wontonsched/**`；
   - 对 `NodeActor` 仅允许读取其已有运行态定位信息（`Status == RUNNING`、`WorkerAppID`、`CurrentEpoch`）以路由控制面请求，不修改节点状态迁移机。
2. **零主容器改动**：
   - 不修改 `NodeContainerSpec` 既有字段与主节点共享容器启动参数；旁路容器完全按需独立启停。
3. **零 UI 范围越界**：
   - Stage 11 不修改 `web/**` 前端代码；仅保证 REST / WebSocket 契约完备、稳定且自带端到端集成测试，供后续 UI Agent 无缝对接。

---

## 4. 切片总览（`168`–`174`，严格按序）

| 切片 | 主题 | 核心产出 | 依赖 |
| :---: | :--- | :--- | :---: |
| `168` | Harness Proto & Runtime Fork 契约 | `harness.proto` 扩展 + Go/Python 生成物 + `internal/harness/runtime` + `copilot`/`agy` 显式拒绝 + 协议文档 | 无 |
| `169` | `claude` & `codex` 原生 Fork 实现 | `claude` 角色共享 `CLAUDE_CONFIG_DIR` + `fork_session=True`；`codex` 跨进程 `thread/fork` + 单元/集成测试 | `168` |
| `170` | Worker 活跃会话登记与独立只读旁路执行器 | `LiveSessionRegistry` + `SidecarExecutor`（独立 `:ro` 旁路容器 & Host 只读执行） | `168` |
| `171` | WorkerDaemon 单旁路会话管理器与 RPC | `SidecarManager`（单会话、串行锁、内存历史、空闲超时、脱敏、`sofa.node.sidecar` PubSub）+ 3 个 Dapr RPC | `170` |
| `172` | 控制面 REST + WebSocket 旁路契约 | `POST/GET/DELETE /api/v1/runs/{run_id}/nodes/{node_id}/sidecar-ask`（实时返回各角色 `supports_session_fork` 与会话历史）+ `WSHub` `sofa.node.sidecar` 透传与流式背压保护（零侵入 `LogEvent`/`SessionRuntimeStatus`） | `171` |
| `173` | CLI `sofa runs ask` 流式命令 | Subscribe-Before-Send 流式交互、`--role`/`--reset`/`--json` 与退出码契约 | `172` |
| `174` | MCP 旁路提问工具集 | 默认开启 `sofa_sidecar_ask` / `sofa_sidecar_get` / `sofa_sidecar_reset` + `CallerSource` 提示词围栏 | `172` |
