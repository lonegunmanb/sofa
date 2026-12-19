# Feature Specification — Slice 242: TypeScript Thin Forwarder SDK in `nib/sdk/typescript`

## Summary

Create a standalone, publishable npm package `@nib/harness-sdk` at `nib/sdk/typescript` that implements the `nib.harness.v2` go-plugin AutoMTLS handshake, a thin ordered forwarder (`TurnForwarder` + single-source FIFO `PipeChannel`), capability/manifest validation, and a cross-platform reference plugin `echo-harness` (POSIX `bin/nib-harness-echo` + Windows `bin/nib-harness-echo.cmd`).

## Requirements

1. **Standalone npm package**: `nib/sdk/typescript/package.json` declares `@nib/harness-sdk` with its own build/test scripts and local proto copy; no dependency on the workspace `web/node_modules`. `npm pack --dry-run` includes `dist/`, `bin/`, and `proto/`.
2. **Handshake and AutoMTLS (`src/handshake.ts`)**:
   - Cookie check `NIB_HARNESS_PLUGIN === "nib-harness-v2"`; `PLUGIN_PROTOCOL_VERSIONS` must include `2` when set.
   - Container TCP mode (empty `PLUGIN_UNIX_SOCKET_DIR`, `PLUGIN_MIN_PORT === PLUGIN_MAX_PORT`) binds `0.0.0.0:<port>` and requires `PLUGIN_CLIENT_CERT`. Otherwise Unix socket in `PLUGIN_UNIX_SOCKET_DIR` or SDK-owned temp dir cleaned up on shutdown.
   - RSA-4096 self-signed server cert, SHA256WithRSA; mTLS verifies the client certificate from `PLUGIN_CLIENT_CERT` (compatible with go-plugin's ECDSA P-521 client certificate).
   - Handshake line `1|2|<unix|tcp>|<addr>|grpc|<unpadded base64 DER>`; handshake field 6 matches `/^[A-Za-z0-9+/]+$/` (zero `=`).
   - Registers `grpc.health.v1.Health` service `"plugin"` (and `""`) as SERVING (never `"agent_harness"`), plus `/plugin.GRPCController/Shutdown`.
   - After emitting handshake, redirects `process.stdout` writes to stderr and scrubs `NIB_HARNESS_PLUGIN` and all `PLUGIN_*` from `process.env`.
3. **Manifest (`src/manifest.ts`)**: `buildCapabilities` validates `protocolVersion === 2`, non-empty unique builtin tool names, no `TOOL_CATEGORY_UNSPECIFIED`; dynamic `HostToolNamespace` defaulting to `"nib_host"` with `mcp__<namespace>__<tool>` prefixing and no `"sofa"` hardcoding, without double-prefixing.
4. **Forwarder (`src/forwarder.ts`)**: single-source FIFO `PipeChannel<T>`; Promise-chain serialized single-writer stream sends; hook/tool RPC routing keyed by generated `hook_call_id` and preserved `tool_call_id` (empty stays `""`); automatic `FlushRequest -> FlushAck` ordered as `preFlushHook -> drain backlog -> FlushAck`.
5. **Reference plugin (`examples/echo-harness.ts`)**: `harness_name = "echo-harness"`, `protocol_version = 2`, non-empty builtin tools, `supports_session_fork = false` (non-empty `fork_from_session_id` returns `UNSUPPORTED_CAPABILITY` / 422), normalizes empty `host_tool_namespace` to `"nib_host"`, forwards all tool pre/post hooks, executes tools, invokes host tools through `InvokeHostTool`, emits `MODEL_STEP_STARTED` only at main model step start, handles `FlushRequest`, `AbortTurn`, and `CloseSession`.
6. **Dual-platform launchers**: build generates executable POSIX `bin/nib-harness-echo` and Windows `bin/nib-harness-echo.cmd` pointing at `dist/examples/echo-harness.js`.
7. **Graceful skip**: any Go interop test skips with `t.Skip` when `node` or TS build artifacts are unavailable.

## Acceptance Criteria

- `cd nib/sdk/typescript && npm test` passes.
- `npm run build` produces `dist/` plus both launchers.
- `npm pack --dry-run` lists the self-contained package contents.
- Go interop test launches the TS echo-harness through real `go-plugin` AutoMTLS and skips gracefully without Node.
