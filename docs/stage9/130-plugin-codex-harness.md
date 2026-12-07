# 分片 130：同仓隔离孵化外部插件 `sofa-harness-codex`（Go + `codex app-server`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md)、[codex-and-claude-harness-plugins-design.md](./codex-and-claude-harness-plugins-design.md) 以及 [docs/harness-plugin-contract.md](../harness-plugin-contract.md)。
> **前置依赖**：无（与 `122`–`129` 及 `131` 完全正交，零主仓业务包修改）。

---

## 1. 目标与严格边界

本分片**只做一件事**：在完全独立的 Go 子模块 `plugins/sofa-harness-codex/`（模块名 `github.com/lonegunmanb/sofa-harness-codex`，`CGO_ENABLED=0`）中实现基于官方 `codex app-server`（JSON-RPC 2.0 over `stdio`）的 OpenAI Codex AgentHarness 插件与跨平台自包含打包器。

- **严禁触碰的文件**：本分片**严禁修改**根目录 `go.mod`、`internal/`、`scripts/install-local-plugins.go` 或其他插件目录！所有新建文件严格收敛在 `plugins/sofa-harness-codex/` 内（安装器与跨包 E2E 统一归属分片 `132`）。
- **核心能力要求**：
  1. 复用公开包 `github.com/lonegunmanb/sofa/pkg/harnessplugin` 完成 `AutoMTLS` 握手与 `PLUGIN_*` 环境变量擦除；
  2. 单一静态二进制同时承载 gRPC 插件主入口与 `--mcp-stdio-bridge` 回环宿主工具桥接子命令（容器内无需 Python/Node 即可暴露 `sofa_*` / `go_tool` / `external_tool`）；
  3. 严格执行 [codex-and-claude-harness-plugins-design.md](./codex-and-claude-harness-plugins-design.md) §2 的三级凭据与 **`runtime = "host"` 本机登录态独占门禁**（容器模式下无外部 `provider` 且无 API Key 时立即返回 `401 AUTHENTICATION`；`runtime = "host"` 下复用 `~/.codex/auth.json` 与系统 Keyring 并保持 `~/.codex/config.toml` 零写入污染）；
  4. 完整支持 `model_provider`（`type = "openai" | "azure"`，自定义 `base_url`、`wire_api`、自定义 `headers`、`api_key` / `bearer_token`）与 `[shell_environment_policy]` 子进程防泄密；
  5. 提供 `scripts/build-bundle.go`，支持下载缓存 `openai/codex` 官方静态二进制或通过 `-codexbin` / `-codexsrc` 编译注入离线确定性测试桩。

---

## 2. 精确目录与文件清单

```text
plugins/sofa-harness-codex/
├── go.mod                                      # module github.com/lonegunmanb/sofa-harness-codex (replace => ../..)
├── go.sum
├── cmd/
│   └── sofa-harness-codex/
│       └── main.go                             # 识别 --mcp-stdio-bridge 分支；默认调 harnessplugin.Serve(server.New())
├── internal/
│   ├── appserver/
│   │   ├── client.go                           # codex app-server NDJSON/JSON-RPC 2.0 双向客户端与审批/事件分发
│   │   ├── protocol.go                         # initialize, thread/start, thread/resume, turn/start, turn/interrupt 等结构体
│   │   └── client_test.go                      # 内存管道 / Fake 进程协议单测
│   ├── bridge/
│   │   ├── host_bridge.go                      # 127.0.0.1:0 随机端口 + 随机 Token 宿主工具回调服务端 & --mcp-stdio-bridge 客户端
│   │   ├── mcp_resource.go                     # ReadMCPResource 轻量 MCP stdio/http resources/read 客户端
│   │   └── bridge_test.go                      # Content-Length 与 NDJSON 双帧格式 MCP 桥接与鉴权单测
│   └── server/
│       ├── auth.go                             # 容器 vs Host 判定、野生环境变量剥离、三级凭据矩阵、TOML/CLI -c 参数生成
│       ├── errors.go                           # JSON-RPC / HTTP / stderr 错误到 ErrorCategory 的确定性归一化
│       ├── server.go                           # 7-RPC AgentHarnessServer 完整实现（会话管理、Skills 裁剪、钩子与流控）
│       └── server_test.go                      # 覆盖全部 7 个 RPC、凭据门禁、PreToolUse/PostToolUse、Abort/Resume 的 Tier 1 单测
└── scripts/
    ├── build-bundle.go                         # 跨平台打包器（支持 -os/-arch/-cache-dir/-cli-version/-codexbin/-codexsrc）
    └── testdata/
        └── fakecodex/
            └── main.go                         # 零外部依赖的确定性 codex app-server 协议桩（供单测与 132 容器联调复用）
```

---

## 3. 保姆级实现细则

### 3.1 自举入口与 CLI 探测（`cmd/sofa-harness-codex/main.go` + `resolveCLIPath`）
1. `main.go` 启动最前端检查 `len(os.Args) > 1 && os.Args[1] == "--mcp-stdio-bridge"`：若命中则直接运行 `bridge.RunMCPStdioBridge(os.Args[2:])` 并 `os.Exit`（**绝不进入 `go-plugin` 握手**）；否则调用 `harnessplugin.Serve(server.New())`。
2. `resolveCLIPath(optionsJSON []byte)` 探测底层 `codex` 可执行文件的固定优先级：
   - 优先级 1：`options.cli_path` 非空时校验该常规文件存在；
   - 优先级 2：插件自身所在目录下的同级 `bin/codex`（Windows 为 `bin\codex.exe`）；
   - 优先级 3：`exec.LookPath("codex")`（Windows 兼容 `codex.exe` / `codex.cmd`）；
   - 均未命中时返回明确错误 `"codex CLI executable not found; bundle bin/codex, install codex on PATH, or set harness options.cli_path"`。

### 3.2 环境净化、容器门禁与 `config.toml` / `-c` 生成（`internal/server/auth.go`）
1. **容器态检测 `detectContainerRuntime(execPath, sessionStoreDir string, opts map[string]any) bool`**：
   - 若 `opts["_test_runtime_mode"] == "container"` 返回 `true`，`== "host"` 返回 `false`；
   - 若 `filepath.ToSlash(execPath)` 以 `"/.sofa/harness/"` 开头，或 `filepath.ToSlash(sessionStoreDir)` 以 `"/.sofa/"` 开头，或 `os.Stat("/.sofa/harness")` 成功，返回 `true`；否则返回 `false`。
2. **野生凭据剥离 `scrubAmbientCodexEnv(environ []string) map[string]string`**：
   - 将输入环境变量转为键值表，大小写不敏感剔除：`OPENAI_API_KEY`、`OPENAI_BASE_URL`、`OPENAI_ORG_ID`、`OPENAI_PROJECT_ID`、`AZURE_OPENAI_API_KEY`、`CODEX_API_KEY`、`CODEX_HOME`、`SOFA_CODEX_PROVIDER_KEY`、`SOFA_MCP_BRIDGE_TOKEN`、`SOFA_HARNESS_PLUGIN` 及所有 `PLUGIN_*`；
   - 再叠加 `req.GetHarnessEnv()`。
3. **三级凭据与配置落地**：
   - **当 `req.GetProvider() != nil && strings.TrimSpace(req.GetProvider().GetType()) != ""`**：
     - 仅允许 `type` 为 `"openai"` 或 `"azure"`；传入 `"anthropic"` 等其他值立即返回 `ERROR_CATEGORY_UNSUPPORTED_CAPABILITY` (`http_status_code = 400`)；
     - 若 `opts["auth_mode"] == "host"`，返回 `ERROR_CATEGORY_UNSUPPORTED_CAPABILITY` (`400`, `"harness options.auth_mode=\"host\" cannot be combined with an explicit model_provider"`)；
     - 提取 `token := firstNonEmpty(provider.GetApiKey(), provider.GetBearerToken())`；若为空则返回 `ERROR_CATEGORY_AUTHENTICATION` (`401`, `"model_provider for codex harness requires api_key or bearer_token"`)；
     - 创建会话私有 `codexHome := filepath.Join(sessionStoreDir, "codex-home", sessionID)`（权限 `0700`），设 `childEnv["CODEX_HOME"] = codexHome`、`childEnv["SOFA_CODEX_PROVIDER_KEY"] = token`；
     - 校验 `provider.GetHeaders()` 所有键值不含 `\r` 或 `\n`（含则返 `400`），在 `codexHome/config.toml`（权限 `0600`，**严禁写入明文 `token`**）生成：
       - `model_provider = "sofa_provider"`
       - `[model_providers.sofa_provider]`：`name = "sofa"`、`base_url`（非空时写入）、`wire_api`（`provider.GetWireApi() == "completions"` 写 `"chat"`，其余默认 `"responses"`）；
       - 若 `provider.GetType() == "azure"` 且使用 `api_key`（非 `bearer_token`），配置 `env_http_headers = { "api-key" = "SOFA_CODEX_PROVIDER_KEY" }`；否则配置 `env_key = "SOFA_CODEX_PROVIDER_KEY"`；
       - 非空静态 `provider.GetHeaders()` 写入 `http_headers = { ... }`。
   - **当 `req.GetProvider() == nil` 且 `harness_env` 含 `OPENAI_API_KEY` / `CODEX_API_KEY` / `AZURE_OPENAI_API_KEY`**：
     - 同样隔离 `CODEX_HOME = filepath.Join(sessionStoreDir, "codex-home", sessionID)` (`0700`)，绝不触碰宿主机 `~/.codex`。
   - **当 `req.GetProvider() == nil` 且未提供上述任何密钥（本机免配模式）**：
     - 若 `isContainerRuntime == true`：**立即返回 `ERROR_CATEGORY_AUTHENTICATION` (`401`)**：
       `"codex harness requires model_provider or OPENAI_API_KEY in container sandboxes; host logged-in ~/.codex credentials are only supported when sandbox.runtime = \"host\""`；
     - 若 `isContainerRuntime == false`（即 `runtime = "host"`）：
       - 保持宿主机默认 `~/.codex`（若 `req.GetHarnessEnv()["CODEX_HOME"]` 显式指定则尊重该路径），前置检查凭据可用性：若 `<codexHome>/auth.json` 非空常规文件存在则直接通过；否则执行一次带 `3s` 超时的 `<cliPath> login status` 探测系统 Keyring 登录态，仍未登录则返回 `ERROR_CATEGORY_AUTHENTICATION` (`401`, `"no host Codex login found in ~/.codex or OS keyring; run 'codex login' on the host or configure model_provider"`)；
       - **严禁改写宿主机 `~/.codex/config.toml`**：所有会话级 MCP Server（含 `sofa` 桥接与 `req.GetMcpServers()`）及 `shell_environment_policy` 全部通过 `codex app-server -c key=value` 命令行覆盖参数注入！
4. **强制子进程防泄密（所有模式通用）**：
   - 始终注入 `shell_environment_policy.inherit = "core"`（`runtime = "host"` 下若需保留宿主机工具链 `PATH`/`GOPATH` 等，配置 `inherit = "all"` 配合严格 `exclude`）与 `shell_environment_policy.exclude = ["SOFA_CODEX_PROVIDER_KEY", "OPENAI_API_KEY", "AZURE_OPENAI_API_KEY", "CODEX_API_KEY", "SOFA_MCP_BRIDGE_TOKEN", "*_KEY", "*_TOKEN", "*_SECRET"]`，确保模型调用的 Shell 命令读不到任何凭据。

### 3.3 `codex app-server` 会话、钩子与流式事件闭环（`internal/appserver/` + `internal/server/server.go`）
1. **启动与握手**：
   - 拉起 `<cliPath> [overrideFlags...] app-server`，依次发送 `initialize`（`clientInfo: {name: "sofa-harness-codex", version: s.version}`, `capabilities: {experimentalApi: true}`）与通知 `initialized`。
2. **`OpenSession`（新建与恢复）**：
   - 启动 `127.0.0.1:0` 随机端口 `HostToolBridge`（持 128-bit 随机 `bridgeToken`），将 `sofa-harness-codex --mcp-stdio-bridge --port <port>` 注册为 `mcp_servers.sofa`；
   - 按 `020` 同款无符号链接规则过滤 `disabled_skills` 并组装技能说明与 `req.GetSystemPrompt()` 为 `developerInstructions`；
   - 权限映射：
     - `permission_mode == "read_only"` → `sandbox = "read-only"`, `approvalPolicy = "untrusted"`；
     - 其他（`"approve_all"`）→ `sandbox = "danger-full-access"`, `approvalPolicy = "untrusted"`；
   - 若 `req.GetResumeSessionId() != ""`：读取 `<session_store_directory>/<resume_id>.codex.json` 中的 `thread_id`（文件缺失立返 `ERROR_CATEGORY_SESSION_NOT_FOUND` `404`），调用 `thread/resume`；否则调用 `thread/start`，将返回的 `thread.id` 原子落盘至 `<session_store_directory>/<session_id>.codex.json`。
3. **`RunTurn` 双向流与防双重拦截门禁**：
   - 收到 `StartTurnRequest` 后调用 `turn/start`（传入 `threadId`, `input: [{type: "text", text: prompt}]`, `model`, `effort`）；
   - **审批回调 → `PreToolUseRequest`**：
     - 收到服务端请求 `item/commandExecution/requestApproval` 或 `item/fileChange/requestApproval` 时：
       - 若 `permission_mode == "read_only"` 或命中 `available_tools` / `excluded_tools` 禁用规则，直接回复 `{"decision": "decline"}`；
       - 否则向宿主机流发送 `PreToolUseRequest` 并等待 `PreToolUseDecision`：`allow == true` 回复 `{"decision": "accept"}`，`allow == false` 回复 `{"decision": "decline"}`（缓存 `deny_reason` 供必要时补充说明）。
   - **宿主工具调用 → `InvokeHostToolRequest`（零双重拦截）**：
     - `mcp_servers.sofa` 经 `HostToolBridge` 收到 `tools/call` 时，**直接发送 `InvokeHostToolRequest`** 等待 `InvokeHostToolResponse`，**绝不发送 `PreToolUseRequest` / `PostToolUseRequest`**；若 `codex` 通过 `item/tool/call` 触发 `host_tools` 同理直接走 `InvokeHostToolRequest`。
   - **流式事件与 `PostToolUseRequest`**：
     - `item/agentMessage/delta` → `SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA`（累加 `final_content`）；
     - `item/reasoning/summaryTextDelta` / `item/reasoning/textDelta` → `SESSION_EVENT_KIND_ASSISTANT_REASONING_DELTA`；
     - `item/commandExecution/outputDelta` → `SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT`；
     - `item/started`（非 `sofa` 宿主工具的命令/文件修改/外部 MCP 工具）→ `SESSION_EVENT_KIND_TOOL_EXECUTION_START`；
     - `item/completed`（非 `sofa` 宿主工具）→ 先发 `PostToolUseRequest(succeeded = status=="completed" && exitCode==0)` 等 `PostToolUseAck`，再发 `SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE`；
     - `thread/tokenUsage/updated` → `SESSION_EVENT_KIND_ASSISTANT_USAGE`；
     - `turn/completed` → 若 `turn.status == "failed"` 提取 `turn.error` 经 `classifyError` 填入 `TurnResult.Error`；否则发送 `SESSION_EVENT_KIND_SESSION_IDLE` 与 `TurnResult{TurnId, AssistantMessageId, FinalContent}` 正常结束流。
4. **`AbortTurn` 与 `ResumeSession`**：
   - `AbortTurn`：向 `app-server` 发送 `turn/interrupt` (`{threadId, turnId}`)，同时取消本轮挂起的 `pendingHooks` / `pendingTools` 等待通道；
   - `ResumeSession`：若底层 `app-server` 进程已退出则自动拉起新进程，调用 `thread/resume` 重连持久化的 `thread_id`。

### 3.4 跨平台自包含打包脚本（`scripts/build-bundle.go`）
- 参数完全对齐 `sofa-harness-copilot/scripts/build-bundle.go`：`-out`、`-os`（`linux|darwin|windows`，默认 `linux`）、`-arch`（`amd64|arm64`）、`-cache-dir`、`-cli-version`、`-codexbin`、`-codexsrc`；
- 默认从 `github.com/openai/codex/releases` 下载目标平台静态归档（`x86_64-unknown-linux-musl`、`aarch64-unknown-linux-musl`、`x86_64-apple-darwin`、`aarch64-apple-darwin`、`x86_64-pc-windows-msvc`、`aarch64-pc-windows-msvc`）缓存在 `<cache-dir>/codex-cli-<version>-<os>-<arch>/` 并复制到 `<out>/sofa-harness-codex/bin/codex[.exe]`；
- 传入 `-codexsrc`（如 `./scripts/testdata/fakecodex`）时直接交叉编译 Go 测试桩为 `bin/codex[.exe]`，实现 **100% 零外网依赖构建与测试**！

---

## 4. 必测 TDD Red → Green 用例清单与验收门禁

1. **`internal/server/auth_test.go`（凭据与 Host 隔离专项单测）**：
   - 容器模式下 `provider == nil` 且无 `OPENAI_API_KEY` → 必返 `ERROR_CATEGORY_AUTHENTICATION` (`401`)，即使临时目录伪造了 `~/.codex/auth.json` 也绝不读取；
   - `runtime = "host"` 模式下 `provider == nil` 且存在临时 `~/.codex/auth.json` → 成功放行、不覆盖 `~/.codex/config.toml`，且宿主机环境中混入的野生 `OPENAI_API_KEY` 被剥离；
   - `runtime = "host"` 模式下无 `auth.json` 且 `login status` 失败 → 精确返回 `401 AUTHENTICATION`；
   - `provider.type = "openai"` / `"azure"` + 自定义 `base_url` + `headers` → 生成 `0600` 隔离 `config.toml`（不含明文密钥）并通过 `SOFA_CODEX_PROVIDER_KEY` 注入；传入 `provider.type = "anthropic"` → 精确返回 `UNSUPPORTED_CAPABILITY` (`400`)；Header 含 `\r\n` → 拒绝报错。
2. **`internal/bridge/bridge_test.go`**：
   - 验证 `--mcp-stdio-bridge` 同时兼容 `Content-Length` 头帧与 NDJSON 行帧；错误 Token 被拒绝；`tools/call` 准确往返 `InvokeHostToolRequest/Response`；`ReadMCPResource` 正确读取测试 stdio/HTTP MCP 资源。
3. **`internal/server/server_test.go`（驱动编译出的 `testdata/fakecodex` 真实子进程）**：
   - 完整跑通 `GetCapabilities`、`OpenSession`、`RunTurn`（思考增量 + 文本增量 + Shell 输出增量 + `requestApproval` 触发 `PreToolUse` 放行与拒绝 + 失败命令触发 `PostToolUse(succeeded=false)` + `sofa_checkpoint` 走 `InvokeHostTool` 零双重拦截）、`AbortTurn`（`turn/interrupt`）、`ResumeSession`（跨进程重启恢复 `thread_id`）及 `429`/`401`/`403`/上下文超限错误分类。

### 本切片独立验收命令

```powershell
Push-Location plugins/sofa-harness-codex
gofmt -s -w .
go vet ./...
go test ./... -count=1
Pop-Location
```
