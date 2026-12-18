# 分片 250：全量迁移二 — 重构 `sofa-harness-agy` 接入 `nib-harness-sdk`（根除双观察者缓存投毒）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [stateless-plugin-and-verified-turn-gate-design.md](./stateless-plugin-and-verified-turn-gate-design.md)。
> **所属阶段**：阶段 E（收官全量迁移、彻底清理 v1 遗留与独立拆仓边界锁死）
> **前置依赖**：`248`。
> **工作量预算**：`C=3, B=2, L=3 (≈3.0k Py LOC，净删 >550 行重复握手与双观察者缓存代码), S=2, G=0 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  将 `plugins/sofa-harness-agy` 改造为零 `sofa` 硬编码、随时可独立拆仓的 `nib-harness-sdk` 无状态传声筒插件，从物理源码上彻底删除引发 Issue `#94` 只读越权与配额双扣的 `_DualObserverDecisionCache`：
  1. **切换 `nib-harness-sdk` 并修复桥接子进程 `PYTHONPATH`**：删除重复的 `src/sofa_harness_agy/handshake.py` 与本地 `proto/` 目录，依赖 `nib-harness-sdk`；同步更新 `acp_backend.py` 的 `_pythonpath_for_bridge` 显式透传 `nib_harness_sdk` 所在包路径，确保外部子进程 `hook_bridge.py` 与 `mcp_stdio_bridge.py` 在开发态与打包态均能可靠导入；
  2. **去 `"sofa"` 硬编码与彻底删除 `_DualObserverDecisionCache`**：
     - 将 `hook_bridge.py` 与 `acp_backend.py` 中写死的 `mcp_sofa_` / `server == "sofa"` 替换为动态 `OpenSessionRequest.host_tool_namespace`（经环境变量传给桥接脚本）；
     - 删除 `_DualObserverDecisionCache` 与本地 `_MUTATING_TOOL_NAMES` 黑名单：`hook_bridge.py` 以 `channel = HOOK`（`PostToolUse` 严格输出 `{}`）、ACP `session/request_permission` 以 `channel = PERMISSION`（携带现场 `kind` 类别提示）、ACP `session/update` 经 `AsyncPipeQueue` 以 `channel = STREAM` 原样发往 `AsyncTurnForwarder`；
  3. **注册 AGY 全量 `BuiltinTools` 清单（全部置 `expects_stream_start = False`，避免流式 chunk 与外部 `hook_bridge` 跨进程竞态；`supports_post_tool_context = False`）并通过 `pytest` 与 `nib harness verify --skip-llm-chaos` 验收**。
- **严禁触碰的禁区**：
  - 严禁在 `sandbox.runtime == "host"` 宿主机模式下修改真实用户 `~/.gemini`；
  - 严禁在 `hook_bridge.py` 的 `PostToolUse` 输出除 `{}` 外的未知字段或盲写 `overwriteResult`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `plugins/sofa-harness-agy/pyproject.toml`、`uv.lock` | 切换依赖至 `nib-harness-sdk` |
| Delete | `plugins/sofa-harness-agy/src/sofa_harness_agy/handshake.py`、`plugins/sofa-harness-agy/tests/test_handshake.py` | 删除重复 mTLS 握手模块与旧握手单测 |
| Delete | `plugins/sofa-harness-agy/src/sofa_harness_agy/proto/sofa/harness/v1/harness_pb2.py`、`plugins/sofa-harness-agy/src/sofa_harness_agy/proto/sofa/harness/v1/harness_pb2_grpc.py` | 删除旧本地 v1 proto 桩 |
| Modify | `plugins/sofa-harness-agy/src/sofa_harness_agy/servicer.py`、`plugins/sofa-harness-agy/src/sofa_harness_agy/__main__.py` | 基于 `BaseHarnessServicer` 注册 AGY 全量 `BuiltinTools`（含 `AbsolutePath` 等 `path_arg_keys`，`expects_stream_start=False`） |
| Modify | `plugins/sofa-harness-agy/src/sofa_harness_agy/acp_backend.py`、`plugins/sofa-harness-agy/src/sofa_harness_agy/backend.py` | 删除 `_DualObserverDecisionCache`/只读黑名单/`mcp_sofa_` 硬编码；更新 `_pythonpath_for_bridge`；接入 `AsyncTurnForwarder` |
| Modify | `plugins/sofa-harness-agy/src/sofa_harness_agy/hook_bridge.py`、`plugins/sofa-harness-agy/src/sofa_harness_agy/mcp_stdio_bridge.py` | 读取动态 `host_tool_namespace`；`HOOK` 原始透传且 `PostToolUse` 100% 输出 `{}` |
| Modify | `plugins/sofa-harness-agy/tests/test_servicer.py`、`plugins/sofa-harness-agy/tests/test_hook_bridge.py`、`plugins/sofa-harness-agy/tests/test_acp_backend.py` | 验证动态命名空间、双通道无缓存直达宿主从严拒止、子进程 `hook_bridge` 独立启动导入与 `{}` 输出 |
| Modify | `internal/worker/runner/agy_plugin_integration_test.go` | 对齐 v2 协议并补充 `nib/harness/verify` 静态合规校验断言 |

---

## 3. 核心契约与验收标准

1. **零 `"sofa"` 硬编码与子进程导入自检**：在 `plugins/sofa-harness-agy/src` 下检索 `"mcp_sofa_"` 与 `"SOFA_HARNESS_PLUGIN"` 结果为 **0**；独立拉起 `python -m sofa_harness_agy.hook_bridge` 子进程零 `ModuleNotFoundError`。
2. **测试与黑盒体检双绿**：`uv run pytest`、`nib harness verify --skip-llm-chaos` 与 `go run ./scripts/check-go-quality.go` 全绿。
