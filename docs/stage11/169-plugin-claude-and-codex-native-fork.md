# 分片 169：`sofa-harness-claude` 与 `sofa-harness-codex` 原生 Session Fork 实现

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [sidecar-ask-native-fork-design.md](./sidecar-ask-native-fork-design.md)（尤其 D1、D2）。
> **前置依赖**：`168`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **`sofa-harness-claude`（UUID v4 统一 + Fork 同步握手）**：
     - `GetCapabilities` 上报 `supports_session_fork = True`；
     - 将 Provider/Env 模式下的 `CLAUDE_CONFIG_DIR` 收敛为按角色共享目录 `<session_store_directory>/claude-config`（权限 `0o700`，不再按 `session_id` 拆子目录），确保跨进程 fork 能定位源 `<fork_from_session_id>.jsonl`；
     - **标准 RFC-4122 UUID v4 对齐**：
       - 新建主会话（`resume_session_id == ""` 且 `fork_from_session_id == ""`）：若 `params.session_id` 是合法 UUID 则采用，否则生成 `str(uuid.uuid4())`（彻底废弃非 UUID 的 `sess-claude-...` 前缀），并通过 `ClaudeAgentOptions.session_id` 一等字段（**禁止**走 `extra_args` 以免与 SDK `--session-id=` 重复）显式传给 CLI，保证落盘 `<uuid>.jsonl` 与 `OpenSessionResponse.session_id` 100% 一致；普通主会话保持现有惰性连接以兼容存量单测。
       - 原生分叉会话（`fork_from_session_id != ""` 且 `resume_session_id == ""`）：
         1. 前置校验：在 `<CLAUDE_CONFIG_DIR>/projects/` 下定位目标 `<fork_from_session_id>.jsonl`，要求文件存在且**非空（至少包含 1 行有效 JSON 记录）**，且若首条包含 `"cwd"` 字段的记录存在，则其 `os.path.normcase(os.path.realpath(...))` 必须与 `params.working_directory` 的 `os.path.normcase(os.path.realpath(...))` 一致（兼顾 Windows 盘符大小写）；任一条件不满足则立即关闭临时 `AuthProxy` 并返回 `ERROR_CATEGORY_SESSION_NOT_FOUND`（`http_status_code = 404`）；
         2. 预分配新的标准 UUID v4（保证 `new_session_id != params.fork_from_session_id`），构造 `ClaudeAgentOptions(resume=params.fork_from_session_id, fork_session=True, session_id=new_session_id, ...)`；
         3. 在 `open_session` 内**同步执行 `await session._ensure_client()`** 完成底层 CLI `--resume <src> --fork-session --session-id=<new_uuid>` 启动与握手校验（若失败则立即清理进程与 `AuthProxy` 并映射为 `ERROR_CATEGORY_SESSION_NOT_FOUND`），成功后返回 `(new_session_id, False, session)`；后续 `run_turn` 直接复用已连接的 `self._client`。
  2. **`sofa-harness-codex`（零覆写共享 `CODEX_HOME` + `thread/fork`）**：
     - `GetCapabilities` 上报 `SupportsSessionFork: true`；
     - 在 `plugins/sofa-harness-codex/internal/appserver/protocol.go`（真实 JSON-RPC DTO 文件，**非** `serverproto/proto.go`）中新增 `ThreadForkParams`（`ThreadID`, `Model`, `ModelProvider`, `Cwd`, `ApprovalPolicy: "never"`, `Sandbox`, `DeveloperInstructions`）并复用 `ThreadStartResult` 解析新 `result.Thread.ID`；
     - 在 `server.go` 新增 `locateForkSession(storeRoot, forkFromID, auth)`：
       - **始终为旁路会话新建独立 `sessDir = filepath.Join(sessionsDir, newSessionToken())`**，旁路桥接 Socket 置于 `filepath.Join(sessDir, "run")`，新 `thread.json` 写入该新 `sessDir`，确保 `CloseSession -> sess.shutdown()` 仅清理旁路自身目录，绝不误删仍在运行的主会话目录；
       - 只读定位 `sourceHome`（Host 登录模式取 `auth.CodexHome`；Provider/Env 模式调用 `findThreadDir(sessionsDir, forkFromID)` 取 `<sourceDir>/codex-home`，找不到返回 `ERROR_CATEGORY_SESSION_NOT_FOUND`, `404`）；
     - **严禁调用 `writeConfig(sourceHome, cfg)` 覆写源 `config.toml`**：在 `authResolution` / `codexConfig` 中保留结构化 Provider 字段（`BaseURL`、`WireAPI`、`EnvKey`、`Headers`，严禁反解析已渲染的 `ProviderTable` TOML 字符串），由 `cfg.overrideArgs(rogueMCPNames(...))` 直接渲染 `-c model_provider=...`、`-c model_providers.<name>.*`、`-c sandbox_mode="read-only"`、`-c mcp_servers.sofa.*` 与 `-c hooks.PreToolUse/PostToolUse=...`；Fork 模式一律走 `overrideArgs` 传参；
     - 若 `codex app-server` 的 `thread/fork` 忽略 `DeveloperInstructions`，在 `forkID != ""` 且 `req.GetSystemPrompt() != ""` 时保存该只读系统提示，并在分叉会话第 1 次 `turn/start` 前作为 `<system_instructions>...</system_instructions>` 前缀注入首轮输入。
- **严禁触碰的禁区**：
  - 严禁修改 `internal/worker/**`、`internal/actor/**`、`internal/server/**`、`web/**`；
  - 严禁破坏既有的 `resume_session_id` 与 Host 登录模式安全围栏（容器内严禁复用 `~/.claude` / `~/.codex`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `plugins/sofa-harness-claude/src/sofa_harness_claude/backend.py` | `SessionOpenParams` 新增 `fork_from_session_id: str = ""` |
| Modify | `plugins/sofa-harness-claude/src/sofa_harness_claude/servicer.py` | `GetCapabilities` 返回 `supports_session_fork=True`；`OpenSession` 互斥校验与透传 `fork_from_session_id` |
| Modify | `plugins/sofa-harness-claude/src/sofa_harness_claude/auth.py` | `_session_config_dir` 收敛为角色共享 `<session_store_directory>/claude-config` |
| Modify | `plugins/sofa-harness-claude/src/sofa_harness_claude/sdk_backend.py` | 主/旁路统一 UUID v4 + `ClaudeAgentOptions.session_id`；Fork 路径前置 `.jsonl` 校验 + `fork_session=True` + 同步 `await session._ensure_client()` |
| Modify | `plugins/sofa-harness-claude/tests/test_sdk_backend.py`、`test_servicer.py`、`test_auth_and_proxy.py` | 更新共享 `CLAUDE_CONFIG_DIR` 断言，补齐 UUID v4、同步握手、互斥拒绝与 `SESSION_NOT_FOUND` 单测 |
| Modify | `plugins/sofa-harness-codex/internal/appserver/protocol.go` | 新增 `ThreadForkParams` DTO |
| Modify | `plugins/sofa-harness-codex/internal/server/auth.go` & `config.go` | 保留结构化 Provider 字段，扩展 `overrideArgs` 直接输出 `-c model_provider` / `-c model_providers.<name>.*` |
| Modify | `plugins/sofa-harness-codex/internal/server/server.go` | `GetCapabilities` 返回 `SupportsSessionFork: true`；`locateForkSession` 独立 `sessDir` + 只读 `sourceHome` + `overrideArgs` + `thread/fork` + 首轮只读系统提示兜底 |
| Modify | `plugins/sofa-harness-codex/internal/server/fakecodex_test.go`、`server_test.go`、`config_test.go`、`hostconfig_test.go` | 测试桩新增 `thread/fork`；验证不修改源 `config.toml`、独立 `sessDir` 清理安全、`-c` Provider 覆盖与 `SESSION_NOT_FOUND` |

---

## 3. 核心契约与验收标准

1. **零源会话污染不变量**：
   - `claude` 与 `codex` 在 `fork_from_session_id != ""` 时，返回的 `OpenSessionResponse.session_id` 必须与 `fork_from_session_id` 不同，且绝不覆写源会话文件或源 `CODEX_HOME/config.toml`；旁路 `CloseSession` 绝不删除源会话目录。
2. **互斥校验**：
   - 两个插件在 `resume_session_id != ""` 且 `fork_from_session_id != ""` 时均返回 `ERROR_CATEGORY_INTERNAL`（`http_status_code = 400`）。
3. **测试验证**：
   - `cd plugins/sofa-harness-claude && uv run pytest` 全绿；
   - `cd plugins/sofa-harness-codex && go test ./... -count=1` 全绿；
   - 根目录 `go test ./... -count=1` 全绿。
