# Slice 223 Tasks

- [ ] T001 Write failing tests in `nib/session/context_handoff_test.go` for the six required watermark handoff, clean-worktree rotation cap, terminal-outcome short circuit, generation fence, passive compaction dedup, and blind-deny two-strike scenarios.
- [ ] T002 Run `go test ./nib/session/... -count=1` and confirm the new tests fail for the intended missing-behavior reasons (Red).
- [ ] T003 Implement `nib/session/context_governor.go` with generation fencing, 80% watermark draining, 5-call grace, 4-rotation cap, token-drop/compaction dedup, and blind-deny strike/reason state.
- [ ] T004 Wire `GateController` handoff draining, read-only/write grace gates, forced ledger handoff, blind-deny recording/preemption, checkpoint handoff preemption, generation/rotation accessors, and capability configuration in `nib/session/gates.go` and `nib/session/gates_read_budget.go`.
- [ ] T005 Wire `ExecutionFactLedger` updates, handoff workspace snapshot sampling, and `EnqueueCompactionRecoverySnapshot` into the gate controller.
- [ ] T006 Invoke `Gates.OnCheckpointPersisted()` after successful `sofa_checkpoint` persistence in `nib/session/protocol_tools.go`.
- [ ] T007 Wire `openWorkPhaseSession` capabilities/emitter, `driveTurnLoop` preemption handling, `rotateSessionForContextHandoff`, and handoff/blind prompt builders in `nib/session/runner.go`.
- [ ] T008 Green: run `go test ./nib/session/... ./internal/session/... -count=1` and fix failures until all tests pass.
- [ ] T009 Refactor for `funlen <= 80` and `gocognit <= 30`; run `gofmt`, `go vet`, `go run ./cmd/hookspurity ./nib/...`, and verify NIB/Git-free guards.
- [ ] T010 Verify with `go run ./scripts/check-go-quality.go` and record exact results.
- [ ] T011 Write a concise factual summary to the slice `summary.md` and `/.sofa/artifacts/summary.md`.
