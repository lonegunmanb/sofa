# Plan — Slice 229

## Technical Context

- Plugin module: `plugins/sofa-harness-copilot` (`github.com/lonegunmanb/sofa-harness-copilot`)
- Server implementation: `plugins/sofa-harness-copilot/internal/server/server.go`
- New telemetry module: `plugins/sofa-harness-copilot/internal/server/telemetry.go`
- Tests: `plugins/sofa-harness-copilot/internal/server/server_test.go`
- Copilot SDK: `github.com/github/copilot-sdk/go v1.0.19`
- Harness protocol: `github.com/lonegunmanb/sofa/pkg/harnessplugin/v1` (slice 219 fields already generated)

## Approach

1. **Red**: Add tests in `server_test.go` for:
   - main `SessionUsageInfoData` pressure plus sub-agent usage suppression;
   - `AssistantUsageData` fallback with and without configured limits, and
     `ParentToolCallID` suppression;
   - `SessionCompactionCompleteData` delivered in-turn and 5 ms after
     `session.idle` across a turn boundary, asserting replay as turn 2's first
     event;
   - `bash` `TOOL_CATEGORY_EXEC` + `command_preview`, `view`/`edit` category
     mapping, and 4096-byte command truncation;
   - `PostToolUseAck.AdditionalContext` propagation and deny-reason context
     fallback;
   - capabilities reporting `INLINE`, `SupportsPostToolContext=true`, and
     `SupportsSessionFork=false`.
   Run the Copilot plugin tests and confirm they fail for the missing behavior.

2. **Telemetry extraction**: Create `telemetry.go` with small pure helpers:
   - `classifyCopilotTool` and `extractCommandPreview`;
   - `copilotTelemetry` holding configured window limits, active sub-agent
     set, `sawUsageInfo`, and `atomic.Bool` pending compaction notice;
   - sub-agent event/scope detection and raw JSON metadata fallback;
   - `buildContextPressure`, `sessionUsageContextPressure`, and
     `assistantUsageContextPressure`.

3. **Server integration**:
   - Extend `managedSession` with `telemetry *copilotTelemetry` and persistent
     SDK listener fields; attach/detach the listener in `replaceSDK`, resume,
     and cleanup paths.
   - Carry `turnStreamState` on `activeTurn` so the persistent listener routes
     active-turn events to the current stream and inter-turn compaction events
     to the pending notice.
   - Replay a pending compaction completion as the first frame of the next
     `RunTurn` and mark a turn completed before emitting the terminal result.
   - Update `toProtoSessionEvents` / `fillProtoSessionEvent` to map
     `SessionCompactionCompleteData`, emit `CONTEXT_PRESSURE` for main
     `SessionUsageInfoData` and fallback `AssistantUsageData`, and suppress
     sub-agent pressure.
   - Populate `GetCapabilities` new fields and `PreToolUseRequest` category /
     command preview, append deny context safely, and propagate `PostToolUseAck`
     additional context into SDK hook outputs.

4. **Refactor and verify**: Keep production functions within `funlen <= 80`
   and `gocognit <= 30`; run `gofmt`, the Copilot plugin test suite, and
   `go run ./scripts/check-go-quality.go`.

5. **QC rework — compaction ordering and child attribution**:
   - Add `managedSession.eventMu` to serialize `handleSDKEvent` routing,
     `RunTurn` activation (`activateTurn`), and turn completion
     (`clearActiveTurn`).
   - In `activateTurn`, hold `eventMu` while consuming and sending any pending
     compaction notice, and only call `setActiveTurn` after that send succeeds.
     Callback forwarding can therefore never precede the replayed notice.
   - Add `isExplicitSubagentEvent` checking `SessionEvent.AgentID`. Apply it to
     `SessionCompactionCompleteData` in both `fillCoreSessionEvent` and
     `observeInterTurnEvent`; never consult the ambient active-sub-agent set for
     compaction so root completions survive an active child.
   - Add deterministic regression tests
     `TestCopilotServer_CompactionCompleteOverlappingNextTurnStart` and
     `TestCopilotServer_ChildCompactionAttribution` covering overlap, child
     events during/between turns, and root preservation with an active child.

## Constitution Check

- **Spec-first**: This spec/plan/tasks triplet is authored before production
  edits.
- **TDD**: Failing tests are written and executed before implementation.
- **Pure core + real boundaries**: Classification and pressure calculation are
  pure helpers; hook and streaming behavior is exercised through the real
  in-process gRPC server and fake SDK session boundary.
- **Complexity gates**: Function-level helper decomposition keeps all modified
  and added production functions under `.golangci.yml` limits without
  `//nolint`.
- **Parallel sibling isolation**: Only `plugins/sofa-harness-copilot/**` and
  `specs/229-plugin-copilot-usage-compaction-order-and-tool-category/**` are
  changed.
