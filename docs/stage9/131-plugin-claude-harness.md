# 分片 131：同仓隔离孵化外部插件 `sofa-harness-claude`（Python + `claude-agent-sdk`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md)、[codex-and-claude-harness-plugins-design.md](./codex-and-claude-harness-plugins-design.md) 以及 [docs/harness-plugin-contract.md](../harness-plugin-contract.md)。
> **前置依赖**：无（与 `122`–`129` 及 `130` 完全正交，零主仓业务包修改）。

---

## 1. 目标与严格边界

本分片**只做一件事**：在完全独立的 Python `uv` 工程 `plugins/sofa-harness-claude/` 中，基于官方 `claude-agent-sdk`（`ClaudeSDKClient` + Wheel 内置独立原生 `claude` CLI）与 `grpc.aio` 实现 Anthropic Claude Code AgentHarness 插件及自包含可重定位 Linux 打包脚本。

- **严禁触碰的文件**：本分片**严禁修改**根目录 `go.mod`、`internal/`、`scripts/install-local-plugins.go` 或其他插件目录！所有新建文件严格收敛在 `plugins/sofa-harness-claude/` 内（安装器与跨包 E2E 统一归属分片 `132`）。
- **核心能力要求**：
  1. 严格实现 `hashicorp/go-plugin` 5 步 `AutoMTLS` + 单行裸 DER Base64 证书握手与 `PLUGIN_*` / `SOFA_HARNESS_PLUGIN` 环境变量即时擦除；
  2. 原生支持 `model_provider`（`type = "anthropic"`）：完整映射自定义 `endpoint` → `ANTHROPIC_BASE_URL`、`api_key` → `ANTHROPIC_API_KEY`（及隔离 `apiKeyHelper`）、`bearer_token` → `ANTHROPIC_AUTH_TOKEN`、自定义 `headers` → `ANTHROPIC_CUSTOM_HEADERS`，兼容任意 Anthropic `/v1/messages` 协议网关与第三方模型代理；
  3. 严格执行 **`runtime = "host"` 本机登录态独占门禁**：仅在 `runtime = "host"` 且未提供外部 `model_provider` / API Key / Auth Token 时复用宿主机 `claude auth login` 的 `~/.claude` / 系统钥匙串凭据；容器沙箱无外部凭据时立即返回 `401 AUTHENTICATION`；
  4. **规避容器 `root` 拒跑与白名单失效大坑**：严禁使用 `permission_mode="bypassPermissions"`，统一采用 `permission_mode="default"` + `can_use_tool` 放行回调 + 链首全量 `PreToolUse` / `PostToolUse` / `PostToolUseFailure` 钩子；
  5. 通过 `create_sdk_mcp_server("sofa", tools=[...])` 进程内零延迟桥接 `host_tools`，处理 `mcp__sofa__<name>` 前缀双向透明转换并杜绝双重拦截；
  6. 提供 `scripts/build_linux_bundle.py`，利用 `uv` 将独立 Linux CPython 3.12 + `claude-agent-sdk` `manylinux_2_28` Wheel（内含 Linux 原生 `claude` 二进制）打包为无符号链接自包含目录。

---

## 2. 精确目录与文件清单

```text
plugins/sofa-harness-claude/
├── .gitignore
├── pyproject.toml                              # 独立 Python 包定义 (claude-agent-sdk, grpcio, cryptography 等)
├── uv.lock
├── bin/
│   └── sofa-harness-claude                     # 顶层 POSIX /bin/sh 启动入口 (0755)
├── src/
│   └── sofa_harness_claude/
│       ├── __init__.py
│       ├── __main__.py                         # AutoMTLS 握手 + grpc.aio Server 主循环
│       ├── handshake.py                        # go-plugin ECDSA P-256 自签证书 + 裸 DER 握手串 + PLUGIN_* 擦除
│       ├── auth.py                             # 容器 vs Host 判定、野生环境变量清洗、三级凭据矩阵与 ANTHROPIC_* 映射
│       ├── backend.py                          # SessionOpenParams、错误分类、Skills 无符号链接裁剪与 ScriptedFakeBackend
│       ├── sdk_backend.py                      # ClaudeAgentBackend / ClaudeAgentSession (驱动 ClaudeSDKClient + MCP 资源客户端)
│       ├── servicer.py                         # AgentHarnessServicer 7 个异步 RPC 完整实现
│       └── proto/                              # 标准生成提交的 sofa/harness/v1/harness_pb2.py 与 harness_pb2_grpc.py
├── tests/
│   ├── test_handshake.py                       # mTLS 证书校验、DER 单行输出与 PLUGIN_* 环境变量擦除单测
│   ├── test_auth.py                            # 容器 401 门禁、Host ~/.claude 放行、野生 env 剥离、自定义 endpoint/headers 单测
│   ├── test_sdk_backend.py                     # 注入 FakeClaudeSDKClient 验证钩子链、mcp__sofa__* 映射、流式事件、interrupt/resume
│   └── test_servicer.py                        # 7 个 RPC 端到端异步流、不支持 provider 拦截与状态码分类单测
└── scripts/
    └── build_linux_bundle.py                   # uv 独立 CPython 3.12 + manylinux_2_28 Wheel 无符号链接打包脚本 (支持 --skip-sdk)
```

---

## 3. 保姆级实现细则

### 3.1 凭据路由、自定义 Endpoint 与容器硬门禁（`src/sofa_harness_claude/auth.py`）
1. **容器态判定 `is_container_runtime(session_store_dir: str, options: dict[str, Any]) -> bool`**：
   - 若 `options.get("_test_runtime_mode") in ("container", "host")`（仅单测使用），按其值返回；
   - 若 `Path("/.sofa/harness").exists()` 或 `str(session_store_dir).replace("\\", "/").startswith("/.sofa/")` 或 `str(sys.argv[0]).replace("\\", "/").startswith("/.sofa/harness/")`，返回 `True`；否则返回 `False`。
2. **野生凭据剥离**：
   - 从 `os.environ` 拷贝基础环境时，大小写不敏感剔除：`ANTHROPIC_API_KEY`、`ANTHROPIC_AUTH_TOKEN`、`ANTHROPIC_BASE_URL`、`ANTHROPIC_CUSTOM_HEADERS`、`CLAUDE_CONFIG_DIR`、`CLAUDE_CODE_USE_BEDROCK`、`CLAUDE_CODE_USE_VERTEX`、`CLAUDE_CODE_USE_FOUNDRY`、`CLAUDE_CODE_OAUTH_TOKEN`、`SOFA_HARNESS_PLUGIN` 及所有 `PLUGIN_*`；
   - 随后合并 `params.harness_env`。
3. **三级凭据矩阵**：
   - **P1（传入 `OpenSessionRequest.provider` 且 `provider.type.strip() != ""`）**：
     - 若 `provider.type != "anthropic"`：立即抛出 `UnsupportedCapabilityError(f"claude harness only supports provider type 'anthropic', got {provider.type!r}")`（映射为 `ERROR_CATEGORY_UNSUPPORTED_CAPABILITY` `400`）；
     - 若 `options.get("auth_mode") == "host"`：同样抛 `UnsupportedCapabilityError` (`400`)；
     - 校验 `provider.api_key` 与 `provider.bearer_token` 至少其一非空，否则抛 `AuthenticationError` (`401`)；
     - 创建会话私有隔离目录 `config_dir = Path(session_store_dir) / "claude-config" / session_id`（`0700`），写入 `child_env["CLAUDE_CONFIG_DIR"] = str(config_dir)`：
       - 若 `provider.base_url.strip()` 非空：`child_env["ANTHROPIC_BASE_URL"] = provider.base_url.strip().rstrip("/")`；
       - 若 `provider.bearer_token` 非空（或 `options.get("auth_header") == "bearer"`）：写入 `child_env["ANTHROPIC_AUTH_TOKEN"] = token`；
       - 否则（使用 `provider.api_key`）：优先在 `config_dir` 下生成权限 `0700` 的单行密钥读取辅助脚本并在 `config_dir / "settings.json"` 配置 `"apiKeyHelper"`（Windows 下同步兼容 `child_env["ANTHROPIC_API_KEY"]`），最大限度收敛环境变量暴露面；
       - 若 `provider.headers` 非空：逐项校验 key/value 严禁包含 `\r` 或 `\n`（违规抛 `ValueError` 返 `400`），按 `"Key: Value"` 以 `\n` 连接写入 `child_env["ANTHROPIC_CUSTOM_HEADERS"]`。
   - **P2（`provider` 为空，但 `harness_env` 显式提供 `ANTHROPIC_API_KEY` / `ANTHROPIC_AUTH_TOKEN` / `CLAUDE_CODE_OAUTH_TOKEN`）**：
     - 同样创建私有隔离 `CLAUDE_CONFIG_DIR = <session_store_dir>/claude-config/<session_id>` (`0700`)，绝不污染或读取宿主机 `~/.claude`。
   - **P3（`provider` 为空且 `harness_env` 无上述密钥 —— Host 本机免配登录态）**：
     - **容器硬阻断**：若 `is_container_runtime == True`，立即抛 `AuthenticationError` → 返回 `OpenSessionResponse(error=ERROR_CATEGORY_AUTHENTICATION, http_status_code=401)`，消息固定包含：
       `"claude harness requires model_provider or ANTHROPIC_API_KEY/ANTHROPIC_AUTH_TOKEN in container sandboxes; host logged-in ~/.claude credentials are only supported when sandbox.runtime = \"host\""`；
     - **Host 放行校验**：保持默认 `~/.claude`（或 `harness_env` 显式指定的 `CLAUDE_CONFIG_DIR`），检查本机登录态：
       - Linux / Windows：检查 `<claude_dir>/.credentials.json` 或 `<claude_dir>/credentials.json` 非空文件存在，或运行一次带 `3s` 超时的 `<cli_path> auth status` 返回已登录；
       - macOS：除检查 `~/.claude/.credentials.json` 外，兼容 macOS Keychain（通过 `<cli_path> auth status` 探测）；
       - 若未检测到本机登录态，立即返回 `401 AUTHENTICATION`，提示运行 `claude auth login` 或配置 `model_provider`。

### 3.2 `ClaudeSDKClient` 适配、工具命名空间与容器 `root` 安全钩子（`src/sofa_harness_claude/sdk_backend.py`）

> **[!CAUTION] 必防三大上游陷阱（已在架构阶段实证核查）**：
> 1. **严禁传 `permission_mode="bypassPermissions"`**：容器内默认以 `uid=0` (`root`) 运行时，Claude CLI 会拒绝 `--dangerously-skip-permissions` 直接退出；且 `bypassPermissions` 会使 `allowed_tools` 过滤失效！必须使用 **`permission_mode="default"` + `can_use_tool` 回调 + `PreToolUse` 顶层 Hook**。
> 2. **`mcp__sofa__<name>` 命名空间还原**：通过 `create_sdk_mcp_server(name="sofa", tools=...)` 注册的宿主机工具，在 Claude 模型与 Hook 中呈现的工具名为 `mcp__sofa__<spec.name>`（如 `mcp__sofa__sofa_checkpoint`）。必须在：
>    - `allowed_tools` 中自动加入所有 `f"mcp__sofa__{spec.name}"`；
>    - 系统提示词末尾追加简短工具映射说明（指明 `sofa_*` / 宿主工具挂载在 `sofa` MCP 下）；
>    - `@tool` 处理器回调 `callbacks.invoke_host_tool(call_id, spec.name, args_bytes)` 时**必须传回未加前缀的原始 `spec.name`**！
> 3. **防双重拦截**：在 `PreToolUse`、`PostToolUse`、`PostToolUseFailure` 钩子入口，凡 `tool_name.startswith("mcp__sofa__")` 或 `tool_name in host_tool_names` 的调用，一律立即 `return {}` 放行，严禁再发 `PreToolUseRequest` / `PostToolUseRequest`！

1. **CLI 路径解析 `_resolve_claude_cli(options: dict[str, Any], *, prefer_host_cli: bool) -> str | None`**：
   - `options.get("cli_path")` 非空时直接使用；
   - 在 `prefer_host_cli=True`（如 Host 本机登录模式）时优先 `shutil.which("claude")` / `shutil.which("claude.exe")`，未命中则回退 `None`（交由 `claude-agent-sdk` 自动使用其 Wheel 内置的 `_bundled/claude` 二进制！这意味着用户即便只配了 API Key、本机没装全局 `claude` 命令，在 Host 与容器下都能开箱即跑！）。
2. **`ClaudeAgentOptions` 构造**：
   - `cwd = str(Path(working_directory).resolve())`；
   - `model = profile.strip() or model.strip()`；
   - `effort = reasoning_effort.strip().lower() or None`（映射 `"low" | "medium" | "high" | "max"`）；
   - `setting_sources = []`（默认屏蔽工作区或用户目录野生 `.claude/settings.json` / Hooks，仅当 `options.get("setting_sources")` 显式指定列表时按需放开）；
   - `include_partial_messages = True`（开启 `StreamEvent` 逐 Token 实时流，持续喂狗 `StallWatchdog`）；
   - `add_dirs = effective_skill_dirs`，并将激活的 `SKILL.md` 内容与 `system_prompt` 合并注入 `system_prompt`；
   - 外部 `mcp_servers`：将 `OpenSessionRequest.mcp_servers` 的 `stdio`（`{"type": "stdio", "command": ..., "args": ..., "env": ...}`）与 `http`（`{"type": "http", "url": ..., "headers": ...}`）与 `"sofa": sofa_sdk_mcp_server` 合并注入；
   - `disallowed_tools`：合并 `excluded_tools`；当 `permission_mode == "read_only"` 时强制并入 `["Write", "Edit", "MultiEdit", "NotebookEdit", "Bash"]`。
3. **钩子链精确行为**：
   - `PreToolUse`（`HookMatcher(matcher=None, hooks=[_on_pre_tool_use])`）：
     1. 跳过 `mcp__sofa__*` 与 `host_tool_names`；
     2. 校验 `permission_mode == "read_only"` 写工具拦截与 `available_tools` / `excluded_tools` 过滤（不通过直接返回 `permissionDecision: "deny"`）；
     3. 调用 `decision = await callbacks.pre_tool_use(call_id, normalized_name, args_bytes)`：
        - 若 `not decision.allow`：返回 `{"hookSpecificOutput": {"hookEventName": "PreToolUse", "permissionDecision": "deny", "permissionDecisionReason": decision.deny_reason or "denied by sofa host gate"}}`；
        - 若 `decision.allow`：构造 `hook_out = {"hookEventName": "PreToolUse", "permissionDecision": "allow"}`，若 `decision.modified_arguments_json` 非空解析为 `dict` 填入 `hook_out["updatedInput"]`，若 `decision.additional_context` 非空填入 `hook_out["additionalContext"]`，返回 `{"hookSpecificOutput": hook_out}`！
   - `PostToolUse`：跳过 `mcp__sofa__*`，发送 `await callbacks.post_tool_use(call_id, normalized_name, True, "")` 与 `TOOL_EXECUTION_COMPLETE` 事件；
   - `PostToolUseFailure`：跳过 `mcp__sofa__*`，提取错误信息发送 `await callbacks.post_tool_use(call_id, normalized_name, False, err_str)`（触发宿主机 `tool_call_quota` 自动回滚！）与 `TOOL_EXECUTION_COMPLETE` 事件；
   - `can_use_tool` 兜底回调：对已通过 `PreToolUse` 的调用直接返回 `PermissionResultAllow()`。
4. **会话持久化、`AbortTurn`、`ResumeSession` 与 `ScriptedFakeBackend`**：
   - 首次收到 `SystemMessage(subtype="init")` 或 `ResultMessage` 中的 `session_id` 时，将其写入 `<session_store_directory>/<sofa_session_id>.claude.json`；
   - `OpenSession(resume_session_id=...)` 与 `ResumeSession` 读取该文件（缺失立返 `SESSION_NOT_FOUND` `404`），向 `ClaudeAgentOptions(resume=saved_claude_session_id)` 传入底层会话 ID 重连；
   - `AbortTurn` 调用 `await client.interrupt()` 并取消当前轮次挂起的异步等待；
   - `ScriptedFakeBackend`（当 `options.backend == "fake_scripted"` 时启用）：与 `sofa-harness-agy` 的确定性离线桩完全对齐，支持无账号/无外网跑通 Work（写文件 + 产出 artifact + `sofa_checkpoint`）与只读 QC（验证篡改拦截 + `sofa_qc_submit_verdict`）全流程。

---

## 4. 必测 TDD Red → Green 用例清单与验收门禁

1. **`tests/test_handshake.py`**：校验 ECDSA P-256 自签证书 mTLS 双向认证、单行裸 DER Base64 握手串格式、`PLUGIN_*` 与 `SOFA_HARNESS_PLUGIN` 立即从 `os.environ` 擦除。
2. **`tests/test_auth.py`**：
   - 容器模式下 `provider=None` 且无 `ANTHROPIC_API_KEY`/`ANTHROPIC_AUTH_TOKEN` → 立即返回 `ERROR_CATEGORY_AUTHENTICATION` (`401`)；
   - `runtime = "host"` 下 `provider=None` 且临时 `~/.claude/.credentials.json` 存在 → 放行复用本机凭据，且宿主机野生 `ANTHROPIC_API_KEY` / `ANTHROPIC_BASE_URL` 被彻底剥离；
   - `provider(type="anthropic", base_url="https://proxy.example.com/", bearer_token="tok-1", headers={"X-Team": "core"})` → 隔离 `CLAUDE_CONFIG_DIR`，精确生成 `ANTHROPIC_BASE_URL="https://proxy.example.com"`、`ANTHROPIC_AUTH_TOKEN="tok-1"`、`ANTHROPIC_CUSTOM_HEADERS="X-Team: core"`；
   - `provider(type="openai")` → 精确返回 `ERROR_CATEGORY_UNSUPPORTED_CAPABILITY` (`400`)；`headers` 含换行符 → 拒绝报错。
3. **`tests/test_sdk_backend.py` & `tests/test_servicer.py`**：
   - 注入 `FakeClaudeSDKClient` 断言 `permission_mode` 始终为 `"default"`（绝不出现 `"bypassPermissions"`）；
   - 验证 `mcp__sofa__sofa_checkpoint` 自动加入 `allowed_tools`、回调宿主机时还原为 `"sofa_checkpoint"` 且不触发 `PreToolUse`/`PostToolUse`；
   - 验证内置工具 `PreToolUse` 的 `deny`、`modified_arguments_json` (`updatedInput`)、`additional_context` (`additionalContext`)，以及 `PostToolUseFailure` 触发 `succeeded=False` 配额回滚；
   - 验证 `StreamEvent` 增量流、`ResultMessage` Token 统计、`AbortTurn` (`interrupt()`)、`ResumeSession` 与 `429`/`401`/`403` 错误映射。

### 本切片独立验收命令

```powershell
Push-Location plugins/sofa-harness-claude
uv run pytest -v
Pop-Location
```
