# Implementation Plan: Slice 249

## Old-Path Parity Table

| Old path | New path | Production caller | Test |
|---|---|---|---|
| go.mod require sofa | nib/sdk/go replace/require | `plugins/sofa-harness-copilot/go.mod:5` | `go list -m all` zero-sofa assert |
| harnessplugin.Serve v1 | nib/sdk Serve/plugin v2 | `cmd/sofa-harness-copilot/main.go:4` | `nib harness verify` static audit |
| harnessv1 types | harnessv2 types | `internal/server/{errors.go,sdk_iface.go,telemetry.go,server.go}` | plugin tests |
| GetCapabilities v1 literal | `nibsdk.CapabilitiesBuilder` + `copilotBuiltinTools()` (57 tools incl. task/tool_search_tool/shell companions) | `internal/server/server.go:310`, `telemetry.go:81` | `TestGetCapabilities`, verify `builtin_tools_*` |
| activeTurn.sendFrame local ledgers | `TurnForwarder` + `PipeChannel` | `server.go:264` `newActiveTurn`, `server.go:553` `RunTurn` | `TestCopilotServer_IdleFlushRequestBeforeStartTurn`, `TestSlice249Copilot_RealTurnGateConcurrentBashOutOfOrderAndRefill` |
| host frame receive loop direct send | `TurnForwarder.HandleHostFrame` | `server.go:633` `readTurnFrames` | idle flush + hook decision tests |
| idle FlushRequest ordering | synchronous `HandleFlushRequest` before StartTurn | `server.go:614` `readStartTurnRequest` | `TestCopilotServer_IdleFlushRequestBeforeStartTurn` |
| fallback `hook-tc-*` synthesis | `ToolCallId=""` forwarded verbatim | `server.go:1452` `handlePreToolUse`, `server.go:1564` `sendPostToolUse` | `TestCopilotServer_ParallelToolCallsKeepRealToolCallID`, `TestCopilotServer_ModifiedArgumentsRoundTrip` |
| `claimToolCallID`/`pendingStarts`/`inflightTools` | deleted; TurnGate cross-channel correlation | hooks + `ActiveToolCalls` host gate | `TestSlice249Copilot_RealTurnGateConcurrentBashOutOfOrderAndRefill` |
| `markSkippedSubagentRead`/`skippedSubagent*` | deleted; forward hook with `SubagentId` | `server.go:1414` hooks (`SubagentId` derivation) | `TestCopilotServer_SubagentHooksForwardedStatelessly` |
| `turn.registerTool`/`deliverTool` | `TurnForwarder.InvokeHostTool` | `server.go:1367` `makeHostToolHandler`, `server.go:1388` | host tool tests |
| direct stream event send | `PipeChannel` FIFO + `RegisterFramePipe` | `server.go:274`, `server.go:698` `turnStreamState.forward` | stream event tests + `TestSlice249Copilot_RealTurnGateConcurrentBashOutOfOrderAndRefill` |
| main-session model step missing | `MODEL_STEP_STARTED` on `AssistantTurnStartData`; explicit AgentID/ParentToolCallID child attribution | `server.go:1670` `toProtoSessionEvents`, `server.go:1709` `assistantTurnStartIsSubagent` | `TestCopilotServer_ModelStepStartedMainSessionOnly`, `TestCopilotServer_ModelStepStartedMainSessionDuringBackgroundChild` |
| raw args leaked secrets | per-session `secretScrubber` hook+stream parity | `telemetry.go:681` `scrubberForSession`, `server.go:713`, `server.go:1793` | `TestCopilotServer_SecretScrubberParityHooksAndStream` |
| ModifiedArgumentsJson dropped | A->A' forwarded to hook/stream; dual fingerprint bound to original TurnGate slot before rewrite returns | `server.go:1466`, `server.go:1574`, `server.go:1793`; `nib/session/turn_gate_adapter.go:956` `BindModifiedPreToolArguments`, `nib/session/gates.go:1377`, `nib/harness/runtime/turn_driver_v2.go:30`, `nib/session/runner.go:1658` | `TestCopilotServer_ModifiedArgumentsRoundTrip`, `TestSlice249Copilot_ModifiedArgumentsDualFingerprintPostMatch`, `TestSlice249Copilot_V2HookRewriteBindsTurnGateSlot` |

## Verification Commands
- `cd plugins/sofa-harness-copilot && go list -m all` (assert 0 `github.com/lonegunmanb/sofa`)
- `cd plugins/sofa-harness-copilot && go test -race ./...`
- `go test -race ./...`
- `go run ./cmd/nibboundary ./nib/...`
- `go run ./scripts/check-go-quality.go`
- `cd plugins/sofa-harness-copilot && go build -o /tmp/sofa-harness-copilot ./cmd/sofa-harness-copilot`
- `go build -o /tmp/fake-copilot ./internal/worker/runner/testdata/fakecopilot`
- `COPILOT_CLI_PATH=/tmp/fake-copilot go run ./cmd/nib harness verify --skip-llm-chaos /tmp/sofa-harness-copilot`

## Adversarial Matrix Notes
- Concurrency/stale duplicates: `TestSlice249Copilot_RealTurnGateConcurrentBashOutOfOrderAndRefill` (dual bash,
  out-of-order completion, duplicate late completion, slow-write workspace refill, zero slot theft).
- Config/fingerprint overlap: `TestCopilotServer_ModifiedArgumentsRoundTrip`,
  `TestSlice249Copilot_ModifiedArgumentsDualFingerprintPostMatch`,
  `TestSlice249Copilot_V2HookRewriteBindsTurnGateSlot` (production v2 hook/plugin wire + real TurnGate).
- Background-child/model-step overlap: `TestCopilotServer_ModelStepStartedMainSessionDuringBackgroundChild`.
- Fail-closed/nil seams: hook/host-tool allow/deny, unsupported fork 422 (`TestGetCapabilitiesReportsNoSessionFork`).
- Encoding/redaction extremes: `TestCopilotServer_SecretScrubberParityHooksAndStream`, existing utf8/tool summary tests.
- Backward compat/sibling isolation: `TestBuildBundleOSFlagOutputNaming` temp-module copy rewrite; zero Python plugin edits.
