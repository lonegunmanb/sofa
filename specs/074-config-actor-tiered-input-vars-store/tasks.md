# Tasks: `ConfigActor` isolated tiered `Input Variables` store

**Legend**: RED tasks create failing tests and MUST run before the matching GREEN task.

## Phase 1 — RED (tests first)

- [x] T001 Write `internal/actor/config/vars_actor_test.go` with
      `TestVarsStoreIsolatedFromEnvSecretStore` (Env `repo_url` vs var `repo_url` coexist).
- [x] T002 Add `TestListVarsNeverReturnsSensitivePlaintextOrLength` (no `value` key, no plaintext,
      no length; `sensitive && is_set`).
- [x] T003 Add `TestVarsSensitivityDowngradeBlockedInSameScope` (`ErrKindConflict`, delete-then-rewrite
      succeeds, upgrade and same-sensitivity overwrite allowed).
- [x] T004 Add `TestResolveVarsForPlanPrecedenceAndStickySensitivity` plus `DeleteRunScope("r1")`
      emptying the run tier.
- [x] T005 Add `TestUpsertVarsRejectsInvalidNameAndJSON` (name syntax; blank/invalid JSON;
      all JSON kinds accepted and compacted).
- [x] T006 Add `TestDeleteVarScopedIndependence` (other tiers untouched; missing → `deleted:false`).
- [x] T007 Add `TestDeleteRunScopeClearsVarsEvenWithoutEnvBucket` (vars-only run still counted;
      both stores deleted when both exist).
- [x] T008 Add `TestResolveVarsForPlanStickySensitivityAcrossLowerTier` (global sensitive, run
      non-sensitive override remains in `SensitiveNames`).
- [x] T009 Run `go test ./internal/actor/config/ -run 'Vars' -count=1` and confirm it fails
      (missing API → compile error), then missing behavior.

## Phase 2 — GREEN (minimal implementation)

- [x] T010 Create `internal/actor/config/vars_types.go` with `varsStateKey`, `ErrInvalidVarValue`,
      `storedVar`, `persistedVarsStore` + deep `clone()` and `bucket`/`setBucket`.
- [x] T011 Add `VarInput`, `VarEntryView`, `UpsertVarsReq/Resp`, `DeleteVarReq/Resp`,
      `ListVarsReq/Resp`, `ResolveVarsForPlanReq/Resp` with the blueprint JSON tags.
- [x] T012 Create `internal/actor/config/vars_actor.go` with `loadVarsStore`/`saveVarsStore`.
- [x] T013 Implement `UpsertVars`: validate all (name, JSON, in-batch duplicates, downgrade), then
      one atomic save with sorted `Updated`.
- [x] T014 Implement `DeleteVar` with tier-scoped deletion and empty-bucket pruning.
- [x] T015 Implement `ListVars` with stable name order and `Value == nil` for sensitive entries.
- [x] T016 Implement `ResolveVarsForPlan` overlay + `SourceScopes` + sticky sorted
      `SensitiveNames`.
- [x] T017 Restructure `DeleteRunScope` in `actor.go` to clean both stores inside one lock and save
      only changed stores.
- [x] T018 Extend `ClientStub` with `UpsertVars`, `DeleteVar`, `ListVars`, `ResolveVarsForPlan`.
- [x] T019 Run the focused suite until green.

## Phase 3 — REFACTOR

- [x] T020 Extract only small helpers (value normalization, sensitivity union) while keeping the
      focused suite green.

## Phase 4 — Closure

- [x] T021 Run `gofmt -l .`, `go vet ./...`, `go test ./... -count=1`,
      `go test ./internal/actor/config/... -count=1 -race`.
- [x] T022 Write `.sofa/artifacts/summary.md`.

## Verification Evidence

- `gofmt -l .` → no output.
- `go vet ./...` → pass.
- `go test ./... -count=1` → all packages `ok`.
- `go test ./internal/actor/config/... -count=1 -race` → `ok` (1.208s).
- Focused: `go test ./internal/actor/config/ -run 'Vars|ResolveVars|DeleteRunScope|DeleteVar' -count=1` → `ok`.
