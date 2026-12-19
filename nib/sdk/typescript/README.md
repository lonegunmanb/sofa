# `@nib/harness-sdk` — TypeScript Thin Forwarder SDK

Standalone TypeScript SDK for `nib.harness.v2` go-plugin harnesses:

- `src/handshake.ts` — go-plugin AutoMTLS handshake (RSA-4096 server cert, unpadded
  base64 DER handshake field, `grpc.health.v1` service `"plugin"`,
  `/plugin.GRPCController/Shutdown`, env scrubbing, stdout redirection).
- `src/forwarder.ts` — single-source FIFO `PipeChannel`, Promise-chain serialized
  `TurnForwarder`, hook/tool RPC routing, and automatic `FlushRequest -> FlushAck`.
- `src/manifest.ts` — `buildCapabilities` validator and dynamic `HostToolNamespace`.
- `examples/echo-harness.ts` — cross-platform reference plugin with POSIX
  `bin/nib-harness-echo` and Windows `bin/nib-harness-echo.cmd` launchers.

## Scripts

```sh
npm install
npm test
npm run build
npm pack --dry-run
```
