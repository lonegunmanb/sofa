# Requirements Checklist: 056b-remove-merge-target-branch

- [x] Spec has a clear Goal and Non-Goals section
- [x] Every removed field is enumerated in `data-model.md`
- [x] Frozen contracts captured in `contracts/` (HCL, RunActor, HTTP)
- [x] External-PR irreversibility rationale documented in `spec.md`
- [x] No new error code introduced (generic `CONFLICT` / `ErrRunConflict`)
- [x] No `golden` capability re-implemented
- [x] Every user story has RED tests listed before GREEN implementation in `tasks.md`
- [x] Verification gates enumerated in `quickstart.md`
- [x] Out-of-scope slices (`056`, `057`) explicitly excluded
- [x] Residual-proof greps defined
