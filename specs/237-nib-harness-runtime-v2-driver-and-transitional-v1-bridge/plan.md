# Slice 237 Implementation Plan

## Approach

1. Extend `nib/harness/runtime/types.go` with v2 metadata types while keeping all v1 fields intact.
2. Add `turn_driver_v2.go`: dedicated `Recv` goroutine, bounded frame queue, single-order dispatcher, direct `FlushAck` waiter map, and concurrent host-tool execution with serialized stream writes.
3. Add `v1_bridge.go` containing the transitional v1 client adapter and v1 turn runner (`TODO(slice-251): delete`).
4. Update `GRPCClientOpener` to carry both v1 and v2 capability snapshots, auto-select v2 when the plugin handshake/capability protocol indicates v2, and otherwise use the v1 bridge. Keep `NewGRPCClientOpener(harnessv1.AgentHarnessClient)` for existing tests and expose `Capabilities().BuiltinTools`.
5. Add configurable binary prefixes to installer `ResolveOptions` and both lock (`LockOptions`) and installer paths; default probe order is `nib-harness-` then `sofa-harness-`, preserving legacy lock asset filenames and `sofa-harness-` fallback. Propagate configured prefixes through checksum discovery, lock creation/read/validation, cache reuse, and remote asset resolution.
6. Add `turn_driver_v2_test.go` with a real loopback gRPC `harnessv2.AgentHarnessServer` harness plus prefix-probing tests.
7. QC-001/QC-002 repair: preserve the v2 `NIB_HARNESS_PLUGIN` handshake cookie in container/exec launch env and sandbox handshake validation while retaining host-env filtering; thread configured prefixes through every lock/installer path.

## Old-Path Parity Table

| Existing surface | Old behavior | New behavior / mitigation |
| --- | --- | --- |
| `NewGRPCClientOpener(harnessv1.AgentHarnessClient)` | Wraps v1 gRPC client directly | Same signature; routes through `v1_bridge.go` |
| v1 `startPluginClient` handshake (`SOFA_HARNESS_PLUGIN`/protocol 1) | Dispenses `harnessplugin.GRPCPlugin` | Auto-detects protocol 1 and keeps exact v1 dispense path via `v1_bridge.go` |
| `Capabilities().ProtocolVersion` on v1 | Reports 1 | Preserved by v1 capability mapping |
| v1 `RunTurn` frame ordering/frames/events | Existing `GRPCSession` behavior | Preserved unchanged behind `v1_bridge.go` |
| v1 `Open`, `Abort`, `Resume`, `ReadMCPResource`, `Close` | Existing RPCs/validation | Preserved via bridge adapter |
| Existing v1 error helpers (`IsUnsupportedCapability`, `IsSessionNotFound`) | Unwrap `HarnessError` | Shared mapping kept intact |
| Existing JSON/REST fields | No change | No type field removals; only additive `Capabilities.BuiltinTools` |
| Installer `ResolveOptions` literal | Fields unchanged defaults | Additive `BinaryPrefix`/`BinaryPrefixes`; default probes `nib-harness-` then `sofa-harness-` |
| Container/exec handshake env | Filtered env kept only `SOFA_HARNESS_PLUGIN` and `PLUGIN_*`; sandbox rejected v2 cookie | `buildContainerHandshakeEnv` and `validateHandshakeEnvEntry` permit `NIB_HARNESS_PLUGIN`; host base env sanitizer strips both cookies, retaining secret filtering |
| Lock read/validation/checksum/resolution | Default `sofa-harness-`/`nib-harness-` prefixes only | `LockOptions` exposes configurable prefixes and propagates them through read, validation, checksum discovery, cache reuse, and resolution, with defaults preserved |
| Lock asset validation/checksums | `sofa-harness-<name>_<os>_<arch>.zip` | Accepts both `nib-harness-` and `sofa-harness-` asset names for compatibility; old names still valid |
| `installer.Prepare` local search | Only `sofa-harness-<name>` | Probes each configured/default prefix in order; falls back to legacy `sofa-harness-` |
| Existing tests (`bridge_test.go`, `bridge_integration_test.go`, `client_fork_test.go`, `grpc_utf8_test.go`) | Pass on v1 | Must pass unmodified |

## Verification

- Targeted new v2 driver test then full `go test -race ./nib/harness/...`.
- `go run ./cmd/nibboundary ./nib/...`.
- `golangci-lint run ./nib/harness/...` and quality gate.

