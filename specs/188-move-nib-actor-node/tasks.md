# Tasks — Slice 188

## Phase 1 — Investigation

- [x] T001 Read `docs/stage12/README.md`, `docs/stage12/nib-substrate-extraction-design.md` (§4.3) and `docs/stage12/188-move-nib-actor-node.md` verbatim.
- [x] T002 Audit every `internal/...` import in `internal/actor/node` and map it to the matching `nib/...` package delivered by slices 175–187.
- [x] T003 Identify the residual sofa-only coupling (`ClearQCLedgerArbitrationState`) and design the `NodeDomain.ResetLedgerState` seam.
- [x] T004 Record forbidden areas: no `RunActor` edits, no `web/**`, no `MergeActor`, no Dapr Actor type or error-code changes.

## Phase 2 — Move the implementation

- [x] T005 Copy `actor.go`, `types.go`, `node_domain.go`, `control_plane_client.go`, `config_summary.go` into `nib/actor/node` and rewrite all imports to `nib/...`.
- [x] T006 Move `device_passthrough_internal_test.go` into `nib/actor/node` and rewrite its imports to nib packages.
- [x] T007 Replace the session QC-ledger call with `NodeDomain.ResetLedgerState` in `applyReworkBaselineLocked`.
- [x] T008 Export `NoopNodeHooks`/`NoopNodeDomain` and default nil Options to them.
- [x] T009 Build `./nib/actor/node` successfully against nib-only dependencies.

## Phase 3 — Transitional facade

- [x] T010 Generate `internal/actor/node/alias_nib.go` with real aliases (`type X = nib.X`), const/var re-exports and function-value forwards for all exported declarations.
- [x] T011 Delete the moved implementation files from `internal/actor/node`, keeping `sofahooks` in place.
- [x] T012 Implement `(*sofahooks.Hooks).ResetLedgerState` with `internal/session.ClearQCLedgerArbitrationState`.
- [x] T013 Build the whole repository and confirm existing `internal/actor/node` tests pass through the facade.

## Phase 4 — Hook-free lifecycle test

- [x] T014 Add a minimal Dapr `StateManager` and slot/dispatcher/reminder fakes in `nib/actor/node/noop_hooks_lifecycle_test.go`.
- [x] T015 Cover `Start → Checkpoint → RequestDecision (WAITING_HUMAN) → SubmitDecision → DiaryMessage → Pause → Resume → Complete` with only nib imports and `NoopNodeHooks`/`NoopNodeDomain`.
- [x] T016 Assert the completed checkpoint, decision conversation, resume epoch and terminal `SUCCEEDED` state.

## Phase 5 — Verification

- [x] T017 `go test ./nib/actor/node ./internal/actor/node/... -count=1` green.
- [x] T018 `go list -deps ./nib/actor/node` proves zero `sofa/internal|cmd|tools` packages.
- [x] T019 `go run ./cmd/nibboundary ./nib/...` zero warnings.
- [x] T020 `go run ./scripts/check-go-quality.go` exits 0.
- [x] T021 Write `/.sofa/artifacts/summary.md` with factual evidence.
