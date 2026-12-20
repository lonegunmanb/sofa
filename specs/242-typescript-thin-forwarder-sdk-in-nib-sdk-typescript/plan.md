# Implementation Plan — Slice 242

## Old-Path Parity Table

| Old Path / Behavior | New Path / Behavior | Parity / Preservation | Verification |
| --- | --- | --- | --- |
| Go SDK `nib/sdk/go/plugin.go` handshake `1\|2\|<unix\|tcp>\|<addr>\|grpc\|<raw-b64-DER>` | TS SDK `nib/sdk/typescript/src/handshake.ts` emits identical line with unpadded base64 DER | Wire-compatible with stock `hashicorp/go-plugin` client and Go SDK tests | `handshake.test.ts`, `typescript_interop_test.go` |
| Go SDK RSA-4096 server cert + client cert verification; Unix insecure fallback when no `PLUGIN_CLIENT_CERT`; TCP mode requires client cert | TS SDK generates RSA-4096 self-signed cert via native keygen + node-forge X.509; grpc-js `createSsl` mTLS with `PLUGIN_CLIENT_CERT` as root | Stock go-plugin AutoMTLS works over Unix and container TCP | `handshake.test.ts`, `typescript_interop_test.go` |
| Go SDK health service `"plugin"` SERVING + `/plugin.GRPCController/Shutdown` | TS SDK registers `grpc.health.v1.Health` (`"plugin"`, `""`) and hand-registered `plugin.GRPCController` Shutdown | `Ping()` / `Kill()` / `Close()` compatibility | `handshake.test.ts` |
| Go SDK `ScrubPluginEnv()` + stdout redirected to stderr after handshake | TS SDK deletes `NIB_HARNESS_PLUGIN`/`PLUGIN_*` and redirects `process.stdout.write` to stderr after handshake line | No cookie/port leakage or stdout pollution | `handshake.test.ts` |
| Go SDK default host tool namespace `"nib_host"` and preserved explicit value | TS `manifest.ts` `normalizeHostToolNamespace` + `buildCapabilities` validator | Same default and validation semantics | `forwarder.test.ts` |
| Legacy plugins hardcode `mcp__sofa__` prefix | TS SDK dynamic `hostToolPrefix(namespace)` with `mcp__<ns>__<tool>` and anti-double-prefix guard | Zero `"sofa"` hardcoding; generic `nib_verify` namespace works | `forwarder.test.ts` |
| `proto/nib/harness/v2/harness.proto` | Copied to `nib/sdk/typescript/proto/nib/harness/v2/harness.proto` with local health proto | Self-contained `npm pack`; wire numbers unchanged | `npm pack --dry-run`, `handshake.test.ts` |
| Windows `exec.Command` cannot execute `.js` shebang directly | Build emits POSIX `bin/nib-harness-echo` and Windows `bin/nib-harness-echo.cmd` invoking `node ..\dist\examples\echo-harness.js`, plus npm `bin` Node entry `bin/nib-harness-echo.js` | Cross-platform executable launcher parity; npm `.bin` symlink/shim resolves JS regardless of platform | `gen-bin-wrappers.mjs`, `handshake.test.ts`, `typescript_interop_test.go` |
| POSIX default Unix socket listener | POSIX default stays Unix socket; Windows default (`MinPort=MaxPort=0`) selects loopback TCP ephemeral port and advertises actual bound port | Stock default go-plugin Windows client connects via TCP, POSIX via Unix socket | `handshake.test.ts` transport selection tests, `typescript_interop_test.go` |
| Go interop test depends on npm install | Default `go test ./nib/sdk/go/...` skips/omits cross-language test; opt-in `-tags=tsinterop` requires `node_modules/@grpc/grpc-js` and skips when absent | Clean checkout Go SDK test target independent of npm | `go test ./nib/sdk/go/...`, `go test -tags=tsinterop ./nib/sdk/go/...` |
| `FlushAck` after hook/drain regardless of failures | Emit `FlushAck` only after `preFlushHook` resolves and all queued writes succeed; hook/write failure rejects flush without ACK | Host never advances tool gate on failed backlog/fence | `forwarder.test.ts` failed hook + failed queued write tests |
| Correlation promises reject on abort during async write | Attach rejection handling at promise creation; abort/close cleanup consistent | No unhandled rejection crash | `forwarder.test.ts` async-writer abort test |
| RunTurn handler error via `call.destroy` | RunTurn sync/async failures finish through grpc-js server error `pendingStatus` path | Client receives non-OK gRPC status instead of deadline exceeded | `handshake.test.ts` real client error status test |
| Echo RunTurn leaves server half open | After turn result/drain closes server half and forwarder; graceful client half-close without premature close | EOF-draining clients complete normally | `handshake.test.ts` RunTurn EOF test, `typescript_interop_test.go` |
| Echo AbortTurn doesn't interrupt hook wait | Abort propagates to forwarder pending waits and re-checks cancellation before builtin side effects | No workspace mutation after `AbortTurn` returns | `handshake.test.ts` abort-then-allow test |
| Host tool bare metadata shadows builtin | Route by exact advertised model name: builtin checked first, host tools via qualified `mcp__<ns>__` names | Builtin PreToolUse policy preserved under namespace collisions | `handshake.test.ts` namespace collision test |
| Shutdown can orphan shell descendants | Spawn POSIX shell in own process group; terminate process tree on abort/shutdown (Unix `-pgid`, Windows `taskkill /T /F`); await shutdown hook | No orphan child processes after Shutdown | `handshake.test.ts` shutdown child PID test |
| EOF/provider incomplete treated as success | Chat requires non-null `finish_reason`; Responses requires `response.completed`; `response.incomplete`/premature EOF raise structured provider stream error | Incomplete provider output reported as turn error | `handshake.test.ts` SSE incomplete tests |
| Env scrub/stdout redirect asserted by source grep | Instrumented plugin fixture reports actual runtime env and logs after handshake; assert stdout only handshake, stderr gets app log | Wire-level verification of scrub and stdout boundary | `handshake.test.ts` instrumented fixture test |

## Design

- **Transport**: `@grpc/grpc-js` + `@grpc/proto-loader` server generated from the copied v2 proto; `grpc.health.v1.Health` and `plugin.GRPCController` registered alongside.
- **TLS**: native `crypto.generateKeyPairSync("rsa", {modulusLength: 4096})` combined with `node-forge` X.509 self-signed cert (`sha256WithRSAEncryption`), DER extracted for handshake, PEM passed to `ServerCredentials.createSsl`.
- **Forwarder**: `PipeChannel<T>` async FIFO; `TurnForwarder` pumps frames through a Promise chain (single writer); pending hook/tool RPC maps resolve on host frames; `FlushRequest` awaits `preFlushHook`, drains pending sends, then enqueues `FlushAck` in FIFO order.
- **Example plugin**: sessions stored in memory; OpenAI-compatible `/v1/chat/completions` or `/v1/responses` SSE client when provider `base_url` is configured; tool calls forwarded through PreToolUse/PostToolUse and host tools through `InvokeHostTool`; abort cancels active turn.
- **Launchers**: `scripts/gen-bin-wrappers.mjs` writes both launchers during build (`0755` on POSIX).

## Verification Strategy

- `cd nib/sdk/typescript && npm test` (vitest: handshake child-process tests, forwarder ordering/negative tests).
- `npm run build && npm pack --dry-run`.
- `go test -race -count=1 ./nib/sdk/go/...` including `typescript_interop_test.go` (graceful `t.Skip` without Node).

## Risks & Mitigations

- **Node-forge keygen slowness**: use native `crypto.generateKeyPairSync` then node-forge only for X.509 signing.
- **Windows launcher**: generated `.cmd` uses `%~dp0` relative path so both launchers invoke the same built JS artifact.
- **Missing Node in CI**: Go interop test checks `exec.LookPath("node")` and built artifacts and skips gracefully.
