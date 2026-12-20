# Slice 249 Specification: Migrate sofa-harness-copilot to nib/sdk/go v2 stateless forwarder

## Goal
Decouple `plugins/sofa-harness-copilot` from the `github.com/lonegunmanb/sofa` root module and replace all local
tool pairing / fake-ID machinery (`hook-tc-*`, `claimToolCallID`, `pendingStarts`, `inflightTools`,
`markSkippedSubagentRead`, `hasPendingStartFor`, subagent read blacklists) with the stateless
`nib/sdk/go` (`TurnForwarder` + `PipeChannel` + `harnessv2`) forwarder architecture.

## Scope / Files
- `plugins/sofa-harness-copilot/go.mod` + `go.sum`: remove `require github.com/lonegunmanb/sofa`; depend on
  standalone `github.com/lonegunmanb/nib/sdk/go` (`replace ... => ../../nib/sdk/go`).
- `cmd/sofa-harness-copilot/main.go`: serves `server.New()` through `nib/sdk/go`.
- `internal/server/{errors.go,sdk_iface.go,telemetry.go,server.go}`: switch types to
  `github.com/lonegunmanb/nib/sdk/go/harnessv2`; add full Copilot `BuiltinTools` manifest, secret scrubber,
  v2 capabilities, stateless `TurnForwarder`/`PipeChannel` runtime.
- `internal/server/*_test.go`: migrate to harnessv2 and add v2 stateless regression coverage.
- Supporting compatibility: `nib/session/slice249_copilot_turngate_regression_test.go` connects the **real**
  `nib` `GateController`/TurnGate (root module, because iron rule 3 forbids the plugin module from importing
  the `sofa` root module); `examples/examples_test.go` rewrites the relative `nib/sdk/go` replace path for its
  temp-module copy; `nib/sdk/go/typescript_interop_test.go` fixes its self-module import path.

## Core Contracts
1. Physical split: `cd plugins/sofa-harness-copilot && go list -m all` has zero `github.com/lonegunmanb/sofa`.
2. `GetCapabilities` uses `sdk.CapabilitiesBuilder`, `ProtocolVersion=2`, full Copilot `BuiltinTools`
   manifest (READ/WRITE/EXEC/META, main tools `ExpectsStreamStart=true`, path arg keys).
3. Hooks (`OnPreToolUse`/`OnPostToolUse`/`OnPostToolUseFailure`) forward with
   `ObservationChannel_OBSERVATION_CHANNEL_HOOK`, `ToolCallId == ""` (never synthesized), sanitized
   `arguments_json`, real `ExitCode`/`HasExitCode`, and `SubagentId` only for subagent hooks.
4. Stream events flow through `sdk.PipeChannel` FIFO with `channel = STREAM` (recorded in raw event metadata),
   real `tool_call_id`, sanitized args; main-session `*sdk.AssistantTurnStartData` emits
   `SESSION_EVENT_KIND_MODEL_STEP_STARTED`.
5. Host tool calls use `TurnForwarder.InvokeHostTool`, preserving the real invocation ID verbatim.
6. `RunTurn` routes all host frames to `TurnForwarder.HandleHostFrame`; idle `FlushRequest` before `StartTurn`
   is answered synchronously through `HandleFlushRequest` so `FlushAck` strictly precedes turn events.
7. No local read-only blacklist, fake ID generator, or dual-observer cache remains in the plugin.

## Acceptance Evidence
- Real TurnGate concurrent dual `bash` out-of-order completion zero slot theft + slow write refill:
  `TestSlice249Copilot_RealTurnGateConcurrentBashOutOfOrderAndRefill` (`nib/session`).
- `ModifiedArgumentsJson` A->A' dual-fingerprint pairing + empty-ID post settlement:
  `TestSlice249Copilot_ModifiedArgumentsDualFingerprintPostMatch` (`nib/session`), real v2 hook/plugin wire
  binding `TestSlice249Copilot_V2HookRewriteBindsTurnGateSlot` (`nib/session`), and plugin wire round-trip
  `TestCopilotServer_ModifiedArgumentsRoundTrip` (`internal/server`).
- Plugin v2 behavior: `TestGetCapabilities`, `TestCopilotServer_ParallelToolCallsKeepRealToolCallID`,
  `TestCopilotServer_SubagentHooksForwardedStatelessly`, `TestCopilotServer_IdleFlushRequestBeforeStartTurn`,
  `TestCopilotServer_ModelStepStartedMainSessionOnly`, `TestCopilotServer_ModelStepStartedMainSessionDuringBackgroundChild`
  (main-session step preserved during active background child), `TestCopilotServer_SecretScrubberParityHooksAndStream`.
- Stream redaction qualification: typed `ArgumentsJSON`/preview are scrubbed; raw `RawSdkEventJson` is marshaled
  before typed scrubbing (v1 parity) and raw payload scrubbing is follow-up hardening.
- `go list -m all` zero sofa; plugin `go test -race ./...`; root `go test -race ./...`;
  `go run ./cmd/nibboundary ./nib/...`; `go run ./scripts/check-go-quality.go`;
  `COPILOT_CLI_PATH=/tmp/fake-copilot go run ./cmd/nib harness verify --skip-llm-chaos /tmp/sofa-harness-copilot`.
