# Tasks — Slice 190

## Phase 1 — Characterization safety net

- [ ] T001 Record the baseline: `go build ./...` and the existing `internal/actor/run` suite pass.
- [ ] T002 Inventory every foreign import of `internal/actor/run` and classify it as nib-alias or
      domain-specific (`applyeval`, `trap/spec`, `trap/runtime`, `worker/spec`, `merge/spec`).
- [ ] T003 Add pure `nib/actor/run` DTOs plus failing tests for static DAG advancement, dynamic
      expansion caps, cooperative pause/resume and `WAITING_HUMAN` propagation.

## Phase 2 — Complete the RunHooks seam in place

- [ ] T004 Extend `RunHooks` with evaluation, trap, merge-policy, output, caller and env-key methods
      using nib-local DTOs.
- [ ] T005 Replace direct `applyeval` calls in the orchestrator with hook calls.
- [ ] T006 Replace `trap/spec` and `trap/runtime` references with nib-local trap DTOs/helpers.
- [ ] T007 Replace `worker/spec` and `merge/spec` references with `WorkerConfig` / `MergePolicy`.
- [ ] T008 Implement every new hook in `SofaRunHooks`, delegating to the existing sofa packages.
- [ ] T009 Keep the full `internal/actor/run` suite green through the façade.

## Phase 3 — Physical move to `nib/actor/run`

- [ ] T010 Move all generic sources and package-internal tests to `nib/actor/run`; rewrite imports to
      `nib/...` and remove all `sofa/internal` imports.
- [ ] T011 Create `internal/actor/run/alias_nib.go` with real aliases and forwarding values only.
- [ ] T012 Move `SofaRunHooks` and the publication adapter into `internal/actor/run/sofahooks` and
      update `server_cmd.go` plus test wiring.
- [ ] T013 Keep external `run_test` integration suites in `internal` and repoint them at the façade.

## Phase 4 — Verification

- [ ] T014 `go build ./...` green.
- [ ] T015 `go vet ./...` green.
- [ ] T016 `go test ./nib/actor/run/... ./internal/actor/run/... ./internal/server/... ./internal/cli/... -count=1` green.
- [ ] T017 `go run ./cmd/nibboundary ./nib/...` reports zero warnings.
- [ ] T018 `go run ./scripts/check-go-quality.go` exits 0.
- [ ] T019 Write `/.sofa/artifacts/summary.md` with factual evidence.
