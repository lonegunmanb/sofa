# 分片 248：打样迁移二（Python 代表）— 重构 `sofa-harness-claude` 接入 `nib-harness-sdk` 并通过 `nib harness verify`

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [stateless-plugin-and-verified-turn-gate-design.md](./stateless-plugin-and-verified-turn-gate-design.md)。
> **所属阶段**：阶段 D（首批打样迁移 — `codex` 与 `claude` 独立化无状态改造）
> **前置依赖**：`244`、`247`。
> **工作量预算**：`C=3, B=2, L=3 (≈2.1k Py LOC，净删 >500 行重复握手与记账代码), S=1, G=2 => SWU=11`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  将 `plugins/sofa-harness-claude` 改造为零 `sofa` 硬编码、随时可独立拆仓的 `nib-harness-sdk` 无状态传声筒插件，并通过 `nib harness verify --provider-type anthropic` 两阶段混沌压测：
  1. **删除重复握手与 proto，切换动态命名空间**：删除 `src/sofa_harness_claude/handshake.py` 及 `src/sofa_harness_claude/proto/`，在 `pyproject.toml` 声明依赖 `nib-harness-sdk`；移除写死的 `HOST_TOOL_PREFIX = "mcp__sofa__"`，改用 `nib_harness_sdk.HostToolNamespace(params.host_tool_namespace)` 动态注册与识别宿主 MCP 工具；
  2. **彻底无状态化 `ClaudeAgentSession`**：删除 `_registered_tool_calls`、`_pending_tool_use_ids`、`_last_tool_use_id_by_name`、`_skipped_subagent_read_tool_ids` 与本地 `_blocks_read_only`；将 `PreToolUse` / `PostToolUse` / `PostToolUseFailure`（`channel = HOOK`）、`can_use_tool`（`channel = PERMISSION`）与 SDK 消息流（`channel = STREAM`）统一连入 `AsyncTurnForwarder`，原样上报 `tool_use_id`、统一脱敏的 `arguments_json` 以及 `subagent_id = str(input_data.get("agent_id") or "")`；
  3. **主会话 `MODEL_STEP_STARTED` 与全量 `BuiltinTools` 清单注册**：
     - 严格仅在**主会话**（`getattr(message, "parent_tool_use_id", None) is None`）收到新 `AssistantMessage` 时发出 `MODEL_STEP_STARTED`（子代理消息绝不触发！）；
     - 注册 Claude Code 2.1 全量 33+ 内置工具清单（全部设 `expects_stream_start = False`，避免进程内合成 `TOOL_EXECUTION_START` 与消息头顺序引起误回收；未注册新工具在 `read_only` 下由 `nib` 默认拒绝）。
- **严禁触碰的禁区**：
  - 严禁破坏 `127.0.0.1:0` 内存 `AuthProxy`（`follow_redirects=False`）、`CLAUDE_CONFIG_DIR` 原生 `fork_session` 握手以及 `runtime = "host"` 宿主机登录隔离规则；
  - 严禁在插件本地对 `agent_id != ""` 做跳过或对 `read_only` 做黑名单短路（铁律 6）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `plugins/sofa-harness-claude/pyproject.toml`、`uv.lock` | 切换依赖至 `nib-harness-sdk` |
| Delete | `plugins/sofa-harness-claude/src/sofa_harness_claude/handshake.py`、`plugins/sofa-harness-claude/tests/test_handshake.py` | 删除已由 `nib_harness_sdk.handshake` 统一提供并测试的 mTLS 握手模块与旧单测 |
| Delete | `plugins/sofa-harness-claude/src/sofa_harness_claude/proto/sofa/harness/v1/harness_pb2.py`、`plugins/sofa-harness-claude/src/sofa_harness_claude/proto/sofa/harness/v1/harness_pb2_grpc.py` | 删除旧本地 v1 proto 桩 |
| Modify | `plugins/sofa-harness-claude/src/sofa_harness_claude/servicer.py`、`plugins/sofa-harness-claude/src/sofa_harness_claude/__main__.py` | 继承 `BaseHarnessServicer`，注册 Claude 2.1 全量 `BuiltinTools` 清单（`expects_stream_start=False`） |
| Modify | `plugins/sofa-harness-claude/src/sofa_harness_claude/sdk_backend.py` | 删除本地跟踪字典/`_blocks_read_only`/`mcp__sofa__` 硬编码；接入 `AsyncTurnForwarder` 与主会话 `MODEL_STEP_STARTED` |
| Modify | `plugins/sofa-harness-claude/tests/test_sdk_backend.py`、`plugins/sofa-harness-claude/tests/test_servicer.py` | 验证动态 `host_tool_namespace`、子代理 `subagent_id` 直传且不触发 `MODEL_STEP_STARTED`、大参数 `Tier-1` 短路匹配 |
| Modify | `internal/worker/runner/claude_plugin_integration_test.go` | 对齐 v2 协议并调用 `nib/harness/verify`（Anthropic SSE 模式）完成两阶段黑盒体检 |

---

## 3. 核心契约与验收标准

1. **零 `"sofa"` 硬编码断言**：在 `plugins/sofa-harness-claude/src` 下全文检索 `"mcp__sofa__"` 与 `"SOFA_HARNESS_PLUGIN"` 结果为 **0**。
2. **单测与黑盒体检双绿**：`uv run pytest` 全绿；对构建安装的 `sofa-harness-claude` 执行 `nib harness verify --provider-type anthropic` 阶段一 + 阶段二全套剧本退出码 `0`；`go run ./scripts/check-go-quality.go` 全绿。
