# 分片 228：`sofa-harness-claude` 单步真实上下文提取、`CLAUDE_CODE_AUTO_COMPACT_WINDOW` 锁定、子代理过滤与钩子尾注

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [anti-amnesia-and-read-loop-design.md](./anti-amnesia-and-read-loop-design.md)（第 2、3、5 节 Claude 专项）。
> **前置依赖**：`219`。
> **工作量预算**：`C=3, B=1, L=1 (≈1.1k LOC Python sdk_backend+proxy+servicer), S=2, G=0 => SWU=7`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在 Python 插件 `plugins/sofa-harness-claude` 中落地 Claude 单步上下文压力遥测、自动压缩窗锁定、压缩完成通知与钩子尾注/工具分类：
  1. **锁定 `CLAUDE_CODE_AUTO_COMPACT_WINDOW`（破除 1M 模型 400K 抢先静默压缩坑）**：在构建子进程环境变量时，根据 `OpenSessionRequest.{auto_compact_token_limit, context_window_tokens}`（回退 `harness_options_json` 里的 `auto_compact_token_limit` / `context_window`）显式注入 `CLAUDE_CODE_AUTO_COMPACT_WINDOW`，并以该锁定值作为 `EffectiveAutoCompactLimit`；
  2. **提取主会话最新单次请求三项输入之和（严禁取 `ResultMessage.usage` 汇总，严禁混入 sub-agent）**：
     - 仅在主会话响应（`getattr(message, "parent_tool_use_id", None) is None`）或现有 `127.0.0.1:0` `AuthProxy` 捕获的主请求单次 `/v1/messages` 流式 `message_start` usage 中，计算 `current = input_tokens + cache_creation_input_tokens + cache_read_input_tokens`；
     - **严禁用 `ResultMessage.usage` 计算 `ContextPressure`**（`ResultMessage` 会把该 Turn 内十几步工具调用的所有 `cache_read_input_tokens` 累加到上百万，导致第一轮就误触 80% 换脑！）；
     - **严禁把 `parent_tool_use_id != None` 的内置 `Task`/`Agent` 子调用混入 `ContextPressure`**（防 `180K -> 12K` 假暴跌误触发压缩回注！）；
  3. **捕获 `PostCompact` / `compact_boundary` 并完善 `PreToolUse` / `PostToolUse` 钩子**：
     - 注册 SDK `PostCompact` 钩子（并同时识别流中 `SystemMessage` `subtype == "compact_boundary"` 去重）发射 `SESSION_EVENT_KIND_COMPACTION_COMPLETED`；
     - `GetCapabilities` 返回 `deny_feedback_mode = DENY_FEEDBACK_MODE_INLINE`、`supports_post_tool_context = True`；
     - `PreToolUse` 上报准确的 `ToolCategory`（`Read`/`NotebookRead`/`Glob`/`Grep`/`LS` -> `READ`；`Write`/`Edit`/`MultiEdit`/`NotebookEdit` -> `WRITE`；`Bash` -> `EXEC` 并提取 `tool_input.get("command", "")` 填入 `command_preview`）；
     - `PostToolUse` 接收宿主的 `PostToolUseAck.additional_context`，非空时通过 Claude SDK Hook 返回 `{"hookSpecificOutput": {"hookEventName": "PostToolUse", "additionalContext": ack.additional_context}}`。
- **严禁触碰的禁区**：
  - 严禁在插件内私自重建 Claude SDK Session（换会话统一由宿主 `223` 调 `CloseSession` + `OpenSession`）；
  - 严禁放宽 `READ_ONLY_DENIED_TOOLS`、`strict_mcp_config=True` 或 `runtime = "host"` 专属登录凭据边界；
  - 本片只修改 `plugins/sofa-harness-claude/**`，不触碰 Go 代码或其他插件。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `plugins/sofa-harness-claude/src/sofa_harness_claude/backend.py` | `SessionOpenParams` 与 `TurnCallbacks` 增加窗口参数、`ToolCategory`/`command_preview` 与 `post_tool_use` 返回 `additional_context` |
| Modify | `plugins/sofa-harness-claude/src/sofa_harness_claude/servicer.py` | `GetCapabilities` 上报 `INLINE` + `supports_post_tool_context=True`；`OpenSession`/`RunTurn` 透传新字段 |
| Modify | `plugins/sofa-harness-claude/src/sofa_harness_claude/sdk_backend.py` | 注入 `CLAUDE_CODE_AUTO_COMPACT_WINDOW`；单步主会话 `ContextPressure` 计算；`PostCompact` 事件；`PostToolUse` `additionalContext` |
| Modify | `plugins/sofa-harness-claude/tests/test_servicer.py` | 验证新 `Capabilities`、窗口字段与 `PostToolUseAck.additional_context` 双向流契约 |
| Modify | `plugins/sofa-harness-claude/tests/test_sdk_backend.py` | 验证 `ResultMessage` 不污染水位、sub-agent `parent_tool_use_id` 被过滤、`CLAUDE_CODE_AUTO_COMPACT_WINDOW` 注入、`PostCompact` 与 `ToolCategory` |

---

## 3. 保姆级实现步骤与精确代码骨架

### 步骤 3.1：窗口与自动压缩环境变量锁定（`sdk_backend.py`）

编写独立纯函数 `resolve_claude_compact_limits(params: SessionOpenParams) -> tuple[int, int, dict[str, str]]`：
1. 读取 `window = params.context_window_tokens`（若 `<= 0`，尝试从 `params.options` 读取整数 `"context_window"`）；
2. 读取 `compact_limit = params.auto_compact_token_limit`（若 `<= 0`，尝试从 `params.options` 读取整数 `"auto_compact_token_limit"`）；
3. 若 `compact_limit <= 0 and window > 0`：默认按 `int(window * 0.90)`（或当用户希望跑满配置窗口时注入 `CLAUDE_CODE_AUTO_COMPACT_WINDOW = str(window)` 并按 `int(window * 0.90)` 算实际触发线；最稳妥且确定性的做法是：当 `compact_limit > 0` 时注入 `CLAUDE_CODE_AUTO_COMPACT_WINDOW = str(compact_limit)` 且 `effective_limit = compact_limit`；当仅 `window > 0` 时注入 `CLAUDE_CODE_AUTO_COMPACT_WINDOW = str(window)` 且 `effective_limit = int(window * 0.95)`）；
4. 若两者均未配置，但 `params.harness_env` 中用户手工传了 `CLAUDE_CODE_AUTO_COMPACT_WINDOW` 正整数，则解析它作为 `effective_limit`；否则 `effective_limit = 0`（等待 SDK 模型元数据上报或退化 `known = False`）。

### 步骤 3.2：单步主会话 `ContextPressure` 与 `PostCompact`（`sdk_backend.py`）

1. 工具分类映射函数 `classify_claude_tool(tool_name: str, tool_input: Any) -> tuple[int, str]`：
   - `tool_name in {"Read", "NotebookRead", "Glob", "Grep", "LS"}` → `(harness_pb2.TOOL_CATEGORY_READ, "")`；
   - `tool_name in WRITE_TOOL_NAMES` → `(harness_pb2.TOOL_CATEGORY_WRITE, "")`；
   - `tool_name == "Bash"` → 提取 `cmd = str(tool_input.get("command") or "") if isinstance(tool_input, dict) else ""`，返回 `(harness_pb2.TOOL_CATEGORY_EXEC, cmd[:4096])`；
   - 其他（如外部 MCP 工具）→ `(harness_pb2.TOOL_CATEGORY_UNSPECIFIED, "")`。
2. **提取单步上下文占用 `extract_single_step_context_tokens(usage: Any) -> int`**：
   ```python
   def extract_single_step_context_tokens(usage: Any) -> int:
       if usage is None:
           return 0
       getter = usage.get if isinstance(usage, dict) else lambda k, d=0: getattr(usage, k, d)
       inp = int(getter("input_tokens", 0) or 0)
       c_create = int(getter("cache_creation_input_tokens", 0) or 0)
       c_read = int(getter("cache_read_input_tokens", 0) or 0)
       return inp + c_create + c_read
   ```
   - **铁律**：仅在处理单步 `AssistantMessage`（且 `getattr(msg, "parent_tool_use_id", None) is None`）时调用并发射 `SESSION_EVENT_KIND_CONTEXT_PRESSURE`；在处理 Turn 末尾的 `ResultMessage` 时，**只可按原有逻辑记录计费日志，绝不可用 `ResultMessage.usage` 发射 `CONTEXT_PRESSURE`**！
3. **压缩完成捕获（双通道同轮幂等）**：
   - 在 SDK `options.hooks` 中挂载 `"PostCompact"` 回调；同时在消息流中检查 `SystemMessage`（`getattr(msg, "subtype", "") == "compact_boundary"`）；
   - 用单步布尔/序号去重后发射 `harness_pb2.SessionEvent(kind=harness_pb2.SESSION_EVENT_KIND_COMPACTION_COMPLETED, text="claude context compaction completed")`。
4. **`PostToolUse` 尾注回传**：
   - `TurnCallbacks.post_tool_use(...)` 改为返回 `str`（即 `PostToolUseAck.additional_context`）；
   - 在 SDK `PostToolUse` hook 回调中，若返回的 `additional_ctx` 非空，返回 `{"hookSpecificOutput": {"hookEventName": "PostToolUse", "additionalContext": additional_ctx}}`，否则返回 `{}`。

---

## 4. 必过单测清单与精确验收命令

在 `plugins/sofa-harness-claude/tests/test_sdk_backend.py` 与 `test_servicer.py` 先写以下 5 个单测：
1. `test_single_step_context_pressure_ignores_result_message_cumulative_sum`：模拟一个 Turn 内 3 步 `AssistantMessage`（每步 `input=5000, cache_read=90000` => 单步 `95,000`）且末尾 `ResultMessage.usage` 汇总 `cache_read=270000` → 断言发出的 `CONTEXT_PRESSURE` 峰值严格为 `95,000`（绝不是 `275,000`！）。
2. `test_subagent_parent_tool_use_id_filtered_from_context_pressure`：主会话报 `180,000` 后收到一条 `parent_tool_use_id="toolu_sub1"` 的 `12,000` 消息 → 断言子代理消息 **0 次发射 `CONTEXT_PRESSURE`**。
3. `test_auto_compact_window_env_injected`：传入 `context_window_tokens=1000000, auto_compact_token_limit=800000` → 断言子进程 `env["CLAUDE_CODE_AUTO_COMPACT_WINDOW"] == "800000"` 且 `effective_auto_compact_limit == 800,000`。
4. `test_post_compact_emits_compaction_completed_once`：同时收到 `compact_boundary` 系统消息与 `PostCompact` hook → 断言去重发射 `SESSION_EVENT_KIND_COMPACTION_COMPLETED`。
5. `test_tool_category_and_post_tool_additional_context`：验证 `Bash` 上报 `TOOL_CATEGORY_EXEC` + `command_preview`，`Edit` 上报 `TOOL_CATEGORY_WRITE`，且宿主 `PostToolUseAck.additional_context` 正确封装进 `hookSpecificOutput.additionalContext`。

### 本片验收门禁命令

```bash
(cd plugins/sofa-harness-claude && uv run pytest -v)
go run ./scripts/check-go-quality.go
```
