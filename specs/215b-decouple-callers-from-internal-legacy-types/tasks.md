# Tasks: Slice 215b — Decouple Callers from `internal/legacy` Types

- [ ] T001 Inventory all non-legacy `internal/legacy` imports and confirm package dependency directions.
- [ ] T002 Relocate shared DTOs into their proper owner packages without behavior changes.
- [ ] T003 Switch all outer production callers to the new DTO packages.
- [ ] T004 Add negative/rerun/compatibility tests for moved DTOs and boundary enforcement.
- [ ] T005 Verify zero remaining non-legacy references, build, tests, and `check-go-quality.go`.
- [ ] T006 Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`.
