# Tasks: Slice 215a — Legacy NodeActor Parity Audit and Test Gap Closure

> TDD ordering: create the audit test and fill coverage gaps first, then verify the full
> parity matrix and quality gates.

- [x] T001 Inventory Section 2.4's eight legacy `NodeActor` responsibilities and locate every existing new-path test and production implementation for each responsibility.
- [x] T002 Create `specs/215a-legacy-parity-audit-and-test-gap-closure/{spec,plan,tasks}.md` with the `## Old-Path Parity Table` and acceptance criteria.
- [x] T003 Add `tests/integration/legacy_parity_audit_test.go` with `TestLegacyParityAudit` covering all eight responsibilities with isolation/boundary, rerun/idempotency/stale-replay, and backward-compatibility assertions where applicable.
- [x] T004 Add focused gap-closure tests in the responsible new packages for any Section 2.4 responsibility lacking direct automated coverage.
- [x] T005 Create `docs/stage13/215a-parity-checklist.md` mapping all eight responsibilities to exact runnable new-architecture test function names and file paths, with no empty rows.
- [x] T006 Verify mapped tests and `go test ./tests/integration/... -run TestLegacyParityAudit -count=1`.
- [x] T007 Verify `go test -race -count=1` on changed packages, `gofmt`, `go run ./cmd/nibboundary ./nib/...` if `nib/` changed, and `go run scripts/check-go-quality.go`.
- [x] T008 Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`, then complete the slice.
