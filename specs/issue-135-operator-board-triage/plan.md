# Plan — Issue 135

## Files

1. `internal/worker/runner/revise_triage.go`
   - Add `reviseTriageOperatorBoardMessagesMaxBytes = 4 << 10`.
   - Add `OperatorBoardMessages string` to `ReviseTriagePromptInput`.
   - Extend `untrustedClosingTagPattern` with `operator_board_messages`.
   - Render the optional `<operator_board_messages>` fence in `BuildReviseTriagePrompt`.
   - Add binding operator-waiver rule to the rubric.

2. `internal/worker/runner/revise_triage_phase.go`
   - Populate `OperatorBoardMessages` in `buildReviseTriageInput` via a fail-open collector that
     omits the section when no control plane is wired or the fetch fails.

3. `internal/worker/runner/revise_triage_context.go`
   - Add `formatReviseTriageOperatorBoardMessages` (filter → chronological sort → redact each
     full message → escape closing tags and measure final byte cost → newest-first budget
     selection → UTF-8-safe truncation) and the fail-open `WorkerRunner` board fetch helper.

4. `internal/worker/runner/revise_triage_operator_board_test.go`
   - Table-driven filtering tests, security/bounds tests, fail-open test, and end-to-end
     `runReviseTriageGate` wiring test.

5. `internal/worker/runner/types.go`
   - Mirror normalized `HumanInterjection.Source` onto the local conversation timeline via
     `appendTimelineEntryWithSourceLocked`, preserving MCP vs human provenance.

6. `internal/worker/runner/sofa_worker_executor.go`
   - Override `attemptScopedControlPlane.ListConversation` to drain pending runtime decisions into
     the base local mirror without consuming per-role delivery obligations before taking the
     triage snapshot.

7. `proto/nib/executor/v1/executor.proto` & `pkg/nibexecutor/v1/executor.pb.go`
   - Add `source_kind = 5` and `source_client_name = 6` to `Decision` and regenerate bindings.

8. `nib/worker/executor/process/runtime.go`
   - Serialize `SourceKind` and `SourceClientName` in `DrainDecisions`.

9. `cmd/sofa-executor/main.go`
   - Deserialize `SourceKind` and `SourceClientName` in `grpcDecisionClient.DrainDecisions`.

10. `nib/worker/executor/process/runtime_provenance_test.go`,
    `internal/worker/runner/revise_triage_operator_board_transport_test.go`, and
    `cmd/sofa-executor/main_test.go`
    - Exercise provenance across the real process runtime gRPC server/client drain boundary and
      verify MCP exclusion plus human-waiver inclusion in triage.

## Production Wiring

`runQCRoundPhase` (`internal/worker/runner/run_phases.go`) calls `runReviseTriageGate`, which
calls `buildReviseTriageInput`; `buildReviseTriageInput` now populates
`ReviseTriagePromptInput.OperatorBoardMessages` from the node `ControlPlane.ListConversation`
(backed by `LocalNodeControlPlane.ListConversation` in standalone and
`RemoteNodeControlPlane.ListConversation` in Dapr mode, through
`attemptScopedControlPlane.ListConversation` in the nib executor path). Board posts accepted by
`internal/server/handlers.go` are delivered through `internal/server/nib_task_decision.go` into the
worker decision queue; the snapshot override drains them into the local mirror with provenance
preserved before triage reads the conversation. In standalone mode, provenance (`SourceKind`,
`SourceClientName`) crosses the `DrainDecisions` gRPC boundary from `taskDecisionRuntime` through
`nib/worker/executor/process/runtime.go` and `cmd/sofa-executor/main.go`.
`BuildReviseTriagePrompt` renders the collected values into the triage prompt.

## Old-Path Parity Table

| Old path | Preserved behavior | Test |
| --- | --- | --- |
| `PriorHumanDecisions` from `st.boardConversation` | Unchanged | `TestReviseTriagePhase_ContextIncludesWorkerGitAndPriorDecisions` |
| Existing closing-tag escaping | Extended, not weakened | `TestBuildReviseTriagePrompt_V3CapsEscapesAndUTF8Safety` |
| Existing rubric rules | All retained; one rule added | `TestBuildReviseTriagePrompt_AntiPedanticCalibration` |
