# Tasks — Slice 229

- [x] T001 Red: add failing `server_test.go` coverage for main-session vs sub-agent `ContextPressure` filtering, `AssistantUsageData` fallback, late `compaction_complete` after `session.idle`, `PostToolUse` additional context, `ToolCategory`/`command_preview`, deny-context fallback, and capabilities fields; run plugin tests and confirm expected failure.
- [x] T002 Create `plugins/sofa-harness-copilot/internal/server/telemetry.go` with `classifyCopilotTool`, command-preview extraction, sub-agent scope tracking/filtering, `ContextPressure` conversion, and cross-turn pending compaction notice.
- [x] T003 Wire `managedSession` telemetry and a persistent SDK event listener across OpenSession, ResumeSession, CloseSession, and RunTurn; preserve events arriving after `session.idle` and replay pending `SESSION_EVENT_KIND_COMPACTION_COMPLETED` as the next turn's first frame.
- [x] T004 Update `server.go` event mapping (`fillProtoSessionEvent` / `toProtoSessionEvents`), `GetCapabilities`, `PreToolUseRequest` category/preview, deny-reason additional-context fallback, and `PostToolUseAck.AdditionalContext` propagation.
- [x] T005 Green: run `(cd plugins/sofa-harness-copilot && go test ./... -count=1)` until all new and existing tests pass.
- [x] T006 Refactor for complexity gates and run `gofmt`, `go vet`, plugin tests, and `go run ./scripts/check-go-quality.go`.
- [x] T007 Write the factual implementation and verification summary to `/.sofa/artifacts/summary.md`.
- [x] T008 Red: add regression tests for an inter-turn compaction callback overlapping turn-2 startup, child-attributed compaction during and between turns, and root compaction preservation while a child is active; run the targeted tests and confirm the ordering/attribution failures.
- [x] T009 Add a session-level `eventMu` ordering gate serializing `handleSDKEvent`, `RunTurn` activation/pending replay, and `clearActiveTurn` so pending compaction notices are always the first frame before a new turn is exposed to callbacks.
- [x] T010 Filter explicit `SessionEvent.AgentID` child-attributed compaction in both `fillCoreSessionEvent` and `observeInterTurnEvent` without suppressing root completions while a sub-agent is active.
- [x] T011 Green/refactor: run plugin tests, `-race` tests, `go vet`, formatting, and `go run ./scripts/check-go-quality.go`; update slice summary artifacts.
