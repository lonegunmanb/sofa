# 分片 169：`sofa-harness-claude` 与 `sofa-harness-codex` 原生 Session Fork 实现

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [sidecar-ask-native-fork-design.md](./sidecar-ask-native-fork-design.md)（尤其 D1、D2）。
> **前置依赖**：`168`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **`sofa-harness-claude`**：
     - `GetCapabilities` 上报 `supports_session_fork = True`；
     - 将 Provider/Env 模式下的 `CLAUDE_CONFIG_DIR` 收敛为按角色共享目录 `<session_store_directory>/claude-config`（不再按 `session_id` 拆独立子目录），确保跨进程 fork 能定位源 `<fork_from_session_id>.jsonl`；
     - `OpenSession` 收到非空 `fork_from_session_id`（且 `resume_session_id` 为空）时，构造 `ClaudeAgentOptions(resume=fork_from_session_id, fork_session=True, ...)`，返回底层新生成的 `session_id`（必须与 `fork_from_session_id` 不同），且 `OpenSessionResponse.resumed = False`；
     - 若 `fork_from_session_id` 在 `CLAUDE_CONFIG_DIR` 下不存在，映射为 `ERROR_CATEGORY_SESSION_NOT_FOUND`。
  2. **`sofa-harness-codex`**：
     - `GetCapabilities` 上报 `SupportsSessionFork: true`；
     - 将 Provider/Env 模式下的 `CODEX_HOME` 布局支持跨进程共享同一 `session_store_directory` 下的源会话 home（`locateForkSource` 定位包含目标 `threadId` 的 `CODEX_HOME`，Host 登录模式沿用宿主机 `CODEX_HOME`）；
     - `OpenSession` 收到非空 `fork_from_session_id` 时调用 `codex app-server` 的 `thread/fork` JSON-RPC（带 `threadId`、`cwd`、`sandbox`），返回新生成的 `thread.id`（`Resumed: false`）；
     - 目标 `threadId` 不存在时映射为 `ERROR_CATEGORY_SESSION_NOT_FOUND`。
- **严禁触碰的禁区**：
  - 严禁修改 `internal/worker/**`、`internal/actor/**`、`internal/server/**`、`web/**`；
  - 严禁破坏既有的 `resume_session_id` 与 Host 登录模式安全围栏（容器内严禁复用 `~/.claude` / `~/.codex`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `plugins/sofa-harness-claude/src/sofa_harness_claude/backend.py` | `SessionOpenParams` 新增 `fork_from_session_id: str = ""` |
| Modify | `plugins/sofa-harness-claude/src/sofa_harness_claude/servicer.py` | `GetCapabilities` 返回 `supports_session_fork=True`；`OpenSession` 互斥校验与透传 `fork_from_session_id` |
| Modify | `plugins/sofa-harness-claude/src/sofa_harness_claude/auth.py` | `_session_config_dir` 改为角色共享 `<session_store_directory>/claude-config` |
| Modify | `plugins/sofa-harness-claude/src/sofa_harness_claude/sdk_backend.py` | `build_claude_runtime` 在 `fork_from_session_id` 非空时传 `resume=fork_from_session_id, fork_session=True`；处理会话不存在错误分类 |
| Modify | `plugins/sofa-harness-claude/tests/test_sdk_backend.py` & `test_servicer.py` & `test_auth_and_proxy.py` | 补齐 fork 参数映射、共享 `CLAUDE_CONFIG_DIR`、互斥拒绝与 session-not-found 单测 |
| Modify | `plugins/sofa-harness-codex/internal/serverproto/proto.go` | 新增 `ThreadForkParams` / `ThreadForkResult` DTO |
| Modify | `plugins/sofa-harness-codex/internal/server/server.go` | `GetCapabilities` 返回 `SupportsSessionFork: true`；`OpenSession` 支持 `ForkFromSessionId` → 定位源 `CODEX_HOME` + `thread/fork` |
| Modify | `plugins/sofa-harness-codex/internal/server/server_test.go` | 补齐 `thread/fork` RPC 映射、跨会话共享 `CODEX_HOME`、互斥拒绝与错误分类单测 |

---

## 3. 核心契约与验收标准

1. **零源会话污染不变量**：
   - `claude` 与 `codex` 在 `fork_from_session_id != ""` 时，返回的 `OpenSessionResponse.session_id` 必须与 `fork_from_session_id` 不同，且绝不覆写源会话文件。
2. **互斥校验**：
   - 两个插件在 `resume_session_id != ""` 且 `fork_from_session_id != ""` 时均返回 `ERROR_CATEGORY_INTERNAL`（`http_status_code = 400`）。
3. **测试验证**：
   - `cd plugins/sofa-harness-claude && uv run pytest` 全绿；
   - `cd plugins/sofa-harness-codex && go test ./... -count=1` 全绿；
   - 根目录 `go test ./... -count=1` 全绿。
