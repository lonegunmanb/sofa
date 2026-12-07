# sofa `codex` 与 `claude` 外部 AgentHarness 插件总体架构与安全规格书

## 1. 架构目标与设计边界

本规格书作为阶段九（Stage 9）**Track B（多模型外部 Harness 插件扩展轨道，切片 `130`–`132`）** 的上位架构真源，在不修改 `proto/sofa/harness/v1/harness.proto` 既有 7-RPC 协议、不向 `sofa` 主仓 `internal/` 引入任何厂商 SDK 依赖或硬编码特例的前提下，新增两款与 `sofa-harness-copilot`、`sofa-harness-agy` 完全同构的外部插件：

1. **`sofa-harness-codex`（纯 Go 插件 + 官方静态 Rust `codex` 二进制，`codex app-server` JSON-RPC 2.0 驱动）**：
   - 原生支持正交 `model_provider`（`type = "openai" | "azure"`，支持自定义 `endpoint`、`wire_api = "responses" | "completions"`、自定义 `headers`、`api_key` / `bearer_token`）及 `harness.env_refs`；
   - 在 **`sandbox.runtime = "host"`** 且未配置外部 `model_provider` / API Key 时，直接无缝复用宿主机 `codex login` 已登录的 `~/.codex/auth.json` 与操作系统凭据库（Keyring），并保留 OAuth `refresh_token` 自动轮换能力。
2. **`sofa-harness-claude`（Python `grpc.aio` 插件 + 官方 `claude-agent-sdk` `ClaudeSDKClient` 及 Wheel 内置原生 `claude` CLI）**：
   - 原生支持正交 `model_provider`（`type = "anthropic"`，支持兼容 Anthropic `/v1/messages` 协议的任意自定义 `endpoint` → `ANTHROPIC_BASE_URL`、`api_key` → `ANTHROPIC_API_KEY`、`bearer_token` → `ANTHROPIC_AUTH_TOKEN`、自定义 `headers` → `ANTHROPIC_CUSTOM_HEADERS`）及 `harness.env_refs`；
   - 在 **`sandbox.runtime = "host"`** 且未配置外部 `model_provider` / API Key / Auth Token 时，直接复用宿主机 `claude auth login` 已登录的 `~/.claude/.credentials.json` 与系统钥匙串凭据。

---

## 2. 凭据路由与 `runtime = "host"` 硬隔离契约（NON-NEGOTIABLE）

> **[!IMPORTANT] 核心安全红线：本机免配登录态严格仅限 `sandbox.runtime = "host"`**
> - 容器沙箱（`podman` / `docker` / `nerdctl` / `kirk`）**严禁**挂载宿主机的 `~/.codex` 或 `~/.claude` 目录；
> - 即使自定义基础容器镜像内残留了 `/root/.codex` 或 `/root/.claude`，插件在容器模式下也**必须强制重定向隔离配置目录**，绝不读取容器镜像自带的野生凭据；
> - 容器模式下若既未绑定 `model_provider`，也未通过 `harness.env_refs` 传入有效 API Key / Token，`OpenSession` **必须在本地毫秒级立即拒绝并返回 `ERROR_CATEGORY_AUTHENTICATION` (`http_status_code = 401`)**，明确提示本机登录凭据仅限 `sandbox.runtime = "host"` 使用。

### 2.1 容器态 vs 宿主态判定准则（零主仓改动）

插件进程在 `OpenSession` 中按以下确定性规则判定 `isContainerRuntime`：
1. 若 `harness_options` 显式包含仅限单测使用的内部覆盖字段 `_test_runtime_mode`（`"container"` | `"host"`），在单元测试中优先采用；
2. 否则，当插件自身可执行文件路径（`os.Executable()` / `sys.argv[0]`）位于 `"/.sofa/harness/"` 前缀下，或 `OpenSessionRequest.session_store_directory` 以 `"/.sofa/"` 开头，或容器挂载锚点 `"/.sofa/harness"` 存在时，判定 `isContainerRuntime = true`；
3. 其余经 `NewHostSubprocessOpener` 在宿主机直接拉起的进程判定 `isContainerRuntime = false`（即 `sandbox.runtime = "host"`）。

### 2.2 环境净化（防宿主机野生环境变量静默串号计费）

在 `runtime = "host"` 下，`NewHostSubprocessOpener` 传入的 `SanitizeHostBaseEnv(os.Environ())` 会保留宿主机的常规环境变量。若开发者宿主机 Shell 中恰好残留了全局 `OPENAI_API_KEY` 或 `ANTHROPIC_API_KEY`，直接继承会导致：
- 本想在 `model_provider = null` 下走本机 ChatGPT Plus/Pro 或 Claude订阅 OAuth，却被静默劫持为按量 API Key 计费；
- 或残留的 `OPENAI_BASE_URL` / `ANTHROPIC_BASE_URL` 污染目标网关地址。

因此，**两款插件在构造子进程环境 `childEnv` 时，第一步必须从继承的 `os.Environ()` 中无条件剥离以下模型凭据与路由变量**（大小写不敏感匹配）：
- `sofa-harness-codex` 必剥离：`OPENAI_API_KEY`、`OPENAI_BASE_URL`、`OPENAI_ORG_ID`、`OPENAI_PROJECT_ID`、`AZURE_OPENAI_API_KEY`、`CODEX_API_KEY`、`CODEX_HOME`、`SOFA_CODEX_PROVIDER_KEY`、`SOFA_MCP_BRIDGE_TOKEN`；
- `sofa-harness-claude` 必剥离：`ANTHROPIC_API_KEY`、`ANTHROPIC_AUTH_TOKEN`、`ANTHROPIC_BASE_URL`、`ANTHROPIC_CUSTOM_HEADERS`、`CLAUDE_CONFIG_DIR`、`CLAUDE_CODE_USE_BEDROCK`、`CLAUDE_CODE_USE_VERTEX`、`CLAUDE_CODE_USE_FOUNDRY`、`CLAUDE_CODE_OAUTH_TOKEN`。

剥离完毕后，**仅叠加来自 `OpenSessionRequest.harness_env`（对应 HCL `harness.env_refs`）与 `OpenSessionRequest.provider`（对应 HCL `model_provider`）的显式受控键值**。

### 2.3 三级凭据决策矩阵（`provider` > `harness_env` > `host_login`）

| 优先级 | 触发条件 | 容器模式 (`isContainerRuntime == true`) | 宿主直跑模式 (`runtime = "host"`) |
| :---: | :--- | :--- | :--- |
| **P1：正交 `model_provider`** | `req.provider != nil` 且 `type != ""` | 1. 校验 `type` 是否在 `supported_provider_types` 内（否则返 `UNSUPPORTED_CAPABILITY` `400`）；<br/>2. 校验 `api_key` 或 `bearer_token` 非空（否则返 `AUTHENTICATION` `401`）；<br/>3. 强制使用 `<session_store_directory>` 下隔离的 `CODEX_HOME` / `CLAUDE_CONFIG_DIR` | 与容器模式**完全一致**：同样强制隔离 `CODEX_HOME` / `CLAUDE_CONFIG_DIR`，确保显式 `model_provider` 100% 独立路由，绝不读取或改写本机 `~/.codex` / `~/.claude` |
| **P2：`harness.env_refs` 显式密钥** | `req.provider == nil`，且 `req.harness_env` 含有效密钥（Codex：`OPENAI_API_KEY` / `CODEX_API_KEY` / `AZURE_OPENAI_API_KEY`；Claude：`ANTHROPIC_API_KEY` / `ANTHROPIC_AUTH_TOKEN` / `CLAUDE_CODE_OAUTH_TOKEN`） | 强制使用 `<session_store_directory>` 下隔离的 `CODEX_HOME` / `CLAUDE_CONFIG_DIR`，注入 `harness_env` 键值 | 强制使用 `<session_store_directory>` 下隔离的 `CODEX_HOME` / `CLAUDE_CONFIG_DIR`，注入 `harness_env` 键值 |
| **P3：本机已登录凭据（Host Login）** | `req.provider == nil` 且 `req.harness_env` 未传任何上述密钥（或 `options.auth_mode == "host"`） | **立即拒绝**：返回 `OpenSessionResponse{Error: AUTHENTICATION (401)}`，提示本机免配凭据仅限 `sandbox.runtime = "host"` | **放行复用本机登录态**：<br/>• **Codex**：保持宿主机默认 `~/.codex`（支持 `auth.json` 与系统 Keyring 及 OAuth `refresh_token` 原地轮换），前置校验凭据存在（否则返 `401`），所有会话配置均通过命令行 `-c` 内存覆盖下发，**零修改 `~/.codex/config.toml`**；<br/>• **Claude**：保持宿主机默认 `~/.claude` 与系统钥匙串（支持 `claude auth login` OAuth 刷新），同时固定 `setting_sources=[]` 屏蔽全局杂散 `CLAUDE.md`/Hooks 干扰，前置校验凭据存在（否则返 `401`） |

> **[!WARNING] `options.auth_mode` 冲突硬校验**：
> 若用户在 `harness.options` 中显式设置 `auth_mode = "host"`，却同时绑定了非空 `model_provider` 或处于容器沙箱中，`OpenSession` 必须直接返回 `ERROR_CATEGORY_AUTHENTICATION` (`401`) 或 `ERROR_CATEGORY_UNSUPPORTED_CAPABILITY` (`400`)，禁止静默忽略用户配置。

---

## 3. 双插件与 `harness.proto` 7-RPC 完整映射对照表

| 协议能力点 | `sofa-harness-codex`（Go + `codex app-server`） | `sofa-harness-claude`（Python + `claude-agent-sdk`） |
| :--- | :--- | :--- |
| **模块与目录** | `plugins/sofa-harness-codex`（独立 Go Module `github.com/lonegunmanb/sofa-harness-codex`，`CGO_ENABLED=0`） | `plugins/sofa-harness-claude`（独立 Python 工程 `sofa-harness-claude`，`uv` 打包） |
| **`GetCapabilities`** | `harness_name = "codex"`<br/>`supported_provider_types = ["openai", "azure"]`<br/>`supports_session_resume = true`<br/>`supports_mcp_servers = true`<br/>`supports_mcp_resources = true`<br/>`supports_skills = true` | `harness_name = "claude"`<br/>`supported_provider_types = ["anthropic"]`<br/>`supports_session_resume = true`<br/>`supports_mcp_servers = true`<br/>`supports_mcp_resources = true`<br/>`supports_skills = true` |
| **底层通信与长连接** | 每个会话持有常驻子进程 `codex app-server`（NDJSON / JSON-RPC 2.0 over `stdio`）：`initialize` → `initialized` → `thread/start`（或 `thread/resume`） | 每个会话持有常驻 `ClaudeSDKClient(options=ClaudeAgentOptions(...))`（底层驱动 Wheel 内置或本机 `claude` 原生二进制流式控制通道） |
| **自定义 Endpoint 与 Auth** | 映射为隔离 `config.toml`（或 `-c`）中的 `[model_providers.sofa_provider]`：<br/>• `base_url = provider.base_url`<br/>• `wire_api = "responses"`（默认；`"completions"` 映射为 `"chat"`）<br/>• `env_key = "SOFA_CODEX_PROVIDER_KEY"`（承接 `api_key` 或 `bearer_token`，密钥绝不落盘进 `config.toml`）<br/>• `http_headers = provider.headers`（校验禁含 `\r\n`；`azure` 且用 `api_key` 时支持 `api-key` 头或 `env_http_headers`） | 映射至 `ClaudeAgentOptions.env`（隔离 `CLAUDE_CONFIG_DIR`）：<br/>• `provider.base_url` → `ANTHROPIC_BASE_URL`（去除末尾 `/`）<br/>• `provider.api_key` → `ANTHROPIC_API_KEY`（若 `options.auth_header == "bearer"` 则改注 `ANTHROPIC_AUTH_TOKEN`）<br/>• `provider.bearer_token` → `ANTHROPIC_AUTH_TOKEN`<br/>• `provider.headers` → `ANTHROPIC_CUSTOM_HEADERS`（校验键值禁含 `\r`/`\n` 防 Header 注入） |
| **Shell 工具防泄密隔离** | 强制注入 `-c 'shell_environment_policy.inherit="core"'` 与 `-c 'shell_environment_policy.exclude=["SOFA_CODEX_PROVIDER_KEY","OPENAI_API_KEY","AZURE_OPENAI_API_KEY","CODEX_API_KEY","SOFA_MCP_BRIDGE_TOKEN","*_KEY","*_TOKEN","*_SECRET"]'`，使模型执行的 Shell 子进程零密钥暴露 | `handshake.py` 握手后立即清空 `PLUGIN_*`/`SOFA_HARNESS_PLUGIN`；子进程 `env` 经白名单净化并在隔离 `CLAUDE_CONFIG_DIR/settings.json` 中通过本地 `0700` `apiKeyHelper` 脚本按需吐出 `api_key`（纯 `ANTHROPIC_API_KEY` 场景下连 `ClaudeSDKClient` 环境变量都无需常驻明文 Key！） |
| **`host_tools` 宿主机工具桥接** | 同一静态二进制自举：`sofa-harness-codex --mcp-stdio-bridge --port <ephemeral_port>` 注册为 `mcp_servers.sofa`，通过 `127.0.0.1` 随机端口 + 一次性随机 Token 回调当前 `RunTurn` 的 `InvokeHostToolRequest`；同时兼容 `item/tool/call` 动态工具回调 | 使用 `create_sdk_mcp_server(name="sofa", version="0.1.0", tools=[...])` 注册进程内异步工具（Claude 侧工具名为 `mcp__sofa__<name>`，加入 `allowed_tools` 免弹窗；回调宿主机时还原为原始未加前缀的 `<name>`） |
| **`permission_mode` 映射** | • `"read_only"`（QC）：`sandbox = "read-only"` + `approvalPolicy = "untrusted"`，对一切 `commandExecution` / `fileChange` 审批请求直接返回 `{"decision": "decline"}`<br/>• `"approve_all"`（Work）：`sandbox = "danger-full-access"`（由 `sofa` 外层容器/Host 快照门禁兜底，避免无特权容器内嵌套 `bwrap` 失败）+ `approvalPolicy = "untrusted"`（强制所有命令与改文件走 `requestApproval` 触发 `PreToolUse`！） | **严禁使用 `bypassPermissions`**（避免容器内 `uid == 0` root 启动被 Claude CLI 拒跑，且避免 `allowed_tools` 失效）！<br/>统一使用 `permission_mode = "default"` + `can_use_tool` 放行回调 + 链首全量 `PreToolUse` Hook：<br/>• `"read_only"` 下 `disallowed_tools` 禁用 `Write`/`Edit`/`MultiEdit`/`NotebookEdit`/`Bash` 并在 `PreToolUse` 二次硬拦截；<br/>• `"approve_all"` 下经 `PreToolUse` 向宿主机问询决策 |
| **`PreToolUse` / `PostToolUse`（防双重拦截）** | • 凡属于 `mcp_servers.sofa`（`server == "sofa"` 或名字命中 `host_tools`）的工具跳过 Hook，仅走 `InvokeHostToolRequest`；<br/>• 其余工具在 `item/*/requestApproval`（或非 `sofa` `mcpToolCall`）发 `PreToolUseRequest`，`allow=false` 返 `decline`；在 `item/completed` 发 `PostToolUseRequest(succeeded=...)` | • 凡 `tool_name` 以 `"mcp__sofa__"` 开头或属于 `host_tools` 的调用在 Hook 中直接返回 `{}` 跳过，仅由进程内 `@tool` 触发 `InvokeHostToolRequest`；<br/>• 其余内置/外部 MCP 工具在 `PreToolUse` 发 `PreToolUseRequest`（支持 `deny_reason`、`modified_arguments_json` → `updatedInput`、`additional_context` → `additionalContext`），在 `PostToolUse` / `PostToolUseFailure` 发 `PostToolUseRequest` |
| **流式事件与 Token 统计** | • `item/agentMessage/delta` → `ASSISTANT_MESSAGE_DELTA`<br/>• `item/reasoning/summaryTextDelta` / `textDelta` → `ASSISTANT_REASONING_DELTA`<br/>• `item/commandExecution/outputDelta` → `TOOL_SHELL_OUTPUT`<br/>• `item/started` / `item/completed` → `TOOL_EXECUTION_START` / `COMPLETE`<br/>• `thread/tokenUsage/updated` → `ASSISTANT_USAGE` | 启用 `include_partial_messages = True`：<br/>• `StreamEvent` (`text_delta` / `thinking_delta` / `input_json_delta`) → `ASSISTANT_MESSAGE_DELTA` / `ASSISTANT_REASONING_DELTA` / `ASSISTANT_TOOL_CALL_DELTA`<br/>• `ToolUseBlock` / Hook → `TOOL_EXECUTION_START` / `COMPLETE`<br/>• `ResultMessage.usage` → `ASSISTANT_USAGE` |
| **`AbortTurn` & `ResumeSession`** | • `AbortTurn`：发送 `turn/interrupt` (`{threadId, turnId}`) 并唤醒挂起的宿主回调通道；<br/>• `ResumeSession` / `resume_session_id`：在 `<session_store_directory>/<sofa_session_id>.codex.json` 持久化 `{"thread_id": "..."}`，调用 `thread/resume` | • `AbortTurn`：调用 `await client.interrupt()` 并取消当前轮次挂起的 `Future`；<br/>• `ResumeSession` / `resume_session_id`：在 `<session_store_directory>/<sofa_session_id>.claude.json` 持久化 `{"claude_session_id": "..."}`，以 `ClaudeAgentOptions(resume=...)` 重连（不存在则返 `SESSION_NOT_FOUND`） |
| **`ReadMCPResource`** | 插件内置轻量 Go MCP Client（复用 `stdio` / `http` 配置）直接向目标 `server_name` 发起 `resources/read` 并映射 `MCPResourceContent` | 插件内置轻量异步 MCP Client（支持 `stdio` 与 `http` 传输）向目标 `server_name` 发起 `resources/read` 并映射 `MCPResourceContent` |

---

## 4. 全量目录与切片边界总表（`130`–`132`）

严格遵循 `AGENTS.md` §2 反巨石拆分原则，将 Track B 拆分为 **3 个职责正交、可独立编译测试并独立提交推送的微切片**：

| 切片 | 核心目录 / 文件范围 | 语言 / 模块 | 前置依赖 | 核心交付物 |
| :---: | :--- | :--- | :---: | :--- |
| **`130`** | `plugins/sofa-harness-codex/**` | Go (`github.com/lonegunmanb/sofa-harness-codex`) | 无（与 `122`–`129`、`131` 完全正交） | `codex app-server` 客户端、自举 `--mcp-stdio-bridge`、7-RPC 服务端、`runtime = "host"` vs 容器凭据门禁、静态 `codex` 打包脚本与全离线 `go test ./...` |
| **`131`** | `plugins/sofa-harness-claude/**` | Python (`sofa-harness-claude`, `uv`) | 无（与 `122`–`129`、`130` 完全正交） | `AutoMTLS` DER 握手、`ClaudeSDKClient` 适配器、`mcp__sofa__*` 进程内桥接、root 安全 `PreToolUse`+`can_use_tool` 门禁、`runtime = "host"` vs 容器凭据门禁、`uv` 自包含 Linux 打包脚本与全离线 `pytest` |
| **`132`** | `scripts/install-local-plugins.go`<br/>`internal/worker/runner/{codex,claude}_plugin_integration_test.go`<br/>`docs/{hcl-contract,harness-plugin-contract}.md` | Go 主仓脚本 + Tier 2 联调 + 契约文档 | `130`, `131` | 四插件统一安装器（支持 `-only copilot\|agy\|codex\|claude` 与 `-host`）、容器与 Host 双模式真实端到端集成测试（含容器无凭据 `401` 拒绝与 Host 本机凭据放行断言）及契约文档对齐 |

---

## 5. HCL 声明范式示例（零语法变更，直接复用现有 `harness` 与 `model_provider`）

### 5.1 `runtime = "host"` 下复用本机已登录的 Codex 凭据（`model_provider = null`）

```hcl
sandbox "local_host" {
  runtime = "host"
}

harness "codex" {
  # 省略 source/version 走本地 <plugin_dir>/sofa-harness-codex/<os>_<arch>/
}

worker "implement" {
  upstream       = source.repo
  model          = "gpt-5.4"
  model_provider = null # 显式豁免外部 provider，在 runtime = "host" 下直接复用本机 ~/.codex 登录态
  prompt         = "Implement the requested fix and create a checkpoint."
}
```

### 5.2 使用 API Key + 自定义 Anthropic 兼容 Endpoint 驱动 `claude`（容器与 Host 通用）

```hcl
model_provider "anthropic_gateway" {
  type        = "anthropic"
  endpoint    = var.anthropic_base_url # 例如 "https://api.minimaxi.com/anthropic" 或企业网关
  api_key_ref = "ANTHROPIC_API_KEY"    # 若网关要求 Authorization: Bearer，可改用 bearer_token_ref
  headers = {
    "X-Client-App" = "sofa"
  }
}

harness "claude" {}

worker "implement" {
  upstream       = source.repo
  harness        = harness.claude
  model_provider = model_provider.anthropic_gateway
  model          = "claude-sonnet-4-6"
  prompt         = "Implement the feature and pass gatekeeper tests."
}
```
