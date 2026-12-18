# Tasks: Slice 215a — Legacy NodeActor Parity Audit and Test Gap Closure

> TDD ordering: create the audit test and fill coverage gaps first, then verify the full
> parity matrix and quality gates.

- [x] T001 Inventory Section 2.4's eight legacy `NodeActor` responsibilities and locate every existing new-path test and production implementation for each responsibility.
- [x] T002 Create `specs/215a-legacy-parity-audit-and-test-gap-closure/{spec,plan,tasks}.md` with the `## Old-Path Parity Table` and acceptance criteria.
- [x] T003 Add `tests/integration/legacy_parity_audit_test.go` with `TestLegacyParityAudit` covering all eight responsibilities: generated `TaskActor` checkpoint/failover and real `ProcessRegistryActor` lease pause/cancel reuse, human-wait two-key resume rejection and stale replay, quota/session-fork boundaries, Gatekeeper identity preservation, generation isolation plus `TaskSpec` JSON round-trip compatibility, Diverge failed/empty-SHA exclusion and deterministic selection, and zero-slot/taskless trap mapping.
- [x] T004 Add focused gap-closure tests: `nib/session/quota_test.go` (`TestQuotaTrackerRejectsInvalidConfiguration`, `TestQuotaTrackerReserveExhaustionSnapshotAndUnlimitedTools`, `TestQuotaTrackerRollbackClampsAtInitialLimit`, `TestQuotaTrackerConcurrentReserveAndRollback`) and `nib/worker/decision_drain_test.go` (`TestWorkerRuntimeDecisionDrainIsolationAndConsume`).
- [x] T005 Create `docs/stage13/215a-parity-checklist.md` mapping all eight responsibilities to exact runnable new-architecture test function names and file paths, with negative/rerun/compatibility evidence and no empty rows.
- [x] T006 Verify the mapped tests and `go test ./tests/integration/... -run TestLegacyParityAudit -count=1`.
- [x] T007 Verify `go test -race -count=1` on changed packages, `gofmt`, `go run ./cmd/nibboundary ./nib/...` if `nib/` changed, and `go run scripts/check-go-quality.go`.
- [x] T008 Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`, then complete the slice.
