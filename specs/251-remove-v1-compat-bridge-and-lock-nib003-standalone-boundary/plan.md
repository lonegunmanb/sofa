# Implementation Plan: Slice 251

## Old-Path Parity Table

| Old path | New path | Production caller | Test |
|---|---|---|---|
| `nib/` imports `github.com/lonegunmanb/sofa/pkg/...` | only `github.com/lonegunmanb/sofa/nib/...` allowed; `[NIB003]` | `tools/linters/nibboundary/analyzer.go` | `TestNibBoundary_RejectsForbiddenImports`, `TestNibBoundary_RejectsNIB003OuterSofaImports`, `TestNibBoundary_AllowsValidImportsAndIgnoresNonNibPackages` |
| `pkg/harnessplugin` v1 handshake/plugin | `nib/sdk/go` `sdk.Handshake`/`sdk.PluginName`/`v2GRPCPlugin` | `nib/harness/runtime/client.go` `baseClientConfig`/`startPluginClientOnce` | runtime client/handshake tests, loopbackplugin |
| `GRPCSession` + `nib/harness/runtime/v1_bridge.go` | `v2GRPCSession` (`turn_driver_v2.go`) only | `client.go` `Open` returns `newV2GRPCSession` | `turn_driver_v2_test.go`, `client_tool_completion_test.go` |
| `OpenerOptions.V2Only` negotiation + v1 fallback | v2-only `baseClientConfig`/dispense | `client.go` `newPluginClientConfig`/`startPluginClientWithOptions` | `TestNewClientConfigProtocolSelection`, `TestCapabilitiesRejectsLegacyOrIncompleteManifest` |
| v1 `GetCapabilities`/`OpenSession`/proto error converters | v2 RPCs + v2 converters | `client.go` `getCapabilitiesRPC`/`openSessionRPCV2`/`fromProtoErrorV2` | runtime tests |
| `nib/session` protocol<2 legacy manifest / anonymous hooks | require ProtocolVersion==2 + non-empty BuiltinTools | `nib/session/turn_gate_adapter.go` `newTurnGateAdapter`/`builtinManifest` | session slice249/250/251 tests |
| `pkg/grpcutf8` | `nib/grpcutf8` (aliases in `pkg/grpcutf8`) | `nib/harness/runtime/client.go`, `nib/worker/executor/process/{plugin,runtime}.go`, `cmd/sofa-executor/main.go` | grpcutf8 tests, executor tests |
| `proto/nib/executor/v1` + `pkg/nibexecutor/v1` pb | `nib/proto/nib/executor/v1` + `nib/pkg/nibexecutor/v1` | `nib/worker/executor/process/*`, outer aliases in `pkg/nibexecutor/v1` | process + grpccontrol tests, `cmd/sofa-executor` |
| `pkg/harnessplugin` + `proto/sofa/harness/v1` | deleted | none | compile/grep gates; `TestCapabilitiesRejectsLegacyOrIncompleteManifest` |
| test plugins v1 (`loopback`, `capprobe` x2, `scripted`) | `nib/sdk/go` v2 + `harnessv2` | test binaries | runtime/sandbox/runner integration tests |
| codex plugin `pkg/harnessplugin` + sofa go.mod | `nib/sdk/go` v2, zero sofa | `plugins/sofa-harness-codex/cmd/...` | codex plugin tests + go.mod grep |
| codex manual `noteSync`/`postToolExchange`/`bindItem` ledgers + raw `stream.Send` | `nib/sdk/go` `TurnForwarder` + `PipeChannel` + `PreFlushHook`; native `tool_call_id` / `ObservationChannel` / `subagent_id` forwarded verbatim | `plugins/sofa-harness-codex/internal/server/server.go` | codex adversarial tests (native ID, cross-channel, missing ID, flush ordering) |

## Verification Commands
- `go run ./cmd/nibboundary ./nib/...`
- `go list -f '{{join .Imports "\n"}}' ./nib/... | grep '^github.com/lonegunmanb/sofa' | grep -v '^github.com/lonegunmanb/sofa/nib'` (empty)
- `grep -rn "github.com/lonegunmanb/sofa" plugins/sofa-harness-codex/go.mod plugins/sofa-harness-copilot/go.mod` (zero root module)
- `go test -race -count=1 ./tools/linters/nibboundary/... ./nib/harness/runtime/... ./nib/session/... ./nib/worker/executor/... ./internal/sandbox/runtime/... ./internal/worker/runner/... ./internal/server/... ./internal/actor/run/...`
- `cd plugins/sofa-harness-codex && go test -race ./...`; `cd plugins/sofa-harness-copilot && go test -race ./...`
- `SOFA_FULL_QUALITY=1 go run ./scripts/check-go-quality.go`

## Adversarial Matrix Notes
- Encoding/bounds: runtime UTF-8 sanitization tests moved to harnessv2; grpcutf8 tests under nib.
- Fail-closed/nil: v1 capabilities (ProtocolVersion 1 / empty BuiltinTools) rejected; unknown plugin dispense fails.
- Backward compat/sibling isolation: outer `pkg/nibexecutor/v1` + `pkg/grpcutf8` aliases keep `cmd/sofa-executor`
  compiling; no changes to copilot/agy/claude plugin modules.
- Stale/out-of-order: v2 turn driver ordering (FlushAck before turn events) tests preserved.
