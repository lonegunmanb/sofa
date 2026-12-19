# Stage 14 Slice 241 — Python Thin Forwarder SDK (`nib/sdk/python`)

## Summary

Create a self-contained PEP 517 Python package `nib-harness-sdk` (import name `nib_harness_sdk`) under `nib/sdk/python` that eliminates duplicated go-plugin handshake and proto code from Python plugins and provides the single stateless-forwarder base for standalone Python harness plugins.

## Requirements

1. **Standard PEP 517 package (`nib/sdk/python/pyproject.toml`)**
   - Distribution name `nib-harness-sdk`, import package `nib_harness_sdk`, build backend `setuptools.build_meta`.
   - Dependencies: `grpcio`, `grpcio-health-checking`, `protobuf`, `cryptography` (dev: pytest/pytest-asyncio).
   - Must build a standard wheel offline with `uv build` containing no `sofa` string constants and no `../../` repo-relative `sys.path` hacks.
2. **`go-plugin` AutoMTLS five hard requirements (`handshake.py`)**
   - Python stdlib `ssl.SSLContext` mTLS frontend issuing an **RSA-4096** server certificate (SHA-256, self-signed CA, SAN `localhost`/`127.0.0.1`/`0.0.0.0`) and accepting go-plugin's **ECDSA P-521** client certificates, forwarding over loopback RSA-4096 mTLS to a `grpc.aio.server()` backend.
   - Register `grpc.health.v1.Health` service names **`"plugin"`** and `""` as `SERVING` (never `"agent_harness"`).
   - Register `/plugin.GRPCController/Shutdown` for graceful plugin shutdown.
   - Handshake line `<core>|<app>|<unix/tcp>|<addr>|grpc|<server_cert_der_b64>` uses unpadded RawStd Base64 (strip trailing `=`).
   - Validate `NIB_HARNESS_PLUGIN=nib-harness-v2` and protocol version `2`; support Unix Domain Socket (including SDK-owned temp dir cleanup) and container fixed-port `0.0.0.0:<port>` TCP; after emitting handshake call `scrub_plugin_env()` (`NIB_HARNESS_PLUGIN` + all `PLUGIN_*`) and redirect `sys.stdout` to `sys.stderr`.
3. **Async ordered forwarder and automatic Flush barrier (`forwarder.py`)**
   - `AsyncPipeQueue`: single-source FIFO queue with `flush_barrier()` sentinel resolving only after all previously enqueued items were delivered.
   - `AsyncTurnForwarder`: single async write lock preserving frame order, request/response Future tables for hooks (`hook_call_id`) and host tool invocations (`tool_call_id`), APIs for pre/post tool observation, host tool invocation, events, model-step-started, turn result, and optional `pre_flush_hook` + full `flush_barrier()` before automatic `FlushAck{flush_id}`.
   - Empty `tool_call_id` is passed through verbatim (`""`) with no fabricated IDs; only RPC routing `hook_call_id` values are generated.
4. **Manifest and base servicer (`manifest.py`, `servicer.py`)**
   - Generated `nib.harness.v2` protobuf/gRPC stubs under `src/nib_harness_sdk/proto/nib/harness/v2/` with `__init__.py` files and proto-root bootstrap in `nib_harness_sdk/__init__.py`.
   - `BuiltinTool` v2 validator / `build_capabilities` enforcing `protocol_version = 2`, non-empty unique tool names, and no `TOOL_CATEGORY_UNSPECIFIED`.
   - Dynamic `HostToolNamespace` recognizing both `mcp__<ns>__` and `mcp_<ns>_` formats, defaulting empty namespace to `"nib_host"`, with zero `sofa` hardcoding.
   - `BaseHarnessServicer` inheriting v2 `AgentHarnessServicer` with host-tool-namespace normalization helper and safe default RPC behavior.
5. **Tests (`tests/test_handshake.py`, `tests/test_forwarder.py`)**
   - Assert RSA-4096 key size, unpadded DER handshake field (no `=`), real `Health.Check(service="plugin")` == SERVING, `GRPCController.Shutdown` graceful stop, stdout protection (`print("noise")` goes to stderr), P-521 client cert acceptance, negative handshake/env/port/version cases.
   - Assert multi-queue `FlushAck` causal ordering (`pre_flush_hook` frame -> queue barriers -> `FlushAck` strictly last), empty `tool_call_id` passthrough, manifest validation, and dynamic namespace dual-format recognition.
   - `uv run pytest` green in `nib/sdk/python`.

## Non-Goals / Constraints

- Do not modify `plugins/sofa-harness-claude` or `plugins/sofa-harness-agy` (deferred to slices 247–250).
- No `../../` relative source path magic; package must be self-contained.
- No P-256 certificates; no health service name `"agent_harness"`.
- No `sofa` string constants inside the package.
