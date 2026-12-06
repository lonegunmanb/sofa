# sofa MCP 控制面外设、SEP-3415 事件驱动引擎与 CLI 事件管道架构设计规范

> - **文档状态**：经全仓源码交叉审计、`/grill-me` 决策与 EGM 五阶段盲审收敛定稿（2026-12-06）
> - **上位契约**：[architecture-contract.md](../architecture-contract.md)、[080a-decision-protocol-tags-context-and-snapshot.md](../stage6/080a-decision-protocol-tags-context-and-snapshot.md)、[actor-async-messaging-and-lock-free-reads-design.md](../stage7/actor-async-messaging-and-lock-free-reads-design.md)（`106`–`112`）
> - **覆盖包范围**：`internal/session/`、`internal/worker/runner/`、`internal/actor/{node,run,mcpjournal}/`、`internal/mcpserver/`、`internal/server/`、`internal/cli/`
> - **微切片范围**：`115a`、`115b`、`116`–`121`（共 **8 个**独立可测微切片，详见 [README.md](./README.md)，与已挂起的 `082`–`093` IM 网关零依赖）

---

## 1. 背景、边界与总体架构

### 1.1 背景与问题陈述（Problem Statement）

`sofa` 的单次工作流运行（Run）通常持续数十分钟至数小时（涵盖容器编译、`gatekeeper` 校验、独立 `QC` 审查协商、`MergeActor` 串行合并重测以及外部 PR/定时器 `trap` 等待）。在引入本规范前，外部编排系统（如顶层主控 Agent 示例 `The Machine`）、桌面 IDE Agent 与自动化 Shell 脚本接入 `sofa` 存在三项结构性痛点：
1. **同步调用与空轮询两难**：传统请求-响应式工具调用要么因长连接超时中断，要么迫使外部 Agent 高频轮询 `GET /api/v1/runs` 消耗上下文窗口与推理配额；
2. **大体积归档上下文膨胀**：自包含 `.sofaplan` 归档包常达数百 KB 至数十 MB，无法作为内联 Base64 字符串塞入 LLM `tools/call` JSON 参数；
3. **缺少管道友好的事件阻塞 CLI**：现有 `sofa apply` 向 `stdout` 打印人类可读进度文本，缺乏断线自愈、输出纯净单行 JSON 且具备确定性退出码的事件等待与触发命令。

### 1.2 设计目标与非目标（Goals & Non-Goals）

- **目标（Goals）**：
  1. 在 `sofa server` 提供标准 Streamable HTTP `/mcp` 端点及配套 `sofa mcp stdio` 客户端桥接（含可选本地离线编译直传 `--local-authoring`）；
  2. 100% 遵循 [SEP-3415: Events Extension (`io.modelcontextprotocol/events`)](https://modelcontextprotocol.io/seps/3415-events-extension) 交付 `poll`、`push` 与 `webhook` 三种投递模式及断线游标续传；
  3. 保持与 CLI/REST 控制面 1:1 的工作流操控能力，同时强制实施敏感凭据零暴露、`CallerSource` 沙箱提示围栏与可选防自激派生保险丝；
  4. 提供零竞态、纯净 JSON 输出的 `sofa runs wait` 与 `sofa events watch` CLI 命令。
- **非目标（Non-Goals）**：
  1. 首期不实现多级 RBAC 子令牌（`sf_mcp_*`）或 OAuth 2.1 授权服，统一复用 `SOFA_API_TOKEN` 与 `--dev` 回环免密；
  2. 不在 `sofa server` 提供远程编译裸 `.sofa.hcl` 的接口，也不在 `ConfigActor` 新增导出全集群明文 Secret 的接口；
  3. 不将高频会话流式帧（`ThoughtDelta`、`TextDelta`、`tool_shell_output`）写入 `MCPEventJournalActor`；
  4. 不引用或耦合已挂起冻结的 Stage 7 `082`–`093` IM 网关代码，也不修改 Worker 客户端专用包 `internal/mcp`。

### 1.3 总体架构拓扑

```mermaid
flowchart TB
    subgraph External["外部消费端 (Agents & Shell Pipelines)"]
        CLOUD_AG["休眠式主控 Agent / 网关 (Streamable HTTP + SEP-3415 Webhook)"]
        IDE_AG["桌面 IDE / 伴生 Agent (sofa mcp stdio / Push & Poll)"]
        SHELL_PIPE["人类 / CI 脚本管道 (sofa runs wait | jq / sofa events watch)"]
    end

    subgraph CLI_Local["本地 CLI 边界 (internal/cli)"]
        STDIO["sofa mcp stdio (--local-authoring 本地 golden 打包 + 票据直传)"]
        WAIT_CLI["sofa runs wait / sofa events watch (no-cache 快照 + cursor 续传)"]
    end

    subgraph Server_Layer["控制面 HTTP 与 MCP 宿主层 (internal/server + internal/mcpserver)"]
        MCP_HTTP["/mcp Streamable HTTP (Bearer / --dev + 全方法 Origin 校验)"]
        TICKET_UP["POST /api/v1/runs/upload-tickets/{ticket} (预分配 run_id 单次核销)"]
        INGEST["EventIngestor (状态差值投影 + 进程内只读环形镜像)"]
        WH_DISP["MCPWebhookDispatcher (短 TTL 内存订阅表 + 连续水位 + 安全拨号器)"]
        CACHE["CachingBackend (112 代数防回填 + no-cache 直通回源)"]
    end

    subgraph Actors["Dapr 控制面短回合 Actor 层 (< 10ms, 零锁内外部网络 I/O)"]
        RUN_ACT["RunActor / OperatorActor (MCPLineageDepth + SubmitTrapDecision)"]
        NODE_ACT["NodeActor (CallerSource 记录 + TimelineSeq + DecisionCard)"]
        REG_ACT["ProcessRegistryActor (Worker 容量与健康快照源)"]
        CFG_ACT["ConfigActor (Write-Only Secrets + global/namespace/run 三级 Vars)"]
        JOURNAL["MCPEventJournalActor('global') (2048 条 / 72h 环形持久化 + 幂等去重)"]
    end

    CLOUD_AG <-->|"JSON-RPC + Webhook POST"| MCP_HTTP
    WH_DISP -->|"HTTPS (或受控 HTTP) POST (锁 IP, 禁 3xx)"| CLOUD_AG
    IDE_AG <-->|"stdio"| STDIO
    STDIO <-->|"双向桥接"| MCP_HTTP
    STDIO -->|"流式直传 .sofaplan"| TICKET_UP
    SHELL_PIPE --> WAIT_CLI
    WAIT_CLI <-->|"events/stream + events/poll + no-cache REST"| MCP_HTTP

    MCP_HTTP --> CACHE
    MCP_HTTP <--> INGEST
    MCP_HTTP <--> WH_DISP
    TICKET_UP --> RUN_ACT
    CACHE --> RUN_ACT
    CACHE --> NODE_ACT
    CACHE --> REG_ACT
    CACHE --> CFG_ACT
    RUN_ACT -.->|"sofa.run.events"| INGEST
    NODE_ACT -.->|"sofa-events (board_message)"| INGEST
    REG_ACT -.->|"15s 快照差值采样"| INGEST
    INGEST <-->|"异步追加 / 冷启动回源"| JOURNAL
    INGEST -.->|"新事件信号"| WH_DISP
```

---

## 2. 安全边界、鉴权与审计围栏

### 2.1 鉴权、`principal` 派生与全方法 `Origin` 防护

1. **统一凭据与路由保留**：`/mcp` 挂载于公网路由器并将 `"/mcp"` 加入 `isReservedPublicPrefix`（防止未命中路径回退至前端 SPA `index.html`）。非 `--dev` 模式下强制校验 `Authorization: Bearer <SOFA_API_TOKEN>`（派生确定性主体标识 `principal = "token:" + sha256(token)[:16]`）；`sofa server --dev` 绑定回环 IP 且未设令牌时免密放行（派生固定标识 `principal = "dev-loopback"`）。
2. **全方法 `Origin` 反重绑定与反 CSRF 校验**：对 `/mcp` 的全部 HTTP 方法（涵盖 `POST`、`GET` SSE 监听流与 `DELETE`）执行 `Origin` 校验——携带非空 `Origin` 头时调用 `validateSameOriginHeader`（拒绝 `Origin: null` 与跨站 `Host`，返回 `403 Forbidden`）；未携带 `Origin` 头的非浏览器 MCP 客户端直接放行。

### 2.2 能力天花板与按作用域脱敏（Capability Ceiling）

1. **受管环境与底层凭据隔离**：不注册任何访问 `/api/v1/envs` 或 `/api/v1/secrets`（`ConfigActor` 受管环境与 Write-Only Secrets）的 MCP 原语；不暴露切换 `--allow-host-sandbox` 的参数。
2. **跨作用域 `sensitive = true` 输入变量读写双封锁**：
   - `sofa` 输入变量遵循 `global -> namespace -> run` 三级覆盖（见 [vars_handlers.go](../../internal/server/vars_handlers.go)）；读取时 `sensitive = true` 变量恒输出 `value: null`，且 `/mcp` 的 `sofa_get_run` 固定锁定 `reveal_sensitive = false`；
   - 写入或删除变量（`sofa_fork_run`、`sofa_upsert_vars`、`sofa_delete_var`）前，服务端同时查询 **`global` 与目标 `namespace` 两级** `ListVars` 元数据（`fork` 额外叠加 `.sofaplan` 变量 Schema 的 `forkVarSensitivity`）：只要请求包含 `sensitive: true`，或目标变量名在 `global` / `namespace` / Plan Schema 任一处已标记 `sensitive = true`，立即拒绝并返回顶层 JSON-RPC 错误 `-32024`（`Forbidden`），阻断跨级明文遮蔽劫持。
3. **写侧复用与按需局部脱敏（不新增全局导密接口）**：
   - 保持 `ConfigActor` 严格 Write-Only：节点日志、检查点、`DecisionCard`（[080a](../stage6/080a-decision-protocol-tags-context-and-snapshot.md) `DecisionRequest.Scrub`）与节点配置投影（[113](../stage7/113-node-worker-config-projection-and-webui-panel.md)）已在写入侧完成 `internal/redact.Redactor`（占位符 `redact.Placeholder = "[redacted]"`）清洗；Run `Outputs` 与 `AfterSteps` 通过 `golden.SensitiveMark` 原生掩码为 `"<sensitive>"`；
   - 控制面仅对未脱敏的容器文本产物（`sofa://runs/{run_id}/artifacts/{artifact_id}`）与 `fork`/`diverge` 编译诊断按当前 Run 已解析的敏感变量集执行局部 `redactText` 清洗。
4. **有界读取与 HTML 原型隔离**：
   - `topology` 与 `timeline` Resource 设 `256 KiB` 响应上限；`sofa_query_node_logs` 强制 `tail_lines <= 200`；
   - `sofa://runs/{run_id}/artifacts/{artifact_id}` 先检查内存中的 `PublishedArtifact.SizeBytes`（若为 `0` 则兜底调 `BlobStore.Stat`）：压缩包 `> 16 MiB` 或文件后缀为 `.html`/`text/html` 时跳过内容下载或源码返回，仅输出元信息与受 `ArtifactPreviewCSP` 沙盒保护的 Web 预览深链 `/runs/{run_id}?node={node_addr}`；`<= 16 MiB` 时读取验证 SHA-256 后经 `zip.NewReader` 解包——目录型产物（`type == "directory"`）返回前 `200` 项文件清单（路径 + 字节数），单文件 UTF-8 文本产物最多读取 `64 KiB`（超限追加 `"\n...[TRUNCATED at 65536 bytes]"`）。

### 2.3 二元结构化审计来源（`CallerSource`）与沙箱提示围栏

1. **职责分层（展示文本与沙箱提示分离）**：`CallerSource` 区分 `"human"`（默认零值，对应 CLI / Web UI）与 `"mcp"`（携带清洗为 `<= 64` 字符 `[A-Za-z0-9._-]` 的 MCP `clientInfo.name`）。`NodeActor` 继续保存不含 XML 标签的原始留言文本以确保 Web UI 对话面板干净展示；真正的 `<mcp_agent_guidance client="...">...</mcp_agent_guidance>` 围栏在 `internal/session/{gates,runner}.go` 与 `worker_runner.go` 向沙箱 LLM 拼装提示词时按 `HumanInterjection.Source` 注入。
2. **门禁与快照隔离规则**：
   - 单题与多题 `DecisionCard` 在 `Source.Kind == "mcp"` 时统一格式化为 `<mcp_agent_decision_response card_id="..." client="...">...</mcp_agent_decision_response>`；
   - MCP 看板留言计入 `PendingUnrepliedHumanCount` 要求活跃 Worker 正式调用 `sofa_post_message` 回帖，但当节点处于挂有待决 `DecisionCard` 的 `WAITING_HUMAN` 态时，**禁止**通过 `sofa_post_board_message` 触发 `answerPendingCardsWithMessageLocked` 自动代答卡片（必须显式调用 `sofa_respond_decision`）；
   - `node.buildDecisionSnapshotLocked` 提取 `RecentHumanContext` 时跳过 `Source.Kind == "mcp"` 的条目。

### 2.4 可选防自激派生保险丝（默认关闭）

1. `RunActor` 持久状态、`summaryFromState` 及 `OperatorActor.UpsertRun` 全链路同步保留 `CreatedBy CallerSource` 与 `MCPLineageDepth uint32`：人类 CLI/Web UI 操作置 `0`；MCP 票据提包（含 `sofa_local_apply`）置 `1`；MCP `fork`/`diverge` 置 `parent.MCPLineageDepth + 1`。
2. `sofa server` 提供默认值为 `0`（不限制）的 `--mcp-max-lineage-depth` 与 `--mcp-max-active-runs`（计入 `CreatedBy.Kind == "mcp"` 且状态属于 `{PENDING, RUNNING, WAITING_HUMAN, PAUSING, PAUSED}` 的非终态 Run，校验与预占加互斥锁防并发穿透）；超限时返回 JSON-RPC `-32025`（`ResourceExhausted`，`data: {"limit": "mcp_lineage_depth" | "mcp_active_runs", "max": N, "current": M}`）。

---

## 3. MCP Resources 与 Tools 契约明细

### 3.1 Resources（4 个）

1. **`sofa://runs/{run_id}/topology`**（`application/json`，上限 `256 KiB`）：复用 [112](../stage7/112-server-relay-wiring-and-run-state-cache.md) `CachingBackend.GetRunState` 导出 DAG 节点状态、`depends_on`、`parent_dynamic_addr`、分支/SHA 及阻塞摘要。
2. **`sofa://runs/{run_id}/nodes/{node_addr}/timeline`**（固定 `text/markdown`，上限 `256 KiB`）：复用 [060b](../stage6/060b-session-board-reply-tool-and-timeline-replay.md) `session.FormatInterleavedTimeline` 按单调 `TimelineSeq` 穿插导出非归档检查点与对话记录（区分 `[Human]`、`[MCP: <client>]`、`[Worker]`）。
3. **`sofa://runs/{run_id}/artifacts/{artifact_id}`**（`text/plain` 或 `application/json`）：按 §2.2.4 执行 `SizeBytes <= 16 MiB` `.zip` 解包、目录清单摘要、HTML 源码拦截与 `64 KiB` 文本截断。
4. **`sofa://workers/capacity`**（`application/json`）：复用 [067](../stage6/067-workers-api-cli-and-webui-observability.md) / [114](../stage7/114-worker-host-ip-and-webui-display.md) 的 Worker 白名单属性、CPU/Memory/GPU 水位、Drain 预留与 `pending_claims` 阻塞漏斗投影。

### 3.2 远端 `/mcp` Tools（18 个：7 个只读 + 11 个写操作）

- **只读检索（7 个）**：
  1. `sofa_list_runs(namespace?, status?, limit?)`（`limit` 默认 `50`、上限 `200`）
  2. `sofa_get_run(run_id)`（固定 `reveal_sensitive = false`，含掩码后的 `outputs`、受管分支摘要与 `mcp_lineage_depth`）
  3. `sofa_get_node(run_id, node_addr, include_hcl?)`（合并 `GetNodeState`、[113](../stage7/113-node-worker-config-projection-and-webui-panel.md) 脱敏配置投影及可选 `diverge` 可编辑 HCL）
  4. `sofa_query_node_logs(run_id, node_addr, epoch?, event_kind?, tail_lines?)`（`tail_lines` 默认 `100`、硬上限 `200`，单行截断 `<= 4 KiB`）
  5. `sofa_list_decisions(namespace?, run_id?)`（跨活跃 Run 汇总待决卡片，按 [080b](../stage6/decision-command-center-design.md) `P0 > P1 > P2` 爆炸半径排序）
  6. `sofa_get_decision_brief(run_id, card_id, node_addr?)`（`O(1)` 返回题目、选项提示、`DecisionContextSnapshot` 微快照与深链 `/decisions/{card_id}?run={run_id}&node={node_addr}`，不返回 `widget_html`）
  7. `sofa_list_vars(scope?, namespace?, run_id?)`（传 `run_id` 返回三级合并视图，否则返回 `global`/`namespace` 列表，`sensitive=true` 恒 `value: null`）
- **控制面写操作（11 个，复用 `internal/server` 共享服务层）**：
  8. `sofa_mint_plan_upload(namespace?)`：通过保险丝预检后预先分配 `run_id`，签发 5 分钟有效 HMAC 票据 `{RunID, Namespace, ClientName, ExpNano}`，返回 `{upload_url, run_id, expires_at}`；调用方对 `POST /api/v1/runs/upload-tickets/{ticket}` 流式上传裸 `.sofaplan`（禁 multipart 环境变量覆盖，完整执行 `MaxUploadBytes`、`hostSandboxAllowed` 与 `PreflightCheck`），由 `RunActor(run_id).StartRun` 保证跨副本单次原子消费（重放返回 `409 Conflict`）。
  9. `sofa_fork_run(run_id, vars?)`：锁定原 Run `namespace`、`persist_scope = ""`、`new_custom = nil`；触碰敏感变量回 `-32024`，超保险丝回 `-32025`。
  10. `sofa_pause_run(run_id, mode)`（`planned` | `immediate`）
  11. `sofa_resume_run(run_id)`
  12. `sofa_delete_run(run_id)`
  13. `sofa_rerun_node(run_id, node_addr)`
  14. `sofa_diverge_node(run_id, node_addr, override_mode?, hcl_override?, base_mode?)`（`override_mode`: `"merge"` | `"replace"`；`base_mode` 严格对齐存量常量 `"base"` | `"work_head"`）
  15. `sofa_post_board_message(run_id, node_addr, message, wait_for_confirmation?)`（注入 `CallerSource`，触发 [060c](../stage6/060c-node-actor-conversation-wakeup-and-recovery.md) 唤醒）
  16. `sofa_respond_decision(run_id, card_id, node_addr?, selected_option?, answer_text?, answers?)`：单选/Trap 卡用 `selected_option` + 可选 `answer_text`，多题 `request_decision` 卡用 `answers` 字典（互斥校验）；服务端先查 `RunActor` 待决 `TrapDecisions`（匹配 `merge` 宿主 `trap_human` 与 `trap_pr_closed` 走新增 `Backend.SubmitTrapDecision`），未命中再按 `node_addr` 调 `Backend.SubmitDecision`（依靠 `card_id` 唯一绑定当轮产出，已失效卡片返回冲突错误）。
  17. `sofa_upsert_vars(scope, namespace?, entries)`（仅限 `global` / `namespace` 非敏感变量，跨级敏感检查命中回 `-32024`）
  18. `sofa_delete_var(scope, namespace?, name)`（跨级敏感检查命中回 `-32024`）

### 3.3 本地 `sofa mcp stdio --local-authoring` 专属叠加 Tools（4 个）

仅在显式传入 `--local-authoring` 时注册；所有输入/输出路径经 `filepath.EvalSymlinks` 校验必须位于 `--workspace-root`（默认当前工作目录）内；远端连接采用惰性/非致命降级（远端不可达时仍可离线运行前 3 个工具）：
1. `sofa_local_init(dir?)`：初始化 `<dir>/.sofa`、拉取模块并生成插件锁；
2. `sofa_local_validate(dir?, var_files?, vars?)`：复用临时/既有 `.sofa` 状态目录运行 `golden` 静态类型、变量 `validation` 与 DAG 无环校验；
3. `sofa_local_plan(dir?, out_path?, var_files?, vars?)`：若 `<dir>/.sofa` 未初始化则使用临时状态目录离线打包 `.sofaplan`，返回 `{plan_path, plan_sha256, node_count}`；
4. `sofa_local_apply(target_path?, namespace?, var_files?, vars?)`：本地打包临时 `.sofaplan` 后，固定通过远端 MCP 调用 `sofa_mint_plan_upload` 获取票据 URL，以 `os.Open` 流式直传 `POST /api/v1/runs/upload-tickets/{ticket}`（`MCPLineageDepth = 1`）。

---

## 4. SEP-3415（`io.modelcontextprotocol/events`）事件引擎设计

### 4.1 协议握手声明与单订阅标准原语

1. **能力协商（兼容 `initialize` 与 `2026-07-28` 扩展结构）**：在握手响应的 `capabilities.extensions["io.modelcontextprotocol/events"]`（并在 `go-sdk` 的 `Experimental` 字段同步镜像以兼容旧客户端）仅返回标准设置对象 `{"listChanged": false}`；投递模式不在握手顶层声明，而是在 `events/list` 的每个事件描述符上声明 `"delivery": ["poll", "push", "webhook"]`；所有事件定义**不添加** `"x-mcp-header"` 注解以免除客户端额外 HTTP 头负担（Streamable HTTP 仅按规范校验 `Mcp-Name == params.name`，不匹配回 HTTP `400` + `-32020 HeaderMismatch`）。
2. **标准 JSON-RPC 方法集（严格单订阅 `{name, arguments}`）**：
   - `events/list(cursor?)` → `{resultType: "complete", events: [...]}`；
   - `events/poll({name, arguments?, cursor, maxAgeMs?, maxEvents?})` → `{resultType: "complete", events: [...], cursor, truncated, hasMore, nextPollMs}`（`cursor: null` 表示从当前尾部开始引导，返回 `events: []` 与最新 `cursor`；`events[]` 内单条 `EventOccurrence` **不含** `cursor` 字段；存在非终态活跃 Run 时 `nextPollMs = 5000`，否则 `30000`）；
   - `events/stream({name, arguments?, cursor, maxAgeMs?, heartbeatMs?})`：建流首帧（及中途发生环形截断缺口时）发送 `notifications/events/active {cursor, truncated, heartbeatMs, _meta: {"io.modelcontextprotocol/subscriptionId": req.id}}`；后续推送 `notifications/events/event`（含条目级 `cursor` 与相同 `_meta`）及静默期默认每 `30s` 的 `notifications/events/heartbeat`；通过断开 HTTP SSE 请求流或发送 `notifications/cancelled {requestId}` 取消（无 `events/unstream` 方法），`Server.StopPublic` 停机时主动发最终 `StreamEventsResult` 并关闭活跃流；
   - `events/subscribe({name, arguments?, delivery: {mode: "webhook", url, secret}, cursor, maxAgeMs?, ttlMs?})` → `{resultType: "complete", id, refreshBefore, cursor, truncated, deliveryStatus?}`；`events/unsubscribe({name, arguments?, delivery: {url}})` → `{resultType: "complete"}`。

### 4.2 事件目录（6 类细粒度事件 + 1 个聚合事件）与零侵入采集

1. **零 Actor 侵入状态差值投影（`EventIngestor`）**：
   - 收到 `sofa.run.events` 时，读取刚刷新的 `GetRunState` 与 `ListDecisions` 对比内存上次观测快照，计算产出 `run.state_changed`、`decision.requested`、`decision.resolved` 与 `node.attention_needed`；
   - 收到 `sofa-events` 中 `WorkerDaemon` 已发布的 `kind == "board_message"` 时产出 `node.board_replied`（其余高频 `*_delta`/`tool_*` 在内存入口 `O(1)` 丢弃）；
   - 每 `15s` 轮询对比 `WorkerLister` 快照产出带 5 分钟同因冷却抑制的 `cluster.capacity_alert`（队列阻塞使用固定 `process_id = "global"`）。
2. **7 个可订阅事件描述符（极简分诊载荷，不含提问正文、`widget_html` 或报错堆栈）**：

| 事件名 (`name`) | 过滤参数 (`inputSchema`) | 极简载荷 (`data`) | 确定性幂等键 (`dedupKey` / `eventId`) |
| :--- | :--- | :--- | :--- |
| `sofa.run.state_changed` | `namespace?`, `run_id?`, `target_states?[]` | `{run_id, namespace, prev_status, status, plan_sha256, failed_node_addrs[]}` | `evt_run_<run_id>_<seq>` |
| `sofa.decision.requested` | `namespace?`, `run_id?`, `categories?[]`, `decision_kinds?[]` | `{card_id, run_id, node_addr, namespace, decision_kind, category, tags[], has_widget, deeplink}` | `evt_decreq_<run_id>_<card_id>` |
| `sofa.decision.resolved` | `namespace?`, `run_id?` | `{card_id, run_id, node_addr, namespace, resolution, resolved_by}`（`"answered"` \| `"invalidated"`） | `evt_decres_<run_id>_<card_id>_<resolution>` |
| `sofa.node.attention_needed` | `namespace?`, `run_id?`, `reasons?[]` | `{run_id, namespace, node_addr, epoch, reason, rework_count, qc_open_blockers}` | `evt_attn_<run_id>_<node_addr>_e<epoch>_<reason>_<rework_count>` |
| `sofa.node.board_replied` | `namespace?`, `run_id?`, `node_addr?` | `{run_id, namespace, node_addr, epoch, timeline_seq, entry_id, wait_for_confirmation}` | `evt_reply_<run_id>_<node_addr>_seq<timeline_seq>` |
| `sofa.cluster.capacity_alert` | `alert_kinds?[]` | `{process_id, hostname, alert_kind, unhealthy_gpu_ids[], pending_queue_depth}` | `evt_cap_<process_id>_<alert_kind>_m<unix_min>` |
| `sofa.control.event` | `event_names?[]`, `namespace?`, `run_id?`, `target_states?[]` | `{event_name, ...对应细粒度载荷字段}`（标准单订阅聚合流，共享同一账本游标） | 复用底层细粒度 `eventId` |

### 4.3 `MCPEventJournalActor("global")` 与进程内只读镜像

- **有界单 Key 持久化**：保存 `{JournalEpoch, NextSeq, Entries, RecentDedup}`，上限 `MaxJournalEntries = 2048` 且淘汰超过 `72h` 的条目（总状态 `< 600 KB`）；游标编码为 `v1:<journal_epoch>:<seq>`，当纪元变化或 `seq` 落后于窗口首条时返回 `truncated: true` 与新游标驱动客户端快照对账。
- **进程内无锁读镜像**：`EventIngestor` 在 `internal/mcpserver` 内存同步维护最近 `2048` 条只读环形副本，使常规 `events/poll` 与 `30s` 心跳在内存 `< 0.1ms` 完成，不争抢单例 Actor 锁。

### 4.4 短 TTL 内存软状态 Webhook 与安全拨号器

1. **短 TTL 内存订阅表（零 `MCPSubscriptionActor`、零 `ConfigActor` 污染）**：
   - 依据 `SEP-3415` Appendix A，服务端将授予的 `ttlMs` 钳制在 `[60_000, 1_800_000]`（`1m`～`30m`，对 `ttlMs: null` 同样授予 `30m` `refreshBefore`），在 `internal/mcpserver` 内存维护以四元组 `(principal, delivery.url, name, canonicalArgs)` 为键的订阅表、确定性句柄 `id = "sub_" + sha256(key)[:16]`、`whsec_` 前缀剥离后 Base64 解码的 `24..64B` 原始密钥（续期换密时保留 5 分钟双签宽限期）及每个订阅的在途连续安全水位（Safe-to-Persist Watermark：仅当 `<= N` 的事件均已 `2xx`、非重试 `410`/`413` 或耗尽重试放弃后才推进 `cursor` 至 `N`）。
   - 服务端重启后，客户端在 `<= 30m` 续期时携带本地持久化的 `cursor` 重调 `events/subscribe`，自动从 `72h` 持久化的 `MCPEventJournalActor` 补发断档事件；发生环形淘汰缺口时先发送签名的 `{"type": "gap", "cursor": "<fresh>"}` 控制信封，再投递单条 `EventOccurrence` JSON 请求体（每次重试保留 `webhook-id` 并刷新 `webhook-timestamp` 与 `webhook-signature: v1,<b64>`）。
   - `MCPWebhookDispatcher.Shutdown(shutCtx)` 编入 `server_cmd.go` 五段式停机第 3 步（`StopPublic` 之后、内部 Actor 停止之前）。
2. **同步挑战握手与安全拨号器**：
   - 默认要求 `delivery.url` 为 `https://`（非 `https` 返回 `-32602 InvalidParams`；仅在 `--dev` 或显式开启 `--mcp-allow-insecure-webhooks` 时放行 `http://`）；
   - 首次向未缓存的 `(principal, url)` 订阅时，在 `/mcp` HTTP 处理协程（锁外）同步 POST 签名控制信封 `{"type": "verification", "challenge": "<nonce>"}`（`webhook-id: msg_verification_<rand>`），常量时间比对 `2xx` 响应 `{"challenge": "<nonce>"}`，失败返回 `-32027 CallbackEndpointError`；
   - 拨号器允许公网与私网 IP，在每次拨号瞬间解析 DNS 校验全部 IP 并直连 `ip:port`，`CheckRedirect` 恒返回 `http.ErrUseLastResponse`（禁止 `3xx` 重定向），不可配置阻断：① `169.254.0.0/16`、`fe80::/10`、未指定/多播地址；② 非 `--dev` 下的 `127.0.0.0/8` / `::1`；③ `--dev` 下通过动态闭包 `BlockedLocalPorts()` 获取的本机 `PublicAddr`、`InternalAddr` 与 `daprd` HTTP/gRPC 端口；
   - `deliveryStatus.lastError`（及 `-32027` `data.reason`）严格使用 `SEP-3415` 标准 6 枚举：`connection_refused | timeout | tls_error | http_4xx | http_5xx | challenge_failed`（内部 DNS 失败与阻断网段统一对外映射为 `"connection_refused"`，不回传目标响应体）。

---

## 5. 面向 Unix 管道的 CLI 事件命令设计

两命令统一复用 `bindClientFlags`（`--server` / `SOFA_SERVER_ADDR`、`--token` / `SOFA_API_TOKEN`）及共享的 `SEP-3415` `stream -> poll` 客户端，诊断信息仅写 `stderr`，`stdout` 严格只输出紧凑 JSON：

### 5.1 `sofa runs wait [run_id]`

- **线性化 Subscribe-Before-Snapshot 协议**：
  1. 支持位置参数 `<run_id>` 或从非空 `stdin` 读取首行 `run_id`（纯文本或 `{"run_id": "..."}`）；
  2. 先调 `/mcp` `events/poll`（`name: "sofa.run.state_changed"`, `arguments: {"run_id": id}`, `cursor: null`）锚定尾部 `cursor`；
  3. 立即携带 `Cache-Control: no-cache` 调用 `GET /api/v1/runs/{run_id}`（服务端触发 `InvalidateRun` 穿透 `CachingBackend` 2 秒缓存；若人类显式传 `--reveal-sensitive` 则附 `?reveal_sensitive=true`）：若此时返回 `404` 直接报错退出 `1`；若已处于终态（`SUCCEEDED` / `FAILED` / `DELETED`），直接输出单行 JSON 结算；
  4. 否则从步骤 2 的 `cursor` 建立 `events/stream`（失败自动回退 `events/poll`），收到终态事件或 `truncated: true`（或在等待中途重查遇到 `404` 视同已被 `DeleteRun` 清理）后拉取最终 `no-cache` 快照输出单行 JSON（`--output json` 完整详情或 `--output outputs` 纯输出字典）。
- **退出码契约**：`SUCCEEDED` → `0`；`FAILED` 或等待期被删 → `1`（先写一次 `stdout` JSON 再返回错误交由 `cli.Run` 统一写一次 `stderr`）；用法错误 → `2`；`--timeout` 到期（专用 `timeoutError`）→ `124`；`SIGINT` → `130`。

### 5.2 `sofa events watch`

- **标志与聚合流订阅**：支持 `--event`（校验属于 6 类细粒度或 `sofa.control.event`；传单个细粒度事件时直接订阅该 `name`，传多个或默认不传时订阅标准聚合事件 `sofa.control.event` 以维持单流单 `cursor`）、`--namespace`、`--run`、`--target-state`、`--cursor`、`--once`（等价 `--count 1`）、`--count <N>`、`--timeout`。
- **输出与退出语义**：每命中一条事件立即向 `stdout` 刷出一行包含顶层 `cursor` 的紧凑 NDJSON；达到 `--once` / `--count` 条数立即以退出码 `0` 结束阻塞，超时未命中返回退出码 `124`。

---

## 6. 备选方案评估（Alternatives Considered）

| 决策维度 | 采纳方案 | 已评估并否决的备选方案 | 具体否决理由 |
| :--- | :--- | :--- | :--- |
| **多事件单游标订阅** | 严格单订阅 `SEP-3415` + 聚合事件 `sofa.control.event` | 修改 `events/poll` 入参为私有 `subscriptions[]` 数组 | 违反 `SEP-3415` 单请求单 `name` 与 `Mcp-Name` 头部一致性条款，破坏标准 MCP SDK 互操作性。 |
| **Webhook 订阅存储** | 短 TTL（`<= 30m`）进程内存软状态 + 客户端 `cursor` 续期恢复 | 散列 `MCPSubscriptionActor(sub_id)` + `ConfigActor` 存 `whsec_` | Dapr 无法枚举散列 Actor ID，且客户端按 TTL 自然离线会导致 `mcp_whsec_*` 污染用户 Secret 面板并永久泄漏。 |
| **脱敏词表来源** | 复用写侧 `068` 脱敏 + `SensitiveMark` + 单 Run 局部脱敏 | 在 `ConfigActor` 新增导出全集群明文 Secret 的接口 | 打破 `ConfigActor` Write-Only 最小权限隔离，将跨命名空间全部凭据集中暴露于控制面内存并造成全局锁争用。 |
| **`.sofaplan` 远程提交** | 预分配 `run_id` 的 HMAC 票据旁路二进制流式直传 | JSON-RPC 内联 Base64 传参 / 内存已用票据表 / 远程编译 `.sofa.hcl` | 数十 MB Base64 会撑爆 LLM 上下文窗口；内存票据表在多副本下可被双花；远程编译裸 HCL 违背核心架构契约。 |
| **事件采集链路** | `EventIngestor` 基于 `sofa.run.events` 状态差值 + `board_message` 投影 | 修改 `RunActor`/`NodeActor`/`ProcessRegistryActor` 新增持久化 Outbox | 避免为外围可观测协议侵入核心编排 Actor 的热路径状态机与持久结构。 |
| **鉴权颗粒度** | 首期复用 `SOFA_API_TOKEN` + 代码层硬能力天花板 | 首期内置多级 Scope `sf_mcp_*` 令牌签发与 OAuth 2.1 | 当前主要面向单主控/个人编排场景，先行验证工作流闭环避免过早引入凭证管理 UI/CLI 负担（后续可平滑叠加）。 |

---

## 7. 风险、规模边界与缓解矩阵（Risks, Limits & Mitigations）

| 风险 / 规模边界 | 触发条件与影响 | 缓解机制与退化行为 |
| :--- | :--- | :--- |
| **账本环形窗口回绕** | 极端异常风暴产生 `> 2048` 条跃迁或客户端离线 `> 72h` | 返回 `truncated: true`（或 Webhook `gap` 信封）与最新尾部 `cursor`，引导客户端拉取一次权威快照完成幂等对齐。 |
| **多副本 Webhook 软状态隔离** | 无粘性负载均衡的多实例 `sofa server` 部署下内存订阅不共享 | 首期明确要求启用 Webhook 时采用单实例控制面或网关会话亲和；重启后客户端在 `<= 30m` 续期凭 `cursor` 自动补齐事件。 |
| **超大构建产物与宽拓扑读取** | 单节点打包数百 MB 归档或 `dynamic_worker` 展开上千分片 | `Artifact` 依据内存 `SizeBytes > 16 MiB` 零下载拦截并回退深链；`topology`/`timeline` 实施 `256 KiB` 截断保护。 |
| **缓存线性化窗口死等** | `sofa runs wait` 启动瞬间 `CachingBackend` 仍驻留 2s 旧运行态 | `GET /api/v1/runs/{run_id}` 支持 `Cache-Control: no-cache` 直通回源，并在流心跳/重连时复核状态。 |
| **单根令牌泄露半径** | 外部 Agent 配置中持有的 `SOFA_API_TOKEN` 意外泄露 | `/mcp` 层不暴露任何底层 Secret 读取或宿主机沙箱开关，敏感输入变量遮盖为 `null` 且禁写，配套可选派生深度/并发保险丝。 |

---

## 8. 微切片拆解路由索引（`115a`–`121`）

- **`115a`**：[115a-caller-source-fencing-and-lineage-state.md](./115a-caller-source-fencing-and-lineage-state.md)
- **`115b`**：[115b-server-shared-ops-upload-ticket-and-quota.md](./115b-server-shared-ops-upload-ticket-and-quota.md)
- **`116`**：[116-mcp-streamable-http-resources-and-readonly-tools.md](./116-mcp-streamable-http-resources-and-readonly-tools.md)
- **`117`**：[117-mcp-control-plane-write-tools.md](./117-mcp-control-plane-write-tools.md)
- **`118`**：[118-mcp-event-journal-and-sep3415-poll-stream.md](./118-mcp-event-journal-and-sep3415-poll-stream.md)
- **`119`**：[119-sep3415-webhook-subscriptions-and-dispatcher.md](./119-sep3415-webhook-subscriptions-and-dispatcher.md)
- **`120`**：[120-cli-mcp-stdio-bridge-and-local-authoring.md](./120-cli-mcp-stdio-bridge-and-local-authoring.md)
- **`121`**：[121-cli-runs-wait-and-events-watch.md](./121-cli-runs-wait-and-events-watch.md)
