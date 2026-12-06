# 分片 120：CLI `sofa mcp stdio` 远端双向桥接与 `--local-authoring` 本地离线编译直传

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [mcp-and-sep3415-events-design.md](./mcp-and-sep3415-events-design.md) §1.2、§3.3。

## 1. 目标与边界

为桌面 IDE Coding Agent 提供 `sofa mcp stdio` 子命令，在不破坏远端 `sofa server` 零裸 `.sofa.hcl` 编译契约的前提下，打通桌面 `stdio` 桥接与本地离线打包直传闭环：

1. **远端 `/mcp` 双向透明桥接（默认模式 `sofa mcp stdio`）**：
   - 在 `internal/cli/command.go` 挂载一级子命令 `sofa mcp`（含 `stdio` 子命令），严格复用 `internal/cli/client.go` 的 `bindClientFlags`（标准参数 **`--server`** / 环境变量 **`SOFA_SERVER_ADDR`**，默认 `http://127.0.0.1:8080`；以及 **`--token`** / **`SOFA_API_TOKEN`**）；
   - 在本地 `stdin`/`stdout` 建立 `mcp.StdioTransport`，透明转发远端 `/mcp` 的全部 Resources、Tools 及 `SEP-3415` 请求与通知帧（保留 `_meta["io.modelcontextprotocol/subscriptionId"]` 支持单 `stdout` 多流复用），并将桌面客户端握手的 `clientInfo.name` 透传至远端会话。
2. **`--local-authoring` 惰性远端连接、工作区软链围栏与 4 个本地工具**：
   - 未开启 `--local-authoring` 时，启动阶段连接远端 `/mcp` 失败立即报错退出；开启 `--local-authoring` 时，远端连接采用**按需惰性/非致命降级**（远端未启动时仍正常完成本地 `initialize` 并暴露前 3 个纯本地工具，仅在调用远端工具或 `sofa_local_apply` 时按需建连报错）；
   - 新增 `--workspace-root`（默认 `opts.WorkingDir`）：所有本地工具涉及的 `dir`、`target_path`、`out_path`、`var_files` 均须经 `filepath.Abs` + **`filepath.EvalSymlinks`**（对尚不存在的目标文件校验其父目录真实路径）确认位于 `workspaceRoot` 之内，阻断 `..` 与软链接目录穿越；
   - 叠加注册 4 个本地工具：
     1. `sofa_local_init(dir?)`：复用本机项目初始化逻辑拉取模块并生成 `<dir>/.sofa/plugins.lock.json`；
     2. `sofa_local_validate(dir?, var_files?, vars?)`：若 `<dir>/.sofa` 已存在则直接打开，否则自动在 `os.MkdirTemp` 临时状态目录执行与 `apply_cmd.go` 同构的无副作用初始化后运行 `golden` 语法、类型、变量 `validation` 与 DAG 无环校验，返回结构化诊断；
     3. `sofa_local_plan(dir?, out_path?, var_files?, vars?)`：同上处理 `.sofa` 状态目录，离线编译生成 `.sofaplan` 归档包并返回 `{plan_path, plan_sha256, node_count}`；
     4. `sofa_local_apply(target_path?, namespace?, var_files?, vars?)`：**单一确定上传路径**——若 `target_path` 为目录则先打包至临时 `.sofaplan` 文件，随后通过远端 MCP 会话调用 `sofa_mint_plan_upload(namespace)` 拿到单次票据 `upload_url` 与预分配 `run_id`，用 `os.Open` 流式 HTTP POST 直传二进制文件至 `upload_url`（严禁整包读入内存，也严禁旁路调 `POST /api/v1/runs`），返回 `{run_id, namespace, status}`。
3. **`stdout` 纯净 JSON-RPC 帧隔离**：
   - 运行 `sofa mcp stdio` 期间，内部调用任何 `planner` / `plan` / `harness` 辅助函数时一律注入 `io.Discard` 或内存 `bytes.Buffer`（仅诊断写 `stderr`），保证 `stdout` 零非协议字节污染。

**前置依赖**：`117`, `118`。

---

## 2. 涉及包与文件清单（3 个生产文件 + 1 个测试文件）

| 层级 | 文件路径 | 操作类型 | 核心职责 |
| :--- | :--- | :--- | :--- |
| Stdio 双向桥接器 | `internal/mcpserver/stdio_bridge.go` | Create | 本地 `stdio` 与远端 `/mcp` 双向会话桥接、`clientInfo.name` 透传、`SEP-3415` 通知透传与惰性远端连接合成 |
| CLI 命令与本地工具 | `internal/cli/mcp_cmd.go`、`internal/cli/command.go` | Create / Modify | `sofa mcp stdio` 命令、`bindClientFlags` 绑定、`EvalSymlinks` 围栏及 4 个 `sofa_local_*` 工具实现 |
| 单元测试 | `internal/cli/mcp_cmd_test.go` | Create | 覆盖远端透明桥接、纯离线 `--local-authoring`（未初始化 `.sofa` 自动校验打包）、票据流式上传、软链越界拦截与 `stdout` 帧纯净度 |

---

## 3. 强制实现不变量（NON-NEGOTIABLE）

1. **统一 CLI 连接参数**：必须使用 `bindClientFlags`（`--server` / `SOFA_SERVER_ADDR`），不得引入与之冲突的 `--server-url` 参数。
2. **禁止重造 `golden` 评估管线**：`sofa_local_validate` 与 `sofa_local_plan` 必须直接调用 `internal/planner` 与 `internal/plan` 既有打包/校验入口，遵守 `AGENTS.md` §5 规则。
3. **默认不暴露本地文件系统**：未传 `--local-authoring` 时，`tools/list` 严禁出现任何 `sofa_local_*` 工具。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`TestCLIMCPStdio_RemoteBridgePreservesClientNameAndStreamsEvents`**：通过内存管道运行 `sofa mcp stdio --server <httptest_url>`，验证：① 默认不含 `sofa_local_*`；② 桌面端 `clientInfo.name = "claude-code"` 经桥接写入看板留言后落盘 `Source.ClientName == "claude-code"`；③ 并发打开两条 `events/stream` 收到带各自 `_meta.subscriptionId` 的实时通知，且 `stdout` 全程每行均为合法 JSON-RPC JSON。
2. **`TestCLIMCPStdio_LocalAuthoringOfflineValidatePlanTicketApplyAndSymlinkGuard`**：在未启动远端服务时开启 `--local-authoring` 对未执行过 `sofa init` 的裸 `.sofa.hcl` 目录调用 `sofa_local_validate` 与 `sofa_local_plan` 断言成功；启动 `httptest` 远端后调用 `sofa_local_apply` 断言走上传票据创建 `CreatedBy.Kind == "mcp"`、`MCPLineageDepth == 1` 的 Run；在工作区内创建指向外部临时目录的软链接并调用 `sofa_local_plan` 断言被 `EvalSymlinks` 围栏拒绝。
