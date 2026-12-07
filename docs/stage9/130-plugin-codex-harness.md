# 分片 130：同仓隔离孵化外部插件 `sofa-harness-codex`（Go + `codex app-server`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md)、[codex-and-claude-harness-plugins-design.md](./codex-and-claude-harness-plugins-design.md) 以及 [docs/harness-plugin-contract.md](../harness-plugin-contract.md)。
> **前置依赖**：无（与 `122`–`129` 及 `131` 完全正交，零主仓业务包修改）。

---

## 1. 目标与严格边界

本分片**只做一件事**：在完全独立的 Go 子模块 `plugins/sofa-harness-codex/`（模块名 `github.com/lonegunmanb/sofa-harness-codex`，`CGO_ENABLED=0`）中实现基于官方 `codex app-server`（JSON-RPC 2.0 over `stdio`）的 OpenAI Codex AgentHarness 插件与带版本/SHA-256 锁定的跨平台自包含打包器。

- **严禁触碰的文件**：本分片**严禁修改**根目录 `go.mod`、`internal/`、`scripts/install-local-plugins.go` 或其他插件目录！所有新建文件严格收敛在 `plugins/sofa-harness-codex/` 内（安装器、主仓 `gates.go` 微调与跨包 E2E 统一归属分片 `132`）。
- **核心能力要求**：
  1. 复用公开包 `github.com/lonegunmanb/sofa/pkg/harnessplugin` 完成 `AutoMTLS` 握手与 `PLUGIN_*` 环境变量擦除，并提供插件侧本地凭据/Token 脱敏器（擦除 `stderr` 与 `ErrorDetail.message`）；
  2. 单一静态二进制同时承载 gRPC 插件主入口、`--mcp-stdio-bridge`（按独立 `--server <name>` 命名空间桥接 `sofa` 宿主工具与外部 `mcp_servers`）与 `--hook-bridge`（承接 P1/P2 `hooks.json` 的 `PreToolUse`/`PostToolUse`）；
  3. 严格执行顶层 `options.auth_mode` 冲突预检、三级凭据矩阵与 **`runtime = "host"` 原生 `CODEX_HOME` Keyring 保活 + 只读 `config.toml` 反污染门禁**；
  4. 仅支持 `wire_api` 为 `""` 或 `"responses"`（传入已移除的 `"completions"` 立返 `400 UNSUPPORTED_CAPABILITY`），强制 `shell_environment_policy.exclude` 且严禁 `-c` 命令行出现任何敏感值；
  5. `scripts/build-bundle.go` 锁定经过协议验证的 `defaultCodexCLIVersion` 与 6 平台静态归档 SHA-256 摘要表，并支持 `-codexbin` / `-codexsrc` 离线确定性测试桩编译。

---

## 2. 精确目录与文件清单

```text
plugins/sofa-harness-codex/
├── go.mod                                      # module github.com/lonegunmanb/sofa-harness-codex (replace => ../..)
├── go.sum
├── cmd/
│   └── sofa-harness-codex/
│       └── main.go                             # 分发 --mcp-stdio-bridge / --hook-bridge；默认调 harnessplugin.Serve
├── internal/
│   ├── appserver/
│   │   ├── client.go                           # codex app-server JSON-RPC 2.0 双向客户端、已知/未知服务端请求全兜底
│   │   ├── protocol.go                         # initialize, thread/start, thread/resume, turn/start, turn/interrupt 等结构体
│   │   └── client_test.go                      # 服务端请求兜底（elicitation/permissions/-32601）与流式解析单测
│   ├── bridge/
│   │   ├── host_bridge.go                      # Unix 0700 UDS / Windows 127.0.0.1:0 多 Server 命名空间桥接与 Hook 回调器
│   │   ├── upstream_mcp.go                     # 外部 stdio/http MCP 客户端连接池（同时供外部工具转发与 ReadMCPResource 复用）
│   │   └── bridge_test.go                      # 多 Server 同名工具隔离、PreToolUse 拒绝回传、ConstantTimeCompare 鉴权单测
│   └── server/
│       ├── auth.go                             # 容器检测注入、auth_mode 顶层预检、P3 config.toml 只读扫描、TOML/-c 生成
│       ├── scrub.go                            # 插件侧本地凭据字面量 + Bearer/sk-* 模式脱敏器
│       ├── errors.go                           # JSON-RPC / HTTP / stderr 错误到 ErrorCategory 的确定性归一化
│       ├── server.go                           # 7-RPC AgentHarnessServer 完整实现（会话、模型优先级、沙箱、钩子与流控）
│       └── server_test.go                      # 覆盖 7 个 RPC、全部安全门禁、钩子去重、Abort/Resume 的离线单测
└── scripts/
    ├── build-bundle.go                         # 锁定 defaultCodexCLIVersion + SHA-256 表的打包器（含 -codexbin/-codexsrc）
    └── testdata/
        └── fakecodex/
            └── main.go                         # 零外网依赖的确定性 codex app-server 协议桩（供单测与 132 联调复用）
```

---

## 3. 保姆级实现细则

### 3.1 自举多模式入口、CLI 探测与统一模型优先级
1. `main.go` 启动最前端检查子命令开关（命中时直接执行对应桥接逻辑并退出，**绝不进入 `go-plugin` 握手**）：
   - `os.Args[1] == "--mcp-stdio-bridge"` → `bridge.RunMCPStdioBridge(os.Args[2:])`（参数：`--addr <uds_or_tcp> --server <srv_name>`，从环境变量 `SOFA_MCP_BRIDGE_TOKEN` 读取鉴权令牌）；
   - `os.Args[1] == "--hook-bridge"` → `bridge.RunHookBridge(os.Args[2:])`（参数：`--addr <uds_or_tcp> --event <PreToolUse|PostToolUse>`，从 `stdin` 读 Codex Hook JSON、向 `stdout` 输出决策 JSON）。
2. `resolveCLIPath` 按 `options.cli_path` → 插件同目录 `bin/codex[.exe]` → `exec.LookPath("codex")` 顺序解析常规文件（拒绝符号链接）。
3. **统一模型 ID 优先级（对齐主仓 `worker_runner.go:594`）**：
   - 发往 `codex app-server` 的有效模型名固定按 **`wireModel := firstNonEmpty(req.GetProvider().GetWireModel(), req.GetModel(), req.GetProfile())`** 计算，确保切换 `model_provider = null` 前后 `model` 与 `profile` 语义不反转。

### 3.2 容器检测、顶层 `auth_mode` 预检与 P1/P2/P3 配置生成（`internal/server/auth.go`）
1. **容器态检测（严禁读 `harness.options`！）**：
   - 默认检测器 `defaultIsContainer(execPath, sessionStoreDir string) bool`：仅当 `filepath.ToSlash(execPath)` 以 `"/.sofa/harness/"` 开头、`filepath.ToSlash(sessionStoreDir)` 以 `"/.sofa/"` 开头、或 `os.Stat("/.sofa/harness")` 成功时返回 `true`；
   - 单测仅允许通过 `server.WithContainerDetector(fn)` 构造器 `Option` 覆盖，**严禁从 `harness_options_json` 解析任何 `_test_runtime_mode` 字段**！
2. **顶层 `options.auth_mode` 预检（先于 P1/P2/P3 执行）**：
   - 校验 `authMode := strings.ToLower(strings.TrimSpace(strOpt(opts, "auth_mode")))` 仅允许 `""`、`"auto"`、`"host"`，其余值立即返回 `ERROR_CATEGORY_UNSUPPORTED_CAPABILITY` (`400`)；
   - 若 `authMode == "host"`：
     - `isContainerRuntime == true` → **立即返回 `ERROR_CATEGORY_AUTHENTICATION` (`401`)**；
     - `hasProvider(req)` **或** `hasExplicitCodexEnvKey(req.GetHarnessEnv())`（含 `OPENAI_API_KEY`、`CODEX_API_KEY`、`AZURE_OPENAI_API_KEY`）→ **立即返回 `ERROR_CATEGORY_UNSUPPORTED_CAPABILITY` (`400`)**，禁止在 P2 静默忽略！
3. **野生环境变量剥离 `scrubAmbientCodexEnv`**：
   - 从 `os.Environ()` 大小写不敏感剥离 `OPENAI_API_KEY`、`OPENAI_BASE_URL`、`OPENAI_ORG_ID`、`OPENAI_PROJECT_ID`、`AZURE_OPENAI_API_KEY`、`CODEX_API_KEY`、`CODEX_HOME`、`SOFA_CODEX_PROVIDER_KEY`、`SOFA_MCP_BRIDGE_TOKEN`、`SOFA_HARNESS_PLUGIN` 及 `PLUGIN_*`，再合并 `req.GetHarnessEnv()`。
4. **三级凭据与防污染细则**：
   - **P1（`req.GetProvider() != nil && type != ""`）**：
     - `type` 仅允许 `"openai"` 或 `"azure"`（其余返 `400 UNSUPPORTED_CAPABILITY`）；
     - **`wire_api` 硬校验**：上游 Codex 已移除 `"chat"`，仅允许 `provider.GetWireApi()` 为 `""` 或 `"responses"`；若传入 `"completions"` 或其他非空值，**立即返回 `ERROR_CATEGORY_UNSUPPORTED_CAPABILITY` (`400`, `"codex harness only supports wire_api = \"responses\"; \"completions\" is unsupported upstream"`)**；
     - 校验 `token := firstNonEmpty(provider.GetApiKey(), provider.GetBearerToken())` 非空（否则返 `401 AUTHENTICATION`），校验 `provider.GetHeaders()` 键值不含 `\r`/`\n`（否则返 `400`）；
     - 创建会话私有 `codexHome := filepath.Join(sessionStoreDir, "codex-home", sessionID)` (`0700`)，设 `childEnv["CODEX_HOME"] = codexHome`、`childEnv["SOFA_CODEX_PROVIDER_KEY"] = token`；
     - 写入 `0600` `codexHome/config.toml`（**绝不写入明文密钥，且严禁写入已废弃的顶层 `approval_policy = "untrusted"`**）：配置 `model_provider = "sofa_provider"`、`[model_providers.sofa_provider]`（`wire_api = "responses"`、`base_url`、`azure`+`api_key` 用 `env_http_headers = {"api-key" = "SOFA_CODEX_PROVIDER_KEY"}` 否则 `env_key = "SOFA_CODEX_PROVIDER_KEY"`，自定义头通过 `childEnv["SOFA_CODEX_HDR_<N>"]` + `env_http_headers` 引用）、`[features] hooks = true`（注意使用新键名 `hooks` 而非旧名 `codex_hooks`）及 `[projects."<cwd>"] trust_level = "trusted"`（仅信任当前隔离 `CODEX_HOME/hooks.json` 钩子）。
   - **P2（`provider == nil` 且 `harness_env` 含 `OPENAI_API_KEY` / `CODEX_API_KEY` / `AZURE_OPENAI_API_KEY`）**：
     - 同样使用会话隔离 `codexHome := filepath.Join(sessionStoreDir, "codex-home", sessionID)` (`0700`)，写入隔离 `config.toml` 与受控 `hooks.json`。
   - **P3（`provider == nil` 且无显式密钥 —— `runtime = "host"` 本机免配模式）**：
     - `isContainerRuntime == true` → 立即返回 `401 AUTHENTICATION`；
     - **`runtime = "host"` 下严禁重定向 `CODEX_HOME`**：`openai/codex`（`codex-rs/login/src/auth/storage.rs`）以规范化 `CODEX_HOME` 路径的 SHA-256 前 16 位作为系统 Keyring 账户键，改写 `CODEX_HOME` 会导致 Keyring 凭据 100% 丢失且跨进程回写 `auth.json` 有覆盖竞态。必须保留宿主机原 `codexHome`（默认 `~/.codex`，或 `harness_env["CODEX_HOME"]`）；
     - 前置探测 `<codexHome>/auth.json` 存在或 `3s` 超时 `<cliPath> login status` 成功（否则返 `401 AUTHENTICATION`）；若 `auth.json` 可读，提取其中的 Token 字符串注册进会话插件侧 `Scrubber`；
     - **只读扫描 `<codexHome>/config.toml` 阻断野生污染（零磁盘改写）**：Go 插件启动子进程前只读解析 `<codexHome>/config.toml` 中已存在的 `mcp_servers` 子表键名集合，对每个野生 `<existing>` 生成 `-c mcp_servers.<existing>.enabled=false`，并固定叠加：
       - `-c model_provider="openai"`（覆盖用户可能配置的第三方默认 provider）；
       - `-c features.hooks=false`（禁用宿主机全局 `~/.codex/hooks.json`）；
       - `-c 'projects."<cwd>".trust_level="untrusted"'`（阻止加载被测工作区仓库内可能携带的 `.codex/config.toml` 或 `.codex/hooks.json`！）。
5. **命令行零敏感值与 `shell_environment_policy`（全模式强制）**：
   - **严禁在 `codex app-server -c ...` 命令行参数中拼入任何 Token、API Key 或敏感 Header 值**（防宿主机 `ps aux` / `/proc/<pid>/cmdline` 泄露）！
   - `SOFA_MCP_BRIDGE_TOKEN` 通过 `childEnv` 注入，在 `-c` 中仅声明变量名白名单 `mcp_servers.<name>.env_vars=["SOFA_MCP_BRIDGE_TOKEN"]`；
   - 统一注入 `shell_environment_policy.inherit`（容器 `"core"`，Host `"all"` 保留编译工具链 `PATH`）与 `shell_environment_policy.exclude = ["SOFA_CODEX_PROVIDER_KEY", "OPENAI_API_KEY", "AZURE_OPENAI_API_KEY", "CODEX_API_KEY", "SOFA_MCP_BRIDGE_TOKEN", "SOFA_CODEX_HDR_*", "*_KEY", "*_TOKEN", "*_SECRET"]`。

### 3.3 多命名空间 MCP 桥接、沙箱策略与 JSON-RPC 闭环（`internal/bridge/` + `internal/appserver/` + `internal/server/`）
1. **保持独立 Server 命名空间的 `HostToolBridge`**：
   - 若 `req.GetMcpServers()` 中存在 `name == "sofa"`，在 `OpenSession` 直接返回 `400` 拒绝命名冲突；
   - 每个会话在插件内启动单一本地监听器（Linux/macOS 优先绑定 `0700` 临时目录下的 Unix Domain Socket；Windows 绑定 `127.0.0.1:0` TCP，并使用 `crypto/subtle.ConstantTimeCompare` 校验 `SOFA_MCP_BRIDGE_TOKEN`）；
   - 向 `codex app-server` 分别按原始名称注册：
     - `mcp_servers.sofa` → 执行 `<selfExe> --mcp-stdio-bridge --addr <addr> --server sofa`：收到 `tools/call` 直接转 `InvokeHostToolRequest`（**零双重拦截**，顺带消费并附着会话待投递的 `pendingFeedback`）；
     - 每个外部 `srv`（`req.GetMcpServers()`）→ 在 Go 插件进程内建立真实上游 `stdio`/`http` MCP 连接（外部 HTTP Bearer Token 与 stdio `env` **仅驻留 Go 插件内存/直连子进程，绝不上 `codex` `-c` 命令行**！），向 `codex` 注册 `mcp_servers.<srv.Name>` → `<selfExe> --mcp-stdio-bridge --addr <addr> --server <srv.Name>`：
       - 收到 `tools/call` 时，在 Go 插件内依次校验 `permission_mode == "read_only"`、`srv.Tools`、`available_tools`/`excluded_tools`，随后发送 `PreToolUseRequest`；
       - 若 `decision.Allow == false`：**不发 `PostToolUseRequest`**，直接向 `codex` 返回 MCP 结果 `{isError: true, content: [{type: "text", text: joinFeedback(decision.DenyReason, decision.AdditionalContext)}]}`！
       - 若 `decision.Allow == true`：应用非空 `decision.ModifiedArgumentsJson` 调用真实上游 MCP，执行完毕发送 `PostToolUseRequest(succeeded = !upstreamIsError)`，并在返回文本末尾附着非空 `decision.AdditionalContext`；
     - `ReadMCPResource` 直接复用同一 `upstream_mcp` 连接池调用 `resources/read`。
2. **区分容器与 Host 的沙箱参数与 JSON-RPC `approvalPolicy`**：
   - **`approvalPolicy = "untrusted"` 仅作为 `app-server` JSON-RPC `thread/start` 与 `turn/start` 的字段传入**，绝不写进 `config.toml`；
   - `sandbox` 取值：
     - `permission_mode == "read_only"`（QC）：`sandbox = "read-only"`，对一切 `commandExecution` / `fileChange` 审批一律回复 `{"decision": "decline"}`；
     - `permission_mode != "read_only"` 且 `isContainerRuntime == true`：`sandbox = "danger-full-access"`；
     - `permission_mode != "read_only"` 且 `isContainerRuntime == false`（Host Work）：默认采用 **`sandbox = "workspace-write"`**，并通过 `-c` 配置 `sandbox_workspace_write.writable_roots` 显式包含 `working_directory`、`<working_directory>/.sofa/artifacts` 以及会话专属缓存目录 `<sessionStoreDir>/tmp-cache`（若 `childEnv` 未显式设置 `TMPDIR`/`TEMP`/`TMP`/`GOCACHE` 则指向该目录，确保宿主机 `go test` 等工具链写缓存不报错）；仅当 `options.host_sandbox_mode == "danger-full-access"` 时才降级为 `"danger-full-access"`（未知枚举值返 `400`）。
3. **内置工具钩子去重、服务端请求全兜底与 `PostToolUse` 精确判定**：
   - P1/P2 下通过隔离 `CODEX_HOME/hooks.json`（`--hook-bridge`）拦截内置工具并直接回传 `deny_reason` / `updatedInput` / `additionalContext`，用 `seenPreToolCallIDs` 与 `requestApproval` 去重；P3 下 `requestApproval` 拒绝时将非空 `deny_reason` / `additional_context` 推入 `pendingFeedback`（在下一次 `sofa`/MCP 工具调用返回或轮次结果中必定送达）；
   - **服务端带 `id` 请求全兜底（严防挂起）**：
     - `mcpServer/elicitation/request` → 必须回复 `{"action": "decline", "content": null}`（不可回 `{}`）；
     - `item/permissions/requestApproval` → 回复拒绝权限扩展；
     - `item/tool/requestUserInput` → 回复空答案/取消；
     - `account/chatgptAuthTokens/refresh` → 回复 JSON-RPC 错误触发标准鉴权失败；
     - 其余任何未知带非空 `id` 的服务端请求 → 立即回复 JSON-RPC `-32601 Method not found`；
   - **`PostToolUse` 判定规则**：凡在 `PreToolUse` / `requestApproval` 被拒绝的调用记录入 `declinedItemIDs`，在 `item/completed` 时**跳过不发 `PostToolUseRequest`**；其余非 `sofa` 内置调用按类型判定：`commandExecution` 为 `status == "completed" && exitCode != nil && *exitCode == 0`，`fileChange` 为 `status == "completed" && errMsg == ""`。

### 3.4 锁定版本与 SHA-256 的打包器（`scripts/build-bundle.go`）
- 在源码常量中固定锁定经协议验证的 `defaultCodexCLIVersion`（如 `"rust-v0.118.0"` 或实测冻结 tag）及 `linux/darwin/windows` ⨯ `amd64/arm64` 共 6 个官方静态归档的精确 **SHA-256 校验和表**（严禁未指定版本时调 GitHub `releases/latest` API 防 403 限流与上游破坏性变更）；
- 解压归档强制套 `io.LimitReader`（单文件上限 `256 MiB`）并校验 SHA-256 一致；显式传 `-cli-version` 覆盖默认版本时要求同时传 `-cli-sha256`；传 `-codexbin` 或 `-codexsrc`（如 `./scripts/testdata/fakecodex`）时完全离线构建。

---

## 4. 必测 TDD Red → Green 用例清单与验收门禁

1. **`internal/server/auth_test.go` & `scrub_test.go`**：
   - 验证 `harness.options` 传入 `{"_test_runtime_mode": "host"}` 在容器检测器下**完全无效**，仍返回 `401 AUTHENTICATION`；
   - 验证 `options.auth_mode = "host"` 在容器下返 `401`，在 Host 下与 `provider` **或** `harness_env["OPENAI_API_KEY"]`（P2）共存均返 `400 UNSUPPORTED_CAPABILITY`；
   - 验证 `provider.wire_api = "completions"` 立即返回 `400 UNSUPPORTED_CAPABILITY`；验证模型名严格按 `provider.wire_model > model > profile` 取值；
   - 验证 P3（`runtime = "host"`）**保持原 `CODEX_HOME` 不变**，只读解析模拟 `<codexHome>/config.toml` 中的 `[mcp_servers.personal_db]` 并自动生成 `-c mcp_servers.personal_db.enabled=false`、`-c model_provider="openai"`、`-c features.hooks=false`、`-c 'projects."<cwd>".trust_level="untrusted"'`，且命令行参数中不含任何 Token 字面量；
   - 验证 `Scrubber` 精确擦除模拟 `auth.json` Token、`Bearer eyJ...` 与 `sk-...`。
2. **`internal/bridge/bridge_test.go` & `internal/appserver/client_test.go`**：
   - 验证 `mcp_servers.sofa` 与两个包含同名工具 `query` 的外部 `mcp_servers.{alpha,beta}` 命名空间完全隔离；外部 MCP 在 `PreToolUse` `allow=false` 时直接向模型返回含 `deny_reason` + `additional_context` 的 `isError: true` 且不发 `PostToolUse`；
   - 验证 `mcpServer/elicitation/request` 精确回复 `{"action":"decline","content":null}`、未知带 `id` 请求回复 `-32601` 不挂起；验证 `fileChange`（无 `exitCode`）成功时 `PostToolUse(succeeded=true)`。
3. **`internal/server/server_test.go`（驱动编译的 `testdata/fakecodex` 真实子进程）**：
   - 完整覆盖 7 个 RPC、Host `workspace-write` 沙箱 `writable_roots`、容器 `danger-full-access`、QC `read-only`、`AbortTurn` (`turn/interrupt`) 与 `ResumeSession`。

### 本切片独立验收命令

```powershell
Push-Location plugins/sofa-harness-codex
gofmt -s -w .
go vet ./...
go test ./... -count=1
Pop-Location
```
