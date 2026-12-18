# Tasks: Slice 215a — Legacy Parity Audit and Test Gap Closure

> TDD ordering: parity tests first, then confirm gap closure, then evidence
> checklist and quality gates. All tasks must be ticked `[x]` on completion.

- [x] T001 (Red) Create `tests/integration/legacy_parity_audit_test.go` with `TestLegacyParityAudit` and eight subtests matching §2.4; confirm each test compiles and exercises new-architecture APIs only (zero `internal/legacy` imports).
- [x] T002 (Parity 1) Implement two-phase checkpoint + cross-machine recovery parity: monotonic `CheckpointSeq`, `Attempt++` failover, stale attempt rejection, and persisted `nib/checkpoint` snapshot restore from a fresh store.
- [x] T003 (Parity 2) Implement pause/cancel/lease request + compensating release parity: `PendingReleases` reminder retention on unconfirmed release, closed release convergence, cancel release obligation, and registry `ClosedClaims` replay rejection.
- [x] T004 (Parity 3) Implement human-question suspension + interjection drain parity: `DECISION_ANSWERED` dual-key resume rejection/acceptance, checkpoint-and-exit handoff, and `Runtime.Decisions()` drain.
- [x] T005 (Parity 4) Implement Sidecar Ask session fork + quota watchdog parity: `Runtime.Sessions()` live registration/fork capability, unsupported-fork rejection, quota exhaustion/rollback, and stall watchdog behavior.
- [x] T006 (Parity 5) Implement executor Gatekeeper self-check loop parity: one attempt, same task identity, failure feedback rework loop.
- [x] T007 (Parity 6) Implement cross-node QC rejection/arbitration/Merge rework parity: `Generation + 1` task submission and stale-generation rejection.
- [x] T008 (Parity 7) Implement Diverge parity: concurrent independent `TaskSpec`s with distinct `OwnerRef.SubID`, candidate isolation, and best-candidate promotion.
- [x] T009 (Parity 8) Implement post-gate parity: 0-slot webhook/probe trap, taskless human trap Decision Center card, and no slot lease/task creation.
- [x] T010 Add any missing focused regression tests in the owning new package if T002–T009 exposes a genuine new-path gap; never modify `internal/legacy/`. No owning-package gap was exposed.
- [x] T011 Write `docs/stage13/215a-parity-checklist.md` mapping all eight §2.4 responsibilities to exact runnable test function names with evidence.
- [x] T012 Run `gofmt`, targeted `go test ./tests/integration/... -run TestLegacyParityAudit -count=1`, changed-package `-race`/lint gates, `nibboundary` if `nib/` changed, and verify `git diff --stat` has no `internal/legacy` edits.
- [x] T013 Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`; call `sofa_complete_work`.
