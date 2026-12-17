# Slice 223 Tasks

- [x] T001 Write failing tests in `nib/session/context_handoff_test.go` for the six required watermark handoff, clean-worktree rotation cap, terminal-outcome short circuit, generation fence, passive compaction dedup, and blind-deny two-strike scenarios.
- [x] T002 Run `go test ./nib/session/... -count=1` and confirm the new tests fail for the intended missing-behavior reasons (Red).
- [x] T003 Implement `nib/session/context_governor.go` with generation fencing, 80% watermark draining, 5-call grace, 4-rotation cap, token-drop/compaction dedup, and blind-deny strike/reason state.
- [x] T004 Wire `GateController` handoff draining, read-only/write grace gates, forced ledger handoff, blind-deny recording/preemption, checkpoint handoff preemption, generation/rotation accessors, and capability configuration in `nib/session/gates.go` and `nib/session/gates_read_budget.go`.
- [x] T005 Wire `ExecutionFactLedger` updates, handoff workspace snapshot sampling, and `EnqueueCompactionRecoverySnapshot` into the gate controller.
- [x] T006 Invoke `Gates.OnCheckpointPersisted()` after successful `sofa_checkpoint` persistence in `nib/session/protocol_tools.go`.
- [x] T007 Wire `openWorkPhaseSession` capabilities/emitter, `driveTurnLoop` preemption handling, `rotateSessionForContextHandoff`, and handoff/blind prompt builders in `nib/session/runner.go`.
- [x] T008 Green: run `go test ./nib/session/... ./internal/session/... -count=1` and fix failures until all tests pass.
- [x] T009 Refactor for `funlen <= 80` and `gocognit <= 30`; run `gofmt`, `go vet`, `go run ./cmd/hookspurity ./nib/...`, and verify NIB/Git-free guards.
- [x] T010 Verify with `go run ./scripts/check-go-quality.go` and record exact results.
- [x] T011 Write a concise factual summary to the slice `summary.md` and `/.sofa/artifacts/summary.md`.
- [x] T012 Add QC regression tests for forced-ledger handoff over older diaries, fast checkpoint turn-end rotation, blind-deny burst coalescing/fencing, stale handoff advisory removal on explicit/inferred compaction, grace-window drain across concurrent host/non-host writes (including denied host calls), native-pressure telemetry precedence, and early PreToolUse blind-denial accounting.
- [x] T013 Implement the QC-001 through QC-007 repairs in `context_governor.go`, `gates.go`, `gates_read_budget.go`, and `runner.go`, including generation/turn-fenced checkpoint timers and host-wrapper settlement checks.
- [x] T014 Re-run the targeted race regressions, full session race suites, `hookspurity`, `golangci-lint`, and `go run ./scripts/check-go-quality.go`; record exact results in `summary.md`.
- [x] T015 Add QC-008 through QC-010 regression tests for blind denial after a persisted draining checkpoint, a blocked fifth grace PostToolUse probe, and failed/aborted/successful reread ledger invalidation.
- [x] T016 Implement the QC-008 through QC-010 repairs: prefer ready/forced handoff over blind feedback after tool drain, track non-host post-callback settlement through unlocked probing and ledger updates, and refresh fact-ledger reads only on successful completion.
- [x] T017 Correct the hookspurity attribution in both slice summaries and rerun the three Slice 223 acceptance commands.
- [x] T018 Re-run the targeted race regressions (5x), full session race suite, vet, hookspurity, golangci-lint, and `go run ./scripts/check-go-quality.go`; record the exact results.
