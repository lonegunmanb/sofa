# 分片 245：打样迁移一（Go 代表）— `sofa-harness-codex` 彻底解耦 `sofa` 根模块并切换为无状态传声筒

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [stateless-plugin-and-verified-turn-gate-design.md](./stateless-plugin-and-verified-turn-gate-design.md)。
> **所属阶段**：阶段 D（首批打样迁移 — `codex` 与 `claude` 独立化无状态改造）
> **前置依赖**：`240`、`244`。
> **工作量预算**：`C=3, B=2, L=3 (≈3.1k LOC，净删 >400 行旧锁代码), S=3, G=0 => SWU=11`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  将 `plugins/sofa-harness-codex` 改造为随时可独立拆仓的零 `sofa` 依赖 Go 插件，并全面切换至 `nib/sdk/go` 的无状态传声筒架构：
  1. **解耦 `go.mod` 与去 `"sofa"` 硬编码**：
     - 更新 `plugins/sofa-harness-codex/go.mod`：删除 `require github.com/lonegunmanb/sofa`，改为仅依赖极简独立模块 `nib/sdk/go`；
     - 将 `config.go`、`bridge/hook.go`、`server/bridge.go`、`server/env.go` 中硬编码的 `[mcp_servers.sofa]`、`mcp__sofa__`、`SOFA_CODEX_*`、`SOFA_MCP_BRIDGE_TOKEN` 全面替换为动态 `OpenSessionRequest.host_tool_namespace`（经 `nib/sdk/go.HostToolNamespace` 解析，默认 `"nib_host"`）与中性变量名 `CODEX_BRIDGE_*`（顺带修复用户自定义名为 `"sofa"` 的外部 MCP Server 在 `config.go:145` 被静默丢弃的缺陷）；
  2. **彻底清零本地工具记账与手写等待锁**：从 `server.go` 删除 `approvedTools`、`itemAlias`、`hookPosted`、`hookDeclined`、`postPending`、`postToolExchange`、`waitForPendingPosts`、`bindItem`、`resolveCompletionReservation`、`releaseUnstartedApprovedTools`、`closeOutstandingToolCalls` 等全部本地关联表；
  3. **接入 `TurnForwarder` + 三段式跨进程因果 `Flush` + `BuiltinTools` 清单**：
     - 注册 `PreFlushHook` 执行 **① `appserver.Client` 轻量 JSON-RPC stdout 栅栏请求（与 `item/completed` 共享同一 stdout 管道，物理冲刷内核缓冲） -> ② `s.noteSync` 队列排空 -> ③ 双 `PipeChannel` 排空 -> `FlushAck`**；
     - 钩子与事件流 `arguments_json` 统一经同一会话脱敏器脱敏；仅在主线程 `item/started(type == "reasoning" | "agentMessage")` 发出 `MODEL_STEP_STARTED`；在 `GetCapabilities` 注册 Codex 全量工具清单（仅 `shell`/`apply_patch`/`web_search`/`mcp__*` 置 `expects_stream_start = true`，`write_stdin` 置 `false`）。
- **严禁触碰的禁区**：
  - `plugins/sofa-harness-codex/go.mod` 严禁残留任何对 `github.com/lonegunmanb/sofa` 根模块的依赖（铁律 3）；
  - 严禁破坏 `CODEX_HOME` Host Keyring 隔离与原生 `thread/fork` `overrideArgs` 零覆写契约；
  - `fakecodex` 混沌剧本扩展与 `nib harness verify` 全链路压测留待 `246` 闭环。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `plugins/sofa-harness-codex/go.mod`、`go.sum` | 移除 `sofa` 根模块依赖，改为引用极简 `nib/sdk/go` 子模块 |
| Modify | `plugins/sofa-harness-codex/cmd/sofa-harness-codex/main.go`、`plugins/sofa-harness-codex/internal/serverproto/proto.go` | 切换导入至 `nib/sdk/go` 与 `harnessv2` |
| Modify | `plugins/sofa-harness-codex/internal/server/config.go`、`plugins/sofa-harness-codex/internal/server/env.go` | 动态 `host_tool_namespace`（解除 `"sofa"` 冲突）、`CODEX_BRIDGE_*` 与 `CapabilitiesBuilder` 工具表（含 `expects_stream_start`） |
| Modify | `plugins/sofa-harness-codex/internal/bridge/hook.go`、`plugins/sofa-harness-codex/internal/bridge/mcp.go`、`plugins/sofa-harness-codex/internal/server/bridge.go` | 动态宿主命名空间防双重拦截、钩子参数统一脱敏并原样转发至 `TurnForwarder` |
| Modify | `plugins/sofa-harness-codex/internal/appserver/client.go`、`plugins/sofa-harness-codex/internal/server/tool_observability.go` | 提供 `FlushStdoutFence(ctx)` JSON-RPC 往返方法；无状态 `STREAM` 原始事件输出（含 `webSearch.Query`） |
| Modify | `plugins/sofa-harness-codex/internal/server/server.go`、`plugins/sofa-harness-codex/internal/server/server_test.go` | 删除全部旧记账锁表，接入 `TurnForwarder` + 双 `PipeChannel` + 三段式 `PreFlushHook` 与主线程 `MODEL_STEP_STARTED` |

---

## 3. 核心契约与验收标准

1. **物理拆仓就绪验证**：在 `plugins/sofa-harness-codex` 下执行 `go list -m all`，确认依赖中**不包含** `github.com/lonegunmanb/sofa` 根模块；配置名为 `"sofa"` 的外部用户 MCP Server 不再被过滤丢弃。
2. **`write_stdin` 防误杀与统一脱敏验证**：`server_test.go` 断言 `write_stdin` 在 `BuiltinTools` 中 `ExpectsStreamStart == false`，且 `HOOK` 与 `STREAM` 发出的包含敏感令牌的 `arguments_json` 脱敏结果字节一致。
3. **质量门禁**：所有修改函数 `funlen <= 80`、`gocognit <= 30`；`plugins/sofa-harness-codex` 与仓库根目录 `go test -race ./...` 及 `go run ./scripts/check-go-quality.go` 全绿。
