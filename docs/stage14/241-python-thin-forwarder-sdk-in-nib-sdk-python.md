# 分片 241：新建 Python 独立传声筒薄底座 SDK（`nib/sdk/python`，包名 `nib-harness-sdk`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [stateless-plugin-and-verified-turn-gate-design.md](./stateless-plugin-and-verified-turn-gate-design.md)。
> **所属阶段**：阶段 C（`nib/sdk/` 三语独立传声筒薄底座 SDK 与 `nib harness verify` 黑盒混沌体检）
> **前置依赖**：`234`。
> **工作量预算**：`C=3, B=2, L=0 (新建独立 PEP 517 Python 包), S=2, G=0 => SWU=7`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在 `nib/sdk/python` 新建标准 PEP 517 可构建 `.whl` 的独立 Python 传声筒薄底座 SDK（分发包名 `nib-harness-sdk`，导入名 `nib_harness_sdk`），彻底消除 `claude` 与 `agy` 中重复粘贴的握手与 proto 代码，并为独立拆仓后的 Python 插件提供单一依赖底座：
  1. **`go-plugin` 五项硬指标 AutoMTLS 握手（`handshake.py`）**：Python stdlib `ssl.SSLContext` mTLS 前端（签发 **RSA-4096** 服务端证书、兼容 Go 客户端 **ECDSA P-521** 证书）+ `grpc.aio.server()` 后端；注册 `grpc.health.v1.Health` 服务名 **`"plugin"`** 与 `""` 为 `SERVING`；注册 `/plugin.GRPCController/Shutdown`；握手行 `<server_cert_der_b64>` 剥离末尾 `=` 填充；支持 Unix Socket 与容器 `0.0.0.0:<port>` TCP；封装 `NIB_HARNESS_PLUGIN=nib-harness-v2` 握手校验、执行 `scrub_plugin_env()` 并将 `sys.stdout` 重定向至 `sys.stderr`；
  2. **异步保序传声筒与自动 `Flush` 屏障（`forwarder.py`）**：提供 `AsyncPipeQueue` 与 `AsyncTurnForwarder`（单异步写锁保序发流、请求/响应 Future 表、可选 `pre_flush_hook` + 全队列 `flush_barrier()` 排空后自动回 `FlushAck`）；
  3. **工具清单与动态宿主命名空间（`manifest.py`、`servicer.py`）**：内置 `nib.harness.v2` Python proto 桩，提供 `build_capabilities` 校验器、动态 `HostToolNamespace`（`mcp__<ns>__` 与 `mcp_<ns>_` 双格式无 `"sofa"` 硬编码识别）及 `BaseHarnessServicer`。
- **严禁触碰的禁区**：
  - 严禁使用 `../../` 相对路径 `sys.path` 黑魔法引用仓库其他目录（必须是自包含标准 PEP 517 Python 包）；
  - 严禁使用 P-256 证书或将健康检查错注册为 `"agent_harness"`（铁律 10）；
  - 本片不修改 `claude` 或 `agy` 插件代码（留待 `247`–`250`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/sdk/python/pyproject.toml` | 标准 PEP 517 `nib-harness-sdk` 构建元数据与 `grpcio`/`protobuf`/`cryptography` 依赖 |
| Create | `nib/sdk/python/src/nib_harness_sdk/__init__.py`、`manifest.py` | 公共导出、`BuiltinTool` v2 清单校验器与动态 `HostToolNamespace` 辅助类 |
| Create | `nib/sdk/python/src/nib_harness_sdk/handshake.py` | RSA-4096 / P-521 AutoMTLS、`"plugin"` 健康检查、`GRPCController/Shutdown`、无填充 DER 握手与 stdout 保护 |
| Create | `nib/sdk/python/src/nib_harness_sdk/forwarder.py`、`servicer.py` | `AsyncPipeQueue`、`AsyncTurnForwarder`（含自动 `FlushAck`）与 `BaseHarnessServicer` |
| Create | `nib/sdk/python/src/nib_harness_sdk/proto/nib/harness/v2/harness_pb2.py`、`harness_pb2_grpc.py` | 生成的 `nib.harness.v2` Python Protobuf/gRPC 桩及各级 `__init__.py` |
| Create | `nib/sdk/python/tests/test_handshake.py`、`tests/test_forwarder.py` | 校验 RSA-4096 位数、无 `=` DER 握手行、`"plugin"` 健康查询、多队列 `FlushAck` 因果顺序与空 `tool_call_id` 原样透传 |

---

## 3. 核心契约与验收标准

1. **标准独立 Wheel 可构建**：在 `nib/sdk/python` 下可离线构建出标准 `nib_harness_sdk-*.whl`，且包内不引用任何 `sofa` 字符串常量或外部相对路径。
2. **`go-plugin` 线协议精确对齐**：`test_handshake.py` 断言握手行第 6 段不含 `=` 字符、`Health.Check(service="plugin")` 返回 `SERVING`、`GRPCController.Shutdown` 触发优雅停机、握手后 `print("noise")` 落入 `stderr` 不污染 `stdout`。
3. **测试门禁**：在 `nib/sdk/python` 下执行 `uv run pytest` 全绿。
