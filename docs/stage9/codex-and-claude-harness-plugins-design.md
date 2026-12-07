# sofa `codex` 与 `claude` 外部 AgentHarness 插件总体架构与安全规格书

## 1. 架构目标与设计边界

本规格书作为阶段九（Stage 9）**Track B（多模型外部 Harness 插件扩展轨道，切片 `130`–`132`）** 的上位架构真源，在不修改 `proto/sofa/harness/v1/harness.proto` 既有 7-RPC 协议、不触碰控制面 Actor（`internal/actor/*`）的前提下，新增两款与 `sofa-harness-copilot`、`sofa-harness-agy` 完全同构的外部插件（仅在切片 `132` 对 `internal/session/gates.go` 的只读工具名匹配做 3 行大小写不敏感归一化）：

1. **`sofa-harness-codex`（纯 Go 插件 + 官方静态 Rust `codex` 二进制，`codex app-server` JSON-RPC 2.0 驱动）**：
   - 原生支持正交 `model_provider`（`type = "openai" | "azure"`，支持自定义 `endpoint`、`wire_api = "responses"`、自定义 `headers`、`api_key` / `bearer_token`）及 `harness.env_refs`；
   - 在 **`sandbox.runtime = "host"`** 且未配置外部 `model_provider` / API Key 时，保持宿主机原 `CODEX_HOME`（确保基于 `CODEX_HOME` 路径哈希派生的系统 Keyring 键与 `~/.codex/auth.json` OAuth `refresh_token` 轮换 100% 正常工作），同时通过启动前只读扫描 `config.toml` 生成增量 `-c` 覆盖，彻底屏蔽宿主机野生 MCP / Hooks / 自定义 Provider 与工作区 `.codex/` 污染。
2. **`sofa-harness-claude`（Python `grpc.aio` 插件 + 官方 `claude-agent-sdk` `ClaudeSDKClient` 及 Wheel 内置原生 `claude` CLI）**：
   - 原生支持正交 `model_provider`（`type = "anthropic"`，支持兼容 Anthropic `/v1/messages` 协议的任意自定义 `endpoint`、`api_key`、`bearer_token`、自定义 `headers`）及 `harness.env_refs`，并通过**插件进程内 `127.0.0.1:0` 内存态 HTTP 反向代理**动态注入鉴权头，使 `claude` CLI 及其派生的 `Bash` 子进程全程零真实密钥驻留；
   - 在 **`sandbox.runtime = "host"`** 且未配置外部 `model_provider` / API Key / Auth Token 时，直接复用宿主机 `claude auth login` 已登录的 `~/.claude/.credentials.json` 与系统钥匙串凭据，同时强制阻断 `claude.ai` 云端 MCP Connectors 与自动记忆写入。

---

## 2. 凭据路由与 `runtime = "host"` 硬隔离契约（NON-NEGOTIABLE）

> **[!IMPORTANT] 核心安全红线：本机免配登录态严格仅限 `sandbox.runtime = "host"`**
> - 容器沙箱（`podman` / `docker` / `nerdctl` / `kirk`）**严禁**挂载宿主机的 `~/.codex` 或 `~/.claude` 目录；
> - 即使自定义基础容器镜像内残留了 `/root/.codex` 或 `/root/.claude`，插件在容器模式下也**必须强制重定向会话隔离配置目录**，绝不读取容器镜像自带的野生凭据；
> - 容器模式下若既未绑定 `model_provider`，也未通过 `harness.env_refs` 传入有效 API Key / Token，`OpenSession` **必须在本地毫秒级立即拒绝并返回 `ERROR_CATEGORY_AUTHENTICATION` (`http_status_code = 401`)**，明确提示本机登录凭据仅限 `sandbox.runtime = "host"` 使用。

### 2.1 容器态 vs 宿主态判定准则（严禁暴露在 `harness.options` JSON 中）

插件进程在 `OpenSession` 中按以下确定性物理信号判定 `isContainerRuntime`：
1. 当插件自身可执行文件路径（`os.Executable()` / `sys.argv[0]`）位于 `"/.sofa/harness/"` 前缀下，或 `OpenSessionRequest.session_store_directory` 以 `"/.sofa/"` 开头，或容器挂载锚点 `"/.sofa/harness"` 存在时，判定 `isContainerRuntime = true`；
2. 其余经 `NewHostSubprocessOpener` 在宿主机直接拉起的进程判定 `isContainerRuntime = false`（即 `sandbox.runtime = "host"`）。
3. **安全铁律（防 HCL 配置击穿容器门禁）**：**严禁**从用户可控的 `OpenSessionRequest.harness_options_json` 读取任何诸如 `_test_runtime_mode` 的运行时伪造开关！单元测试一律通过 Go `Server` 构造器 `Option`（如 `WithContainerDetector(func(...) bool)`）或 Python 后端类构造参数（如 `is_container_fn`）在代码层依赖注入。

### 2.2 环境净化（防宿主机野生环境变量静默串号计费）

在 `runtime = "host"` 下，`NewHostSubprocessOpener` 传入的 `SanitizeHostBaseEnv(os.Environ())` 会保留宿主机常规环境变量。为防止宿主机 Shell 残留的全局密钥静默劫持订阅 OAuth 或串改网关地址，**两款插件在构造子进程环境 `childEnv` 时，第一步必须从继承的 `os.Environ()` 中无条件剥离以下模型凭据与路由变量**（大小写不敏感匹配）：
- `sofa-harness-codex` 必剥离：`OPENAI_API_KEY`、`OPENAI_BASE_URL`、`OPENAI_ORG_ID`、`OPENAI_PROJECT_ID`、`AZURE_OPENAI_API_KEY`、`CODEX_API_KEY`、`CODEX_HOME`、`SOFA_CODEX_PROVIDER_KEY`、`SOFA_MCP_BRIDGE_TOKEN`；
- `sofa-harness-claude` 必剥离：`ANTHROPIC_API_KEY`、`ANTHROPIC_AUTH_TOKEN`、`ANTHROPIC_BASE_URL`、`ANTHROPIC_CUSTOM_HEADERS`、`CLAUDE_CONFIG_DIR`、`CLAUDE_CODE_USE_BEDROCK`、`CLAUDE_CODE_USE_VERTEX`、`CLAUDE_CODE_USE_FOUNDRY`、`CLAUDE_CODE_OAUTH_TOKEN`。

剥离完毕后，仅按下方 §2.3 规则注入受控键值。

### 2.3 顶层 `options.auth_mode` 冲突预检与三级凭据决策矩阵

在进入 P1/P2/P3 分支**之前**，`OpenSession` 必须最先执行顶层 `options.auth_mode` 预检：
1. 允许的 `options.auth_mode` 枚举值为 `""` / `"auto"`（默认）或 `"host"`（未知取值立即返回 `ERROR_CATEGORY_UNSUPPORTED_CAPABILITY` `400`）；
2. 若 `options.auth_mode == "host"`：
   - 当 `isContainerRuntime == true` 时，**立即返回 `ERROR_CATEGORY_AUTHENTICATION` (`401`)**（容器内严禁请求本机凭据）；
   - 当 `req.provider != nil`（且 `type != ""`）**或** `req.harness_env` 携带任何显式模型密钥（Codex：`OPENAI_API_KEY`/`CODEX_API_KEY`/`AZURE_OPENAI_API_KEY`；Claude：`ANTHROPIC_API_KEY`/`ANTHROPIC_AUTH_TOKEN`/`CLAUDE_CODE_OAUTH_TOKEN`）时，**立即返回 `ERROR_CATEGORY_UNSUPPORTED_CAPABILITY` (`400`)**，严禁在 P1 或 P2 分支静默忽略 `auth_mode = "host"`！

通过顶层预检后，严格按 **`provider` (P1) > `harness_env` (P2) > `host_login` (P3)** 路由：

| 优先级 | 触发条件 | 容器模式 (`isContainerRuntime == true`) | 宿主直跑模式 (`runtime = "host"`) |
| :---: | :--- | :--- | :--- |
| **P1：正交 `model_provider`** | `req.provider != nil` 且 `type != ""` | 1. 校验 `type` 在 `supported_provider_types` 内（否则返 `UNSUPPORTED_CAPABILITY` `400`）；<br/>2. 校验 `api_key` 或 `bearer_token` 非空（否则返 `AUTHENTICATION` `401`）；<br/>3. 强制使用 `<session_store_directory>` 下隔离的 `CODEX_HOME` / `CLAUDE_CONFIG_DIR` | 与容器模式**完全一致**：强制隔离 `CODEX_HOME` / `CLAUDE_CONFIG_DIR`，确保显式 `model_provider` 100% 独立路由，绝不读取或改写本机 `~/.codex` / `~/.claude` |
| **P2：`harness.env_refs` 显式密钥** | `req.provider == nil`，且 `req.harness_env` 含有效模型密钥 | 强制使用 `<session_store_directory>` 下隔离的 `CODEX_HOME` / `CLAUDE_CONFIG_DIR`，按零泄密通道注入密钥 | 强制使用 `<session_store_directory>` 下隔离的 `CODEX_HOME` / `CLAUDE_CONFIG_DIR`，按零泄密通道注入密钥 |
| **P3：本机已登录凭据（Host Login）** | `req.provider == nil` 且 `req.harness_env` 未传任何模型密钥 | **立即拒绝**：返回 `OpenSessionResponse{Error: AUTHENTICATION (401)}`，提示本机免配凭据仅限 `sandbox.runtime = "host"` | **放行复用本机登录态（严格防野生配置污染）**：<br/>• **Codex**：**不可重定向 `CODEX_HOME`**（因 `openai/codex` 系统 Keyring 键依赖规范化 `CODEX_HOME` 路径的 SHA-256 前缀），前置校验凭据存在（否则返 `401`），启动前只读解析 `<codexHome>/config.toml` 生成 `-c mcp_servers.<existing>.enabled=false` 逐个禁用野生 MCP，并叠加 `-c model_provider="openai"`、`-c features.hooks=false`、`-c 'projects."<cwd>".trust_level="untrusted"'`，**零修改 `~/.codex/config.toml`**；<br/>• **Claude**：保持默认 `~/.claude` 与系统钥匙串，前置校验凭据存在（否则返 `401`），固定 `setting_sources=[]` + `strict_mcp_config=True` + `CLAUDE_CODE_DISABLE_AUTO_MEMORY="1"` + `ENABLE_CLAUDEAI_MCP_SERVERS="false"` |

### 2.4 统一模型标识优先级与本机凭据插件侧自脱敏

1. **统一模型 ID 优先级（对齐主仓 `worker_runner.go:594`）**：
   - 主仓 `MaterializeProviderConfig` 将 `worker.model` 填入 `Provider.WireModel`、将 `effectiveModelID(model, profile)` 填入 `Provider.ModelId`；
   - 因此两款插件发往底层协议线路的模型名统一按 **`firstNonEmpty(provider.wire_model, req.model, req.profile)`** 取值，杜绝 `model_provider` 切换 `null` 时发生 `model` 与 `profile` 反转。
2. **插件侧自脱敏（修补 `SecretRedactor` 盲区）**：
   - 主仓 `internal/redact.Redactor` 仅替换宿主机已知的精确密钥字面量，无法感知 P3 模式下 `~/.codex/auth.json` 或 `~/.claude/.credentials.json` 中的本机 OAuth Token；
   - 两款插件在向宿主机转发子进程 `stderr` 摘要与构造 `ErrorDetail.message` 前，**必须执行插件侧脱敏**：若本地凭据文件可读则将其中的 Token 值加入精确替换表，并统一擦除 `Bearer eyJ[A-Za-z0-9._-]+`、`sk-ant-[A-Za-z0-9_-]+`、`sk-[A-Za-z0-9_-]{16,}` 模式为 `[redacted]`。

---

## 3. 双插件与 `harness.proto` 7-RPC 完整映射对照表

| 协议能力点 | `sofa-harness-codex`（Go + `codex app-server`） | `sofa-harness-claude`（Python + `claude-agent-sdk`） |
| :--- | :--- | :--- |
| **模块与目录** | `plugins/sofa-harness-codex`（独立 Go Module `github.com/lonegunmanb/sofa-harness-codex`，`CGO_ENABLED=0`，绑定验证过的 `defaultCodexCLIVersion` 与 6 平台 SHA-256 表） | `plugins/sofa-harness-claude`（独立 Python 工程 `sofa-harness-claude`，`uv` 打包 `manylinux_2_28` Wheel，容器要求 `glibc >= 2.28`） |
| **`GetCapabilities`** | `harness_name = "codex"`<br/>`supported_provider_types = ["openai", "azure"]`<br/>`supports_session_resume = true`<br/>`supports_mcp_servers = true`<br/>`supports_mcp_resources = true`<br/>`supports_skills = true` | `harness_name = "claude"`<br/>`supported_provider_types = ["anthropic"]`<br/>`supports_session_resume = true`<br/>`supports_mcp_servers = true`<br/>`supports_mcp_resources = true`<br/>`supports_skills = true` |
| **自定义 Endpoint 与 `wire_api`** | P1 映射为隔离 `CODEX_HOME/config.toml` 的 `[model_providers.sofa_provider]`：<br/>• `wire_api` 仅允许 `""` 或 `"responses"`（传入已移除的 `"completions"` 立即返 `400 UNSUPPORTED_CAPABILITY`）<br/>• `base_url = provider.base_url`<br/>• `env_key = "SOFA_CODEX_PROVIDER_KEY"`（`azure` + `api_key` 用 `env_http_headers = {"api-key" = "SOFA_CODEX_PROVIDER_KEY"}`；密钥只走 `childEnv`，绝不写盘或上 `-c` 命令行）<br/>• 非敏感自定义头写 `http_headers`，敏感头走 `env_http_headers` | P1/P2 统一通过插件进程内 **`127.0.0.1:0` 内存态 HTTP 反向代理**（路径带单会话随机能力前缀 `/s/<128bit_token>`）转发至上游 `provider.base_url`（或默认 `https://api.anthropic.com`）：<br/>• 代理强制 `follow_redirects=False`、SSE 流零缓冲逐块 `flush` 且 `read_timeout=None`<br/>• 代理在内存注入 `x-api-key`（`api_key`）或 `Authorization: Bearer`（`bearer_token` / `ANTHROPIC_AUTH_TOKEN` / `CLAUDE_CODE_OAUTH_TOKEN`）及 `provider.headers` / `ANTHROPIC_CUSTOM_HEADERS` |
| **Shell 子进程防泄密隔离** | 强制配置 `shell_environment_policy`（容器 `inherit="core"`，Host `inherit="all"` 保工具链）+ `exclude = ["SOFA_CODEX_PROVIDER_KEY", "OPENAI_API_KEY", "AZURE_OPENAI_API_KEY", "CODEX_API_KEY", "SOFA_MCP_BRIDGE_TOKEN", "SOFA_MCP_*", "*_KEY", "*_TOKEN", "*_SECRET"]`；`-c` 命令行严禁出现任何密钥或 Token 字面量（防 `ps aux` 泄露） | `ClaudeAgentOptions.env` 仅含 `ANTHROPIC_BASE_URL=http://127.0.0.1:<port>/s/<token>` 与占位符 `ANTHROPIC_API_KEY=sofa-loopback`（配合 `setting_sources=[]`），`claude` CLI 自身环境、`/proc/$PPID/environ`、磁盘与 `Bash` 子进程均**零真实密钥**；Linux 下尽力调用 `prctl(PR_SET_DUMPABLE, 0)`（`try/except` 容错） |
| **`host_tools` 与外部 `mcp_servers` 桥接** | 同一静态二进制自举 `--mcp-stdio-bridge` 连接插件内单一本地监听器（Unix 为 `0700` UDS，Windows 为 `127.0.0.1:0` + `subtle.ConstantTimeCompare` 校验 `childEnv` 中的 `SOFA_MCP_BRIDGE_TOKEN`）：<br/>• **保持独立 Server 命名空间**：注册 `mcp_servers.sofa`（`--server sofa`，直通 `InvokeHostToolRequest`）及每个外部 `mcp_servers.<srv.name>`（`--server <srv.name>`，在 Go 插件内完整执行 `PreToolUse`/`PostToolUse` 并转发真实上游 MCP，零命令行泄密且支持直接回传 `deny_reason` + `additional_context`！） | • `host_tools`：通过 `create_sdk_mcp_server(name="sofa", tools=[...])` 进程内桥接（Claude 侧名 `mcp__sofa__<name>` 自动加入 `allowed_tools`，回调宿主机时还原为原始 `<name>`）；<br/>• 外部 `mcp_servers`：配合 `strict_mcp_config=True` 挂载至 `ClaudeAgentOptions.mcp_servers`，经链首 `PreToolUse` / `PostToolUse` 钩子统一门禁 |
| **`permission_mode` 与沙箱边界** | JSON-RPC `thread/start` 与 `turn/start` 显式传 `approvalPolicy = "untrusted"`（**仅作用于 `app-server` RPC 参数，严禁写入 `config.toml` 的 `approval_policy`**）：<br/>• `"read_only"`（QC）：`sandbox = "read-only"`，拒绝一切命令/写文件及非只读外部 MCP；<br/>• `"approve_all"`（Work）：容器内 `sandbox = "danger-full-access"`；Host 下默认 `sandbox = "workspace-write"` 并显式配置 `writable_roots` 含工作区、`.sofa/artifacts` 与会话临时构建缓存目录（支持 `options.host_sandbox_mode` 降级） | **严禁使用 `bypassPermissions`**！统一采用 `permission_mode = "default"` + `can_use_tool` 放行回调 + 链首全量 `PreToolUse` Hook：<br/>• `available_tools.configured == true` 时同步收敛 `ClaudeAgentOptions.tools`；<br/>• `"read_only"`（QC）下 `disallowed_tools` 禁用 `Write`/`Edit`/`MultiEdit`/`NotebookEdit`/`Bash`/`Agent`/`Task` 并在 `PreToolUse` 拦截一切写工具与非只读外部 MCP |
| **`PreToolUse` / `PostToolUse` 闭环** | • P1/P2 隔离 `CODEX_HOME/hooks.json`（`features.hooks=true` + `--hook-bridge`）+ `requestApproval` 双保险（按调用 ID 去重），完整回传 `deny_reason`、`updatedInput` 与 `additional_context`；<br/>• P3（`features.hooks=false`）下内置命令/改文件经 `requestApproval` 拦截，若含 `deny_reason`/`additional_context` 则缓存并在下一次 `sofa`/MCP 工具响应或轮次反馈中注入，外部 MCP 仍由本地桥接 100% 精确拦截；<br/>• 按 Item 类型判定 `PostToolUse.succeeded`，被 `PreToolUse` 拒绝的调用不发 `PostToolUse` | • 跳过 `mcp__sofa__*` 与 `host_tools` 防双重拦截；<br/>• 其余工具在 `PreToolUse` 完整支持 `deny_reason`、`modified_arguments_json` → `updatedInput`、`additional_context` → `additionalContext`；在 `PostToolUse` / `PostToolUseFailure` 精确触发配额确认或回滚；<br/>• 主仓 `internal/session/gates.go` `isReadOnlyBuiltInTool` 大小写不敏感兼容 `"Read"`/`"Grep"`/`"Glob"`/`"LS"`/`"NotebookRead"`，确保人工插话 Gate 1 期间只读查看代码不死锁 |
| **服务端请求兜底、`Abort` & `Resume`** | • 对 `elicitation` 回 `{"action":"decline","content":null}`，对 `permissions`/`requestUserInput`/`chatgptAuthTokens/refresh` 做确定性拒绝，未知带 `id` 请求回 `-32601` 防挂起；<br/>• `AbortTurn` 调 `turn/interrupt`；`ResumeSession` 读 `<sid>.codex.json` 调 `thread/resume` | • 启用 `include_partial_messages=True` 实时转发 `StreamEvent` 与 `ResultMessage.usage`；<br/>• `AbortTurn` 调 `await client.interrupt()`；`ResumeSession` 读 `<sid>.claude.json` 以 `ClaudeAgentOptions(resume=...)` 重连 |
| **`ReadMCPResource`** | 直接复用 `HostToolBridge` 维护的上游外部 MCP 客户端连接池执行 `resources/read` | 插件内置异步 MCP Client（支持 `stdio` 与 `http`）向目标 `server_name` 发起 `resources/read` |

---

## 4. 全量目录与切片边界总表（`130`–`132`）

严格遵循 `AGENTS.md` §2 反巨石拆分原则，将 Track B 拆分为 **3 个职责清晰、可独立验收提交的微切片**：

| 切片 | 核心目录 / 文件范围 | 语言 / 模块 | 前置依赖 | 核心交付物 |
| :---: | :--- | :--- | :---: | :--- |
| **`130`** | `plugins/sofa-harness-codex/**` | Go (`github.com/lonegunmanb/sofa-harness-codex`) | 无（与 `122`–`129`、`131` 完全正交） | `codex app-server` 客户端（含服务端请求全兜底）、多命名空间 `--mcp-stdio-bridge` 与 `--hook-bridge`、P3 `config.toml` 只读扫描反污染、Host `workspace-write` 沙箱、锁定版本与 SHA-256 的打包器及离线 `go test ./...` |
| **`131`** | `plugins/sofa-harness-claude/**` | Python (`sofa-harness-claude`, `uv`) | 无（与 `122`–`129`、`130` 完全正交） | `AutoMTLS` DER 握手、`127.0.0.1:0` 零缓冲流式内存反向代理、`ClaudeSDKClient` 适配（真实 SDK 类型单测校验）、`strict_mcp_config` 与云端/记忆隔离、`_bundled/claude` `0755` + `ZipInfo.external_attr` 打包器及离线 `pytest` |
| **`132`** | `internal/session/gates.go`<br/>`scripts/install-local-plugins.go`<br/>`internal/worker/runner/{codex,claude}_plugin_integration_test.go`<br/>`docs/{hcl-contract,harness-plugin-contract}.md` | Go 主仓会话门禁微调 + 安装器 + Tier 2 联调 + 契约文档 | `130`, `131` | `isReadOnlyBuiltInTool` 3 行大小写归一化、保留 `-skip-agy-sdk` 的四插件安装器、容器（`golang:1.27` glibc）/Host 双模真实联调测试及契约文档（含多 Worker OAuth 轮换竞态与 glibc 要求说明） |

---

## 5. HCL 声明范式示例（零语法变更，直接复用现有 `harness` 与 `model_provider`）

### 5.1 `runtime = "host"` 下复用本机已登录的 Codex 凭据（`model_provider = null`）

```hcl
sandbox "local_host" {
  runtime = "host"
}

harness "codex" {
  # 省略 source/version 走本地 <plugin_dir>/sofa-harness-codex/<os>_<arch>/
  # 注意：单机多 Worker 并发共享同一本机 OAuth 账号存在 refresh_token 轮换竞态风险；高并发生产环境请绑定 model_provider
}

worker "implement" {
  upstream       = source.repo
  model          = "gpt-5.4"
  model_provider = null # 显式豁免外部 provider，在 runtime = "host" 下直接复用本机 ~/.codex / 系统 Keyring 登录态
  prompt         = "Implement the requested fix and create a checkpoint."
}
```

### 5.2 使用 API Key + 自定义 Anthropic 兼容 Endpoint 驱动 `claude`（容器与 Host 通用）

```hcl
sandbox "glibc_env" {
  runtime = "podman"
  image   = "docker.io/library/golang:1.27" # sofa-harness-claude 容器沙箱要求 glibc >= 2.28 基础镜像（不支持 Alpine/musl）
}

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
