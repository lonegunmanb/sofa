# 分片 230：`sofa-harness-agy` ACP `512K` 窗口封顶、容器受管 `exit 0` `hooks.json` 与 Host 模式零污染回退

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [anti-amnesia-and-read-loop-design.md](./anti-amnesia-and-read-loop-design.md)（第 2、3、5 节 Antigravity 专项与铁律 11）。
> **前置依赖**：`219`。
> **工作量预算**：`C=3, B=1, L=1 (≈900 LOC Python acp_backend+servicer), S=2, G=0 => SWU=7`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在 Python 插件 `plugins/sofa-harness-agy` 中落地 Antigravity (`agy acp`) 的真实压缩窗口校准、主对话过滤、以及容器/Host 双模式安全钩子：
  1. **修复 `agy acp` 假 `1M` 分母陷阱与主对话过滤**：
     - 解析 ACP `session/update` 中的 `usage_update`（`used`, `size`）：严格校验事件所属 `sessionId` / `conversationId` 等于当前主会话 `self._acp_session_id`（过滤子代理会话防 `180K -> 12K` 假暴跌！）；
     - 由于 `agy acp` 固定上报物理上限 `size = 1048576`（1M）且忽略 `AGY_CLI_AUTO_COMPACT_OVERRIDE` 环境变量、实际服务端在 `~512K` 自动静默压缩：当用户未显式配置 `auto_compact_token_limit` / `context_window_tokens` 且 `size >= 1000000` 时，**默认将 `effective_auto_compact_limit` 按 `512000` 封顶**（若切走 `stream-json` 无头模式且用户配置了窗口，则同步注入 `AGY_CLI_AUTO_COMPACT_OVERRIDE`）；
  2. **容器隔离 `HOME` 受管 `hooks.json`（`exit 0` 防 Fail-Open）vs `runtime = "host"` 零污染回退（铁律 11）**：
     - **容器隔离环境**（检测到容器标志 `/.dockerenv` / `/run/.containerenv` / `HOME == "/tmp/sofa-home"` 或显式独立临时 `HOME`）：在容器隔离的 `$HOME/.gemini/antigravity/hooks.json`（及 `$HOME/.gemini/config/hooks.json` 兼容位，**绝不写 `/workspace/.agents/hooks.json` 以免污染 `workWorkspaceDir` Git 工作树**！）生成受管 `PreToolUse` / `PostToolUse` 钩子配置，指向插件内置的 `python -m sofa_harness_agy.hook_bridge`；
       - **生死红线（防 `agy` Fail-Open 陷阱）**：`agy` 对钩子脚本的任何**非零退出码（`exit 1`/`exit 2`）、未捕获异常或非法 JSON 一律视为故障并默认放行（Fail-Open）**！因此 `hook_bridge.py` 必须用顶层 `try...except BaseException:` 包裹全局逻辑——拒绝调用或发生任何内部通信异常时，**必须以 `sys.exit(0)` 正常退出**，并向 `stdout` 输出严格的 `{"decision": "deny", "reason": "<具体原因>"}`！
       - 同时在 `acp_backend.py` 第 548 行：当受管 `hooks.json` 已接管拦截时，**严禁在常规单工具拒止时调用 `await self.abort_turn()`**（防 Gemini 同轮并发发出 `1 个冗余 read_file + 1 个合法 edit_file` 时把合法写操作一并腰斩！），且 `GetCapabilities`（或动态能力）走 `DENY_FEEDBACK_MODE_INLINE`；
     - **宿主机共享 `HOME` 环境**（`sandbox.runtime = "host"`，无容器隔离）：**严禁触碰或覆写宿主机操作员真实的 `~/.gemini/...` 目录**！此时不写 `hooks.json`，保持 ACP `session/request_permission` `reject-once` 拒绝单工具（同样不调 `abort_turn()` 腰斩并发工具），并上报 `DENY_FEEDBACK_MODE_BLIND`（由宿主 `223` 在单轮盲撞 2 次只读锁或进入 `HANDOFF_DRAINING` 时统一发起受控 `AbortTurn` + 下一轮去重 Prompt 回注）；
  3. **标注 `ToolCategory` 与 `command_preview`**：
     - `view_file` / `read_file` / `grep_search` / `find_by_name` / `list_dir` → `TOOL_CATEGORY_READ`；
     - `write_file` / `edit_file` / `create_file` / `delete_file`（或 `tkind in {"edit", "delete", "move"}`）→ `TOOL_CATEGORY_WRITE`；
     - `run_command` / `bash` / `sh`（或 `tkind == "execute"`）→ `TOOL_CATEGORY_EXEC` 并从 `rawInput` 提取 `"CommandLine"` / `"command"` 填入 `command_preview`。
- **严禁触碰的禁区**：
  - 严禁在 `workWorkspaceDir`（`/workspace`）下写任何临时钩子文件弄脏 Git 状态；
  - 严禁在宿主机非隔离 `$HOME` 下修改 `~/.gemini` 任何文件；
  - 严禁让 `hook_bridge.py` 在任何错误路径抛出未捕获异常返回非 `0` 退出码。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `plugins/sofa-harness-agy/src/sofa_harness_agy/hook_bridge.py` | 零非零退出码（恒 `exit 0`）、Fail-Closed JSON 契约的 `PreToolUse` / `PostToolUse` 桥接脚本 |
| Modify | `plugins/sofa-harness-agy/src/sofa_harness_agy/backend.py` | 扩展 `SessionOpenParams` 与 `TurnCallbacks` 支持窗口参数、`ToolCategory`/`command_preview` 与 `post_tool_use` 尾注 |
| Modify | `plugins/sofa-harness-agy/src/sofa_harness_agy/acp_backend.py` | `usage_update` `512K` 封顶与主会话过滤；容器受管 `hooks.json` 生成与双栈去重；移除常规拒止时的盲目 `abort_turn()` |
| Modify | `plugins/sofa-harness-agy/src/sofa_harness_agy/servicer.py` | 根据当前运行环境（隔离容器 vs 共享宿主机）上报 `DENY_FEEDBACK_MODE_INLINE` / `DENY_FEEDBACK_MODE_BLIND` |
| Create | `plugins/sofa-harness-agy/tests/test_hook_bridge.py` | 验证正常放行、正常拒止、控制端口断连异常等所有分支均 `exit 0` 且异常时 Fail-Closed 返回 `{"decision":"deny",...}` |
| Modify | `plugins/sofa-harness-agy/tests/test_acp_backend.py`、`plugins/sofa-harness-agy/tests/test_servicer.py` | 验证 `1M -> 512K` 封顶、子会话过滤、Host 模式不碰 `$HOME/.gemini`、并发工具单拒止不调 `abort_turn()` |

---

## 3. 保姆级实现步骤与精确代码骨架

### 步骤 3.1：实现 `hook_bridge.py`（恒 `exit 0` 防 Fail-Open 铁律）

```python
def main() -> None:
    try:
        raw = sys.stdin.buffer.read(4 * 1024 * 1024)
        payload = json.loads(raw.decode("utf-8")) if raw else {}
        decision_obj = _dispatch_hook(payload)
    except BaseException as exc:  # noqa: BLE001 - NEVER exit non-zero or agy fails open!
        decision_obj = {
            "decision": "deny",
            "reason": f"sofa hook bridge internal error (fail-closed): {exc}",
        }
    sys.stdout.write(json.dumps(decision_obj, ensure_ascii=False) + "\n")
    sys.stdout.flush()
    sys.exit(0)
```
- 识别 `mcp_sofa_` / `sofa` Host Tool 直接返回 `{"decision": "allow"}`（遵守 Anti-Double-Interception）；
- `PreToolUse` 通过本机 loopback TCP（带随机 `SOFA_MCP_BRIDGE_TOKEN` 鉴权，直接复用 `_start_host_tool_bridge` 已有的本地鉴权服务器增加 `"op": "pre_tool_use"` / `"op": "post_tool_use"` 两个分支，无需多开第二个端口！）询问宿主：
  - `allow == False` → 返回 `{"decision": "deny", "reason": reason or "blocked by sofa gate"}`；
  - `allow == True` → 返回 `{"decision": "allow"}`（若非空 `additional_context`，附带 `"additionalContext": ctx`）。
- 注意去重：当 `hook_bridge` 已经为某 `toolCallId`（或同名同参紧邻调用）完成了 `pre_tool_use` 裁决后，`acp_backend.py` 随后收到的 `session/request_permission` 直接按已记录的 `allow` 结果选 `allow-once` / `reject-once`，绝不重复向宿主扣两次配额！

### 步骤 3.2：`usage_update` `512K` 封顶与容器隔离检测（`acp_backend.py`）

1. 容器/隔离 `HOME` 判定函数 `is_isolated_home_env(env: dict[str, str]) -> bool`：
   - 若 `Path("/.dockerenv").exists()` 或 `Path("/run/.containerenv").exists()` 或 `env.get("HOME", "") == "/tmp/sofa-home"` 或 `env.get("SOFA_ISOLATED_HOME") == "1"`，返回 `True`；
   - 否则（宿主机 `runtime = "host"`）返回 `False`（绝不写 `$HOME/.gemini/...`！）。
2. `compute_agy_context_pressure(update: dict[str, Any], params: SessionOpenParams) -> harness_pb2.ContextPressure | None`：
   - 提取 `used = int(update.get("used") or 0)`、`reported_size = int(update.get("size") or 0)`；
   - `window = params.context_window_tokens or reported_size`；
   - 若 `params.auto_compact_token_limit > 0`：
     `effective = params.auto_compact_token_limit`
   - 否则若 `params.context_window_tokens > 0`：
     `effective = params.context_window_tokens`
   - 否则若 `reported_size >= 1_000_000`：
     `effective = 512_000`（校准 `agy acp` 1M 模型服务端 ~512K 提前静默压缩潜规则！）
   - 否则：`effective = reported_size`；
   - 若 `effective <= 0`：返回 `ContextPressure(known=False, current_context_tokens=used)`；
   - 返回 `ContextPressure(known=True, current_context_tokens=used, reported_window_tokens=window, effective_auto_compact_limit=effective, fill_ratio=used / effective)`。

---

## 4. 必过单测清单与精确验收命令

1. `test_hook_bridge_always_exits_zero_and_fails_closed_on_socket_error`：在控制端口关闭/超时、非法 stdin JSON、以及宿主返回 `allow=False` 三种场景下启动子进程运行 `hook_bridge.py` → 断言 `returncode == 0` 恒成立，且输出合法的 `{"decision": "deny", "reason": "..."}`！
2. `test_acp_usage_update_caps_1m_at_512k_and_filters_other_session_id`：
   - 主会话 `used=409600, size=1048576` → 断言 `effective_auto_compact_limit == 512000`、`fill_ratio == 0.80`；
   - 非主会话 `sessionId="sub-conv-2", used=12000` → 断言不发 `CONTEXT_PRESSURE`。
3. `test_host_mode_never_writes_gemini_hooks_and_reports_blind_mode`：模拟非容器宿主机 `HOME` 目录 → 断言 `$HOME/.gemini` 下 0 文件创建，且 `GetCapabilities` 返回 `DENY_FEEDBACK_MODE_BLIND`。
4. `test_parallel_tool_calls_single_deny_does_not_abort_turn`：同一轮并发收到 1 个被拒的 `read_file` 和 1 个获批的 `edit_file` → 断言 `read_file` 回复 `reject-once`、`edit_file` 回复 `allow-once`，且全程**未调用 `abort_turn()`**。

### 本片验收门禁命令

```bash
(cd plugins/sofa-harness-agy && uv run pytest -v)
go run ./scripts/check-go-quality.go
```
