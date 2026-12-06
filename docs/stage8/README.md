# 阶段八（Stage 8）开发总纲：MCP 控制面外设、SEP-3415 事件驱动引擎与 CLI 事件管道

> **面向开发与 QC Agent 的强制阅读说明**：
> - 阶段八为 `sofa` 引入标准 **Model Context Protocol（MCP）控制面服务端与本地客户端桥接**、**`SEP-3415`（`io.modelcontextprotocol/events`）三模事件驱动引擎**以及 **面向 Unix 管道的 CLI 事件阻塞与监听命令**，拆解为 **8 个独立可测微切片（`115a`、`115b`、`116`–`121`）**。
> - 在为任一切片执行 `/speckit-specify`、`/speckit-plan`、`/speckit-tasks` 或编写代码之前，必须完整阅读本总纲、[mcp-and-sep3415-events-design.md](./mcp-and-sep3415-events-design.md) 及对应编号分片蓝图。
> - **跨模块隔离红线（NON-NEGOTIABLE）**：
>   1. **严禁依赖挂起模块**：Stage 7 主线 A（`082`–`093` IM 网关）处于 `SUSPENDED` 挂起状态，阶段八**禁止**导入、引用或依赖 `082`–`093` 中的任何类型、Actor 或流程；阶段八完全构建于 [architecture-contract.md](../architecture-contract.md)、Stage 6 及 Stage 7 主线 B（[actor-async-messaging-and-lock-free-reads-design.md](../stage7/actor-async-messaging-and-lock-free-reads-design.md) `106`–`114`）之上。
>   2. **包边界隔离**：既有 `internal/mcp` 包专用于 Worker 容器作为客户端解析 `mcp_server` HCL 块；控制面 MCP Server 与桥接实现统一置于新包 **`internal/mcpserver`**。

---

## 1. 冻结的核心架构与安全契约（10 条）

1. **异步沙箱执行外设定位**：`sofa` 通过 MCP 向外部编排系统、SRE Agent 与桌面 IDE Coding Agent 暴露为长周期异步执行外设，配合 `SEP-3415` 事件唤醒消除长阻塞工具调用与高频空轮询。
2. **远端 `/mcp` + 本地 `sofa mcp stdio` 双入口拓扑**：
   - `sofa server` 在公网路由挂载基于官方 SDK `github.com/modelcontextprotocol/go-sdk/mcp` 的 Streamable HTTP 端点 `/mcp`（将 `"/mcp"` 纳入 `server.isReservedPublicPrefix` 防前端 SPA 兜底吞没）；
   - CLI 新增 `sofa mcp stdio`（复用全仓标准 `--server` / `SOFA_SERVER_ADDR` 与 `--token` / `SOFA_API_TOKEN`）：默认将桌面 `stdio` 会话（含 `SEP-3415` 请求与通知帧）双向桥接至远端 `/mcp`；开启 `--local-authoring` 时在本地工作区边界内叠加 `sofa_local_init`、`sofa_local_validate`、`sofa_local_plan` 与 `sofa_local_apply`，维持服务端不远程编译裸 `.sofa.hcl` 的契约。
3. **首期统一鉴权与全方法 `Origin` 防护**：
   - `/mcp` 复用 `Authorization: Bearer <SOFA_API_TOKEN>` 常量时间比对，以及 `sofa server --dev` 绑定回环地址（`127.0.0.1` / `::1`）且未配置令牌时的免密模式（映射合成主体 `principal = "dev-loopback"`；有令牌时取令牌 SHA-256 前缀指纹作 `principal`）；
   - 对 `/mcp` 的全部 HTTP 方法（`GET` / `POST` / `DELETE`）执行 `Origin` 校验：非空 `Origin` 必须匹配当前请求 `Host`（拒绝 `Origin: null` 与跨站源返回 `403`），无 `Origin` 头部的原生非浏览器客户端正常放行。
4. **代码层能力天花板与按作用域脱敏（不破坏 `ConfigActor` Write-Only 隔离）**：
   - 不注册任何读写 `/api/v1/envs` 或 `/api/v1/secrets`（`ConfigActor` 受管环境变量与 Secret）的 MCP 原语，不暴露切换 `--allow-host-sandbox` 的入口；
   - 三级输入变量（`global -> namespace -> run`）在 MCP 读取中对 `sensitive = true` 恒输出 `value: null`，在 `sofa_get_run` 中固定 `reveal_sensitive = false`；写操作（`sofa_fork_run`、`sofa_upsert_vars`、`sofa_delete_var`）同时核查 `global` 与目标 `namespace` 元数据，凡触碰任一层级已标记 `sensitive = true` 或请求新建 `sensitive: true` 变量，一律返回 JSON-RPC `-32024 Forbidden`；
   - **禁止**在 `ConfigActor` 新增导出全集群明文 Secret 的接口：日志、检查点、`DecisionCard`、`WorkerConfig` 直接复用已落地的写入侧 `068`（`internal/redact.Redactor`，占位符 `"[redacted]"`）脱敏结果，`Outputs` 复用 `golden.SensitiveMark` 掩码，仅对 `Artifact` 文本读取与 `fork`/`diverge` 编译诊断按单 Run 变量敏感集做局部清洗。
5. **1:1 控制面读写原语（4 Resources + 18 远端 Tools）与 `CallerSource` 围栏**：
   - 暴露 **4 项只读 Resources**（含 `.zip` 产物 `PublishedArtifact.SizeBytes <= 16 MiB` 内存解压门禁、目录清单摘要、`64 KiB` 文本截断与 HTML 禁内联源码）与 **18 个远端 Tools（7 个只读 + 11 个写操作）**；
   - 补齐 `RunClient` / `server.Backend` / `CachingBackend` 的 `SubmitTrapDecision` 接线，使 REST 与 MCP `sofa_respond_decision` 同源覆盖全部 4 类 `DecisionCard`（依靠 `card_id` 一对一绑定当轮产出防过期误批）；
   - 新增结构化来源 `CallerSource{Kind: "human" | "mcp", ClientName string}`：`NodeActor` 保留原始展示文本供 Web UI 读取，在 `internal/session/{gates,runner}.go` 与 `worker_runner.go` 向沙箱 LLM 注入提示词时对 MCP 来源使用 `<mcp_agent_guidance client="...">` 与 `<mcp_agent_decision_response card_id="..." client="...">` 围栏，禁止 MCP 看板留言自动代答 `WAITING_HUMAN` 待决卡片，且 `RecentHumanContext` 过滤掉 MCP 留言。
6. **默认关闭的防自激派生保险丝（Opt-in Runaway Fuse）**：
   - 在 `RunActor`、`summaryFromState` 与 `OperatorActor.UpsertRun` 全链路持久化保留 `CreatedBy` 与 `MCPLineageDepth`（人类 CLI/Web UI 创建或派生置 `0`；MCP 票据提包置 `1`；MCP `fork`/`diverge` 置 `parent + 1`）；
   - `sofa server` 提供默认 `0`（关闭）的 `--mcp-max-lineage-depth` 与 `--mcp-max-active-runs`（统计非终态 `PENDING`/`RUNNING`/`WAITING_HUMAN`/`PAUSING`/`PAUSED` 的 MCP Run），超限返回 JSON-RPC `-32025 ResourceExhausted`。
7. **预分配 `run_id` 的零状态单次上传票据（`POST /api/v1/runs/upload-tickets/{ticket}`）**：
   - `sofa_mint_plan_upload` 与 `sofa_local_apply` 统一通过 HMAC-SHA256 票据旁路流式直传裸 `.sofaplan` 二进制流（零 Base64 上下文膨胀、禁传 multipart `envs`/`secrets`、完整执行 `MaxUploadBytes` / `hostSandboxAllowed` / `PreflightCheck`）；
   - 签发票据时预先生成唯一 `run_id` 编入 HMAC Claims `{RunID, Namespace, ClientName, ExpNano}`，上传核销直接调用 `RunActor(run_id).StartRun`，借 Dapr 单实例 Actor 锁与 `ErrRunConflict` 实现跨副本零状态表的原子单次消费。
8. **100% 标准合规的 `SEP-3415` 单订阅电文 + 聚合事件 `sofa.control.event`**：
   - 严格遵循 `SEP-3415` 单请求单 `{name, arguments}` 契约（无 `subscriptions[]` 数组、无虚构 `events/unstream`、无无收益的 `x-mcp-header`），补齐 `notifications/events/active` 首帧、`_meta["io.modelcontextprotocol/subscriptionId"]`、`resultType: "complete"`、`hasMore` 与 `cursor: null` 引导语义；
   - 单例 `MCPEventJournalActor("global")`（单 Key 有界环形窗口 `2048` 条 / `72h` + `internal/mcpserver` 进程内只读内存镜像）通过服务端状态差值投影零侵入采集 **6 类细粒度事件 + 1 个共享游标的聚合事件 `sofa.control.event`**（共 7 个可订阅事件描述符）。
9. **短 TTL 内存软状态 Webhook 与安全拨号器（零 `MCPSubscriptionActor`、零 `ConfigActor` 耦合）**：
   - 采用 `SEP-3415` 官方推荐的短 TTL 内存软状态模式：将授予的 `refreshBefore` 钳制在 `[60s, 30m]`（含 `ttlMs: null`），在 `internal/mcpserver` 内存中维护 `(principal, delivery.url, name, canonicalArgs)` 订阅表、`whsec_` Base64 解码密钥（含 5 分钟双签轮换窗口）与连续安全水位（Safe-to-Persist Watermark）；服务端重启后客户端凭本地 `cursor` 续期即可从 `MCPEventJournalActor` 补齐事件；
   - 默认要求 `https://`（`--dev` 或显式开启 `--mcp-allow-insecure-webhooks` 时允许明文 `http://`）；首次 `(principal, url)` 订阅在 HTTP 层锁外同步完成 `verification` nonce 挑战（失败回 `-32027`）；拨号器默认允许公网与私网 IP，在拨号瞬间解析 DNS 锁 IP、禁跟随 `3xx` 重定向，固定阻断云元数据 `169.254.0.0/16` / `fe80::/10`、非 `--dev` 回环及本机动态探测的 `PublicAddr` / `InternalAddr` / `daprd` 端口；`lastError` 严格使用标准 6 枚举（内部 DNS/IP 阻断统一坍缩映射为 `"connection_refused"`）。
10. **面向 Unix 管道的 CLI 事件命令（`sofa runs wait` & `sofa events watch`）**：
    - `GET /api/v1/runs/{run_id}` 支持 `Cache-Control: no-cache` 触发 `InvalidateRun` 直通回源，彻底消除 `CachingBackend` 2 秒窗口下的 `Subscribe-Before-Snapshot` 死等竞态；
    - 共用同一套 `SEP-3415` `stream -> poll` 续传客户端：`sofa runs wait` 锚定 `sofa.run.state_changed` 游标并核对直通快照，向 `stdout` 输出单行紧凑 JSON（或 `--output outputs`），按 `SUCCEEDED(0)` / `FAILED|DELETED(1)` / `Timeout(124)` 返回退出码；`sofa events watch` 默认订阅 `sofa.control.event`（单游标覆盖全事件），支持 NDJSON 持续输出或 `--once` 命中退 `0` 触发下游管道脚本。

---

## 2. 阶段八微切片索引（`115a`–`121`，共 8 个切片）

| 编号 | 设计文档 | 核心交付物（单切片严格限制核心实现文件边界） | 前置依赖 |
| :--- | :--- | :--- | :--- |
| **`115a`** | [115a-caller-source-fencing-and-lineage-state.md](./115a-caller-source-fencing-and-lineage-state.md) | `internal/session` + `internal/worker/runner` + `internal/actor/{node,run}`：`CallerSource` 类型、`<mcp_agent_*>` 沙箱提示围栏、`OperatorActor` 血缘不丢失持久化及 `RunClient.SubmitTrapDecision` 客户端桩 | Stage 7（`112`） |
| **`115b`** | [115b-server-shared-ops-upload-ticket-and-quota.md](./115b-server-shared-ops-upload-ticket-and-quota.md) | `internal/server` + `internal/cli/server_cmd.go`：`Backend.SubmitTrapDecision` 全链路及测试桩接线、预分配 `run_id` 无状态单次上传票据、默认关闭的 MCP 保险丝与 `Cache-Control: no-cache` 直通回源 | `115a` |
| **`116`** | [116-mcp-streamable-http-resources-and-readonly-tools.md](./116-mcp-streamable-http-resources-and-readonly-tools.md) | `internal/mcpserver` + `internal/server`：挂载 `/mcp`（`isReservedPublicPrefix` + 全方法 `Origin` 校验）、4 项 Resources（含 `.zip` 大小门禁）与 7 个只读 Tools | `115b` |
| **`117`** | [117-mcp-control-plane-write-tools.md](./117-mcp-control-plane-write-tools.md) | `internal/mcpserver` + `internal/server`：11 个控制面写操作 Tools（票据签发、`fork`、完整 `diverge`、留言、4 类决策卡统一路由、跨作用域敏感变量 `-32024` 拦截与 `-32025` 保险丝映射） | `115b`, `116` |
| **`118`** | [118-mcp-event-journal-and-sep3415-poll-stream.md](./118-mcp-event-journal-and-sep3415-poll-stream.md) | `internal/actor/mcpjournal` + `internal/mcpserver` + `internal/server`：有界幂等 `MCPEventJournalActor("global")` + 内存读镜像、零 Actor 侵入状态差值采集（6 细粒度 + `sofa.control.event`）、标准 `SEP-3415` `events/list` / `poll` / `stream` | `116` |
| **`119`** | [119-sep3415-webhook-subscriptions-and-dispatcher.md](./119-sep3415-webhook-subscriptions-and-dispatcher.md) | `internal/mcpserver` + `internal/cli/server_cmd.go`：短 TTL 内存软状态订阅表、同步 `verification` 挑战握手、锁外连续水位 `MCPWebhookDispatcher`（Standard Webhooks 签名 + `gap` 信封）与动态端口安全拨号器 | `118` |
| **`120`** | [120-cli-mcp-stdio-bridge-and-local-authoring.md](./120-cli-mcp-stdio-bridge-and-local-authoring.md) | `internal/cli` + `internal/mcpserver`：`sofa mcp stdio` 双向透明桥接（`--server` / `SOFA_SERVER_ADDR`）与 `--local-authoring` 本地 `init`/`validate`/`plan`/`apply`（软链防逃逸 + 票据流式上传） | `117`, `118` |
| **`121`** | [121-cli-runs-wait-and-events-watch.md](./121-cli-runs-wait-and-events-watch.md) | `internal/cli`：`sofa runs wait`（`no-cache` Subscribe-Before-Snapshot、退出码 `0`/`1`/`124`、纯净 `outputs` JSON）与 `sofa events watch`（基于 `sofa.control.event` 的 `cursor` 续传 NDJSON 流及 `--once` 触发器） | `118` |
