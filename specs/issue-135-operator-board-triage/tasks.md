# Tasks — Issue 135

- [x] T001 Add `OperatorBoardMessages` field, budget constant, and extended closing-tag regex in `internal/worker/runner/revise_triage.go`.
- [x] T002 Render `<operator_board_messages>` fence only when non-empty and add binding operator-waiver rule to rubric.
- [x] T003 Implement operator board message filtering, chronological ordering, redact-before-truncate, UTF-8-safe budget selection, and fail-open fetch helper.
- [x] T004 Wire `OperatorBoardMessages` in `buildReviseTriageInput` from the node control plane.
- [x] T005 Add adversarial unit tests: author/target filtering, empty/whitespace omission, secret at truncation boundary, UTF-8 boundary, closing-tag injection, latest-message preservation, fetch fail-open.
- [x] T006 Add end-to-end `runReviseTriageGate` test asserting operator board messages reach the rendered prompt and rubric, plus no-wired-client fail-open coverage.
- [x] T007 Verify with `go test -race -count=1 ./internal/worker/runner/...` and `golangci-lint run ./internal/worker/runner/...`.
- [x] T008 Carry normalized caller source through `LocalNodeControlPlane.EnqueueInterjection` into timeline entries so runtime-delivered MCP posts cannot render as operator waivers.
- [x] T009 Escape closing tags and measure final escaped byte cost before newest-first selection so escaping expansion cannot evict the latest waiver.
- [x] T010 Synchronize pending runtime decisions in `attemptScopedControlPlane.ListConversation` without consuming per-role delivery obligations, keeping late operator posts visible to triage.
- [x] T011 Add regressions `TestReviseTriagePhase_RuntimeBoardProvenanceExcludesMCP`, `TestBuildReviseTriagePrompt_OperatorBoardEscapedExpansionPreservesLatest`, and `TestReviseTriagePhase_LateRuntimeBoardPostVisibleAndStillDelivered`; verify race tests and lint.
- [x] T012 Add `source_kind` and `source_client_name` to the executor `Decision` protobuf, regenerate Go bindings, and carry provenance through the process runtime and `cmd/sofa-executor` drain adapters.
- [x] T013 Add real gRPC drain-transport regressions `TestRuntimeDrainDecisionsPreservesSourceProvenanceAcrossGRPC` and `TestReviseTriagePhase_RuntimeBoardProvenanceSurvivesGRPCDrainTransport`, extend `TestGRPCDecisionClientDrainDecisions`, and verify race tests, nib boundary checks, and lint.
