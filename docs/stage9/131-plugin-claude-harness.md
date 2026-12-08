# 分片 131：同仓隔离孵化外部插件 `sofa-harness-claude`（Python + `claude-agent-sdk`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md)、[codex-and-claude-harness-plugins-design.md](./codex-and-claude-harness-plugins-design.md) 以及 [docs/harness-plugin-contract.md](../harness-plugin-contract.md)。
> **前置依赖**：无（与 `122`–`129` 及 `130` 完全正交，零主仓业务包修改）。

---

## 1. 目标与严格边界

本分片**只做一件事**：在完全独立的 Python `uv` 工程 `plugins/sofa-harness-claude/` 中，基于官方 `claude-agent-sdk`（`ClaudeSDKClient` + Wheel 内置独立原生 `claude` CLI）与 `grpc.aio` 实现 Anthropic Claude Code AgentHarness 插件、**进程内 `127.0.0.1:0` 零缓冲流式鉴权反向代理**及自包含可重定位 Linux（`glibc >= 2.28`）打包脚本。

- **严禁触碰的文件**：本分片**严禁修改**根目录 `go.mod`、`internal/`、`scripts/install-local-plugins.go` 或其他插件目录！所有新建文件严格收敛在 `plugins/sofa-harness-claude/` 内（安装器、主仓 `gates.go` 3 行微调与跨包 E2E 统一归属分片 `132`）。
- **核心能力要求**：
  1. 严格实现 `hashicorp/go-plugin` 5 步 `AutoMTLS` + **强制 `RSA-4096`（`rsa.generate_private_key(65537, 4096)`，严禁使用 `ECDSA P-256` / `SECP256R1`）** 单行裸 DER Base64 证书握手、`PLUGIN_*` / `SOFA_HARNESS_PLUGIN` 即时擦除、Linux 尽力 `prctl(PR_SET_DUMPABLE, 0)` 防同 UID 内存窥探以及插件侧本地凭据/Token 脱敏器；
  2. **彻底根除 `apiKeyHelper`/`setting_sources` 冲突与 `Bash` 环境变量泄密**：P1/P2 模式下由插件在内存启动 `127.0.0.1:0` HTTP 反向代理（强制 `follow_redirects=False`、SSE 零缓冲逐块 `flush` 且 `read_timeout=None`），向 `ClaudeAgentOptions.env` 仅传回环地址与占位符 `ANTHROPIC_API_KEY=sofa-loopback`；
  3. 严格执行顶层 `options.auth_mode` 冲突预检与 **`runtime = "host"` 本机登录态独占门禁**（严禁在 `harness.options` 暴露任何 `_test_runtime_mode` 后门），并全局开启 `strict_mcp_config=True`、`CLAUDE_CODE_DISABLE_AUTO_MEMORY="1"` 与 `ENABLE_CLAUDEAI_MCP_SERVERS="false"`；
  4. 严禁使用 `permission_mode="bypassPermissions"`，采用容器 `root` 安全的 `permission_mode="default"` + `can_use_tool` + 链首 `PreToolUse`/`PostToolUse`/`PostToolUseFailure`，同步收敛 `ClaudeAgentOptions.tools` 并在 QC 只读模式封堵 `Agent`/`Task` 子代理逃逸；
  5. `scripts/build_linux_bundle.py` 显式赋权 `_bundled/claude` (`0755`) 并在生成 ZIP 时写入 `ZipInfo.external_attr = (0o100755 << 16)`；单测强制直接导入真实 `claude_agent_sdk` 类型杜绝“Mock 自证”。

---

## 2. 精确目录与文件清单

```text
plugins/sofa-harness-claude/
├── .gitignore
├── pyproject.toml                              # 锁定 claude-agent-sdk>=0.2.0, httpx>=0.27.0, grpcio>=1.70.0 等
├── uv.lock
├── bin/
│   └── sofa-harness-claude                     # 顶层 POSIX /bin/sh 启动入口 (0755)
├── src/
│   └── sofa_harness_claude/
│       ├── __init__.py
│       ├── __main__.py                         # 尽力设 PR_SET_DUMPABLE=0 + AutoMTLS 握手 + grpc.aio Server
│       ├── handshake.py                        # go-plugin RSA-4096 自签证书（严禁 ECDSA P-256）+ 裸 DER 握手串 + PLUGIN_* 擦除
│       ├── auth.py                             # 构造注入容器判定、auth_mode 顶层预检、环境清洗与三级凭据决策
│       ├── proxy.py                            # 127.0.0.1:0 内存鉴权反向代理 (follow_redirects=False, 零缓冲 SSE)
│       ├── scrub.py                            # 插件侧本地凭据字面量 + Bearer/sk-ant-*/sk-* 脱敏器
│       ├── backend.py                          # SessionOpenParams、模型优先级、错误分类、Skills 裁剪与 ScriptedFakeBackend
│       ├── sdk_backend.py                      # ClaudeAgentBackend / ClaudeAgentSession (真实 ClaudeAgentOptions + MCP 资源客户端)
│       ├── servicer.py                         # AgentHarnessServicer 7 个异步 RPC 完整实现
│       └── proto/                              # 标准生成提交的 sofa/harness/v1/harness_pb2.py 与 harness_pb2_grpc.py
├── tests/
│   ├── test_handshake.py                       # mTLS 证书校验、DER 单行输出与 PLUGIN_* 环境变量擦除单测
│   ├── test_auth_and_proxy.py                  # 容器 401 门禁、auth_mode 全分支冲突、302 防泄密、SSE 零缓冲与 Bearer/x-api-key 注入单测
│   ├── test_sdk_backend.py                     # 强制导入真实 claude_agent_sdk 类型校验 tools/strict_mcp_config/hooks/mcp__sofa__*
│   └── test_servicer.py                        # 7 个 RPC 端到端异步流、不支持 provider 拦截与错误脱敏分类单测
└── scripts/
    └── build_linux_bundle.py                   # uv CPython 3.12 + manylinux_2_28 Wheel 打包 (_bundled/claude 0755 + ZIP external_attr)
```

---

## 3. 保姆级实现细则

### 3.1 进程防窥探、容器检测、顶层 `auth_mode` 预检与三级凭据（`__main__.py` + `auth.py`）
1. **Linux `PR_SET_DUMPABLE` 加固（硬约束 ③）**：
   - 在 `__main__.py` 启动初，若 `sys.platform.startswith("linux")`，使用 `try: ctypes.CDLL(None).prctl(4, 0, 0, 0, 0) except Exception: pass` 容错包装将插件进程设为不可 dump，防止同 UID 模型 `Bash` 子进程通过 `/proc/<plugin_pid>/mem` 或 `ptrace` 窃取代理内存中的密钥，同时在受限 seccomp 环境下绝不崩溃。
2. **容器态检测（严禁读 `harness.options`！）**：
   - 默认函数 `default_is_container(session_store_dir: str) -> bool`：仅当 `Path("/.sofa/harness").exists()`、标准化后的 `session_store_dir` 以 `"/.sofa/"` 开头、或 `sys.argv[0]` 以 `"/.sofa/harness/"` 开头时返回 `True`；
   - 单测仅允许通过 `ClaudeAgentBackend(is_container_fn=...)` / `resolve_auth(..., is_container_fn=...)` 内部参数注入，**严禁读取 `harness_options` 中的 `_test_runtime_mode`**！
3. **顶层 `options.auth_mode` 冲突预检**：
   - 仅允许 `""`、`"auto"`、`"host"`（其余值抛 `UnsupportedCapabilityError` → `400`）；
   - 当 `auth_mode == "host"` 时：若 `is_container == True` 立即抛 `AuthenticationError` (`401`)；若 `provider` 非空 **或** `harness_env` 含 `ANTHROPIC_API_KEY` / `ANTHROPIC_AUTH_TOKEN` / `CLAUDE_CODE_OAUTH_TOKEN` 立即抛 `UnsupportedCapabilityError` (`400`)。
4. **野生环境变量清洗与全局隔离基线**：
   - 从继承的 `os.environ` 大小写不敏感剥离 `ANTHROPIC_API_KEY`、`ANTHROPIC_AUTH_TOKEN`、`ANTHROPIC_BASE_URL`、`ANTHROPIC_CUSTOM_HEADERS`、`CLAUDE_CONFIG_DIR`、`CLAUDE_CODE_USE_BEDROCK`、`CLAUDE_CODE_USE_VERTEX`、`CLAUDE_CODE_USE_FOUNDRY`、`CLAUDE_CODE_OAUTH_TOKEN`、`SOFA_HARNESS_PLUGIN` 及 `PLUGIN_*`；
   - **所有模式（含 P3 Host 登录态）强制注入**：
     - `child_env["CLAUDE_CODE_DISABLE_AUTO_MEMORY"] = "1"`（禁止污染宿主机 `~/.claude/projects/.../memory/`）；
     - `child_env["ENABLE_CLAUDEAI_MCP_SERVERS"] = "false"`（禁止自动挂载个人 `claude.ai` 云端 MCP Connectors）；
   - 将非敏感 `harness_env` 项合入 `child_env`，而敏感凭据交由下方 P1/P2 内存反向代理消化，**绝不写入 `child_env`**！
5. **三级凭据路由**：
   - **P1（`provider` 非空）**：仅允许 `provider.type == "anthropic"`（否则返 `400 UNSUPPORTED_CAPABILITY`），校验 `api_key` 或 `bearer_token` 至少其一非空（否则返 `401`），校验 `provider.headers` 键值不含 `\r`/`\n`（否则返 `400`）；创建 `0700` 会话隔离空目录 `CLAUDE_CONFIG_DIR = <session_store_dir>/claude-config/<session_id>`，启动 §3.2 内存反向代理；
   - **P2（`provider` 为空，`harness_env` 含 `ANTHROPIC_API_KEY` / `ANTHROPIC_AUTH_TOKEN` / `CLAUDE_CODE_OAUTH_TOKEN`）**：同样创建 `0700` 会话隔离 `CLAUDE_CONFIG_DIR`，提取 `harness_env` 中的上游 `ANTHROPIC_BASE_URL`（默认 `"https://api.anthropic.com"`）、密钥与 `ANTHROPIC_CUSTOM_HEADERS` 交由 §3.2 内存反向代理托管，并从传给子进程的 `child_env` 中移除这些敏感键；
   - **P3（`provider` 为空且无显式密钥 —— `runtime = "host"` 本机免配模式）**：
     - `is_container == True` → 立即返回 `401 AUTHENTICATION`，提示本机 `~/.claude` 凭据仅限 `sandbox.runtime = "host"`；
     - `is_container == False` → 保持宿主机默认 `~/.claude`（或显式 `harness_env["CLAUDE_CONFIG_DIR"]`），前置检查 `<claude_dir>/.credentials.json`（或 `credentials.json`）存在或 `3s` 超时 `<cli_path> auth status` 成功（否则返 `401`）；若凭据文件可读则将其中的 OAuth Token 注册进插件侧 `Scrubber`。

### 3.2 `127.0.0.1:0` 内存态鉴权反向代理三项硬约束（`src/sofa_harness_claude/proxy.py`）
每个 P1/P2 会话在 `OpenSession` 启动一个绑定 `127.0.0.1:0`、带 128-bit 随机能力路径前缀 `/s/<cap_token>` 的异步 HTTP 代理（`CloseSession` 时关闭），向 `child_env` **仅写入**：
`ANTHROPIC_BASE_URL = f"http://127.0.0.1:{port}/s/{cap_token}"` 与 `ANTHROPIC_API_KEY = "sofa-loopback"`。

代理实现**必须严格满足以下 3 条硬约束**：
1. **防重定向凭据泄漏（硬约束 ①）**：上游 `httpx.AsyncClient` 必须显式配置 `follow_redirects=False`！若上游自定义 Endpoint 返回 `301`/`302`/`307`/`308`，代理直接将该响应状态码透传回本地客户端而绝不跟随跳转发送真实鉴权头。
2. **零缓冲流式透传、无限读超时与精确鉴权头替换（硬约束 ②）**：
   - 超时配置必须设 `httpx.Timeout(connect=30.0, write=30.0, read=None, pool=30.0)`（`read=None` 防止 `effort="high"|"max"` 长时间思考期间被代理主动掐断）；
   - 响应体必须使用 `async for chunk in upstream_resp.aiter_raw():` 收到每个字节块立即 `writer.write(chunk); await writer.drain()` 零缓冲刷新，确保 SSE 思考增量与 keepalive 实时穿透以刷新宿主机 `StallWatchdog`；
   - 转发请求头时先剥离客户端发来的占位头 `x-api-key` 与 `authorization`（及 `host`），再从内存注入真实鉴权头：
     - 当配置为 `provider.bearer_token`、`ANTHROPIC_AUTH_TOKEN`、**`CLAUDE_CODE_OAUTH_TOKEN`** 或 `options.get("auth_header") == "bearer"` 时，注入 `Authorization: Bearer <secret>`；
     - 当配置为 `provider.api_key` 或 `ANTHROPIC_API_KEY`（且未强制 `bearer`）时，注入 `x-api-key: <secret>`；
     - 叠加经 CRLF 校验的 `provider.headers` / `ANTHROPIC_CUSTOM_HEADERS`。
3. **路径能力校验**：凡请求路径不以 `/s/<cap_token>/` 开头的本地探测请求，一律直接返回 `403 Forbidden`。

### 3.3 `ClaudeAgentOptions`、工具 Schema 收敛与容器 `root` 安全钩子（`sdk_backend.py`）
1. **统一模型 ID 优先级（对齐 `worker_runner.go:594`）**：
   - `wire_model = first_non_empty(provider.wire_model if provider else "", params.model, params.profile)`。
2. **`ClaudeAgentOptions` 关键字段（严禁使用 `bypassPermissions`！）**：
   - `permission_mode = "default"` + `can_use_tool = _allow_after_pre_hook`；
   - `setting_sources = []`（P1/P2/P3 全模式统一为空列表，不再依赖 `settings.json`！）；
   - `strict_mcp_config = True`（彻底忽略工作区 `.mcp.json` 与全局野生 MCP）；
   - `include_partial_messages = True`；
   - **`tools` 白名单 Schema 收敛**：当 `params.available_tools_configured == True` 时，从内置工具全集中筛出位于 `params.available_tools` 内的内置工具名列表赋给 `ClaudeAgentOptions.tools`（若筛选结果为空列表 `[]`，则传 `tools=[]` 使模型仅能看到 `mcp__sofa__*` 及授权的外部 MCP 工具！）；
   - **`permission_mode == "read_only"`（QC 强隔离）**：`disallowed_tools` 合并 `excluded_tools` 并强制并入 `["Write", "Edit", "MultiEdit", "NotebookEdit", "Bash", "Agent", "Task"]`（封堵子代理写逃逸），同时在 `_on_pre_tool_use` 中拦截一切写工具及一切未在 `options.readonly_mcp_tools` 显式放行的外部 MCP 工具调用！
   - `mcp__sofa__<spec.name>` 自动加入 `allowed_tools`；回调宿主机 `invoke_host_tool` 时还原为原始 `<spec.name>`；`PreToolUse` / `PostToolUse` / `PostToolUseFailure` 入口跳过 `mcp__sofa__*` 与 `host_tool_names` 防双重拦截，对其余工具完整透传 `deny_reason`、`modified_arguments_json` (`updatedInput`) 与 `additional_context` (`additionalContext`)。

### 3.4 跨平台自包含打包脚本 `_bundled/claude` 权限与 ZIP `external_attr`（`scripts/build_linux_bundle.py`）
- 支持 `--os linux|darwin|windows`（默认 `linux`）与 `--arch amd64|arm64`：使用 `uv python install` 下载对应目标平台的独立可重定位 CPython 3.12（Linux 为 `cpython-3.12.*-linux-{x86_64,aarch64}-gnu`，容器运行要求 `glibc >= 2.28`；macOS/Windows 对应 `macos-*`/`windows-*` 独立运行时）+ 对应 `--python-platform` 的 `claude-agent-sdk` Wheel（Wheel 内原生自带 `_bundled/claude` 或 `_bundled/claude.exe`！），生成顶层常规入口（Unix 为 `0755` `sofa-harness-claude`，Windows 为 `sofa-harness-claude.cmd` 调用同目录 `python\python.exe`），使**容器与宿主机 `-host` 均 100% 自包含，用户无需预先全局安装 `claude` Code CLI 或 Node.js**；
- 安装完 Wheel 后（`include_sdk=True` 时），**必须显式定位 `site_packages / "claude_agent_sdk" / "_bundled" / ("claude.exe" if target_os == "windows" else "claude")`**（缺失或为符号链接直接报错退出），在非 Windows 目标上对 `python/bin/python3*`、`sofa-harness-claude` 启动脚本以及 `_bundled/claude` 全部执行 `os.chmod(..., 0o755)`；
- 提供 `--zip <output.zip>`（或归档辅助函数 `write_executable_zip`）：在打包 Release ZIP 时，对启动脚本、`python/bin/*` 与 `claude_agent_sdk/_bundled/claude` **强制设置 `zinfo.create_system = 3` 与 `zinfo.external_attr = (0o100755 << 16)`**（其余常规文件 `0o100644 << 16`），确保在 Windows NTFS 开发机上生成的 Release ZIP 经主仓 `installer.go:532` 解压后 100% 保留 `0755` 执行权限！

---

## 4. 必测 TDD Red → Green 用例清单与验收门禁

1. **`tests/test_handshake.py`**：校验 **RSA-4096** 服务端证书与 mTLS 双向认证（含宿主机 `go-plugin` `P-521` 客户端证书互操作，严禁 `SECP256R1`）、单行裸 DER Base64 握手串、`PLUGIN_*` 立即从 `os.environ` 擦除。
2. **`tests/test_auth_and_proxy.py`**：
   - 校验 `harness_options={"_test_runtime_mode": "host"}` 无法绕过容器 `401` 门禁；`auth_mode="host"` 在容器、P1、P2（含 `ANTHROPIC_API_KEY`）下均精确报错；
   - 启动真实本地上游 `aiohttp`/`http.server` 桩测试 `proxy.py`：① 上游返回 `302 Location: http://evil.invalid` 时代理原样返回 `302` 绝不跟随泄漏 `Authorization`/`x-api-key`；② 上游分两块间隔发送 SSE chunk 时代理在首块到达毫秒内即零缓冲写出；③ 分别验证 `api_key` (`x-api-key`)、`bearer_token` / `CLAUDE_CODE_OAUTH_TOKEN` (`Authorization: Bearer`) 与自定义 `headers` 准确注入，且传给 `ClaudeAgentOptions.env` 的只有 `sofa-loopback` 占位符。
3. **`tests/test_sdk_backend.py`（禁止 Mock SDK 配置类！）**：
   - **硬性规定**：单测必须直接 `from claude_agent_sdk import ClaudeAgentOptions, HookMatcher, PermissionResultAllow, create_sdk_mcp_server, tool` 实例化真实 SDK 对象（仅替换 `ClaudeSDKClient` 的底层传输会话桩），验证 `strict_mcp_config=True`、`setting_sources=[]`、`permission_mode="default"`、`available_tools=[]` 时 `options.tools == []`、QC 模式禁用 `"Agent"`/`"Task"`、模型名优先级 `provider.wire_model > model > profile`、`mcp__sofa__*` 还原以及 `build_linux_bundle.py` 的 `ZipInfo.external_attr` 执行位断言。

### 本切片独立验收命令

```powershell
Push-Location plugins/sofa-harness-claude
uv run pytest -v
Pop-Location
```
