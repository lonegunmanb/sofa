# Tasks — Slice 188b

## Phase 1 — Investigation

- [x] T001 Reproduce the gate failure with `TestGeneratedMergeActor_SerialDispatchAndDeduplication` under CPU load; capture the empty queue, missing history rows and unchanged notification count.
- [x] T002 Trace the loss to `runTryDispatchOnce`'s `MergeClaimGranted`/`MergeClaimPrepFault` domain commits (`sfDomIn` clone before the cut, `nextDom = sfDomN` after the reload).
- [x] T003 Confirm the hazard is documented by `specs/129c` D10 and recorded as pre-existing by `specs/fix-issue49`/`specs/181`; confirm no repository test pins the correct shape.

## Phase 2 — Red

- [x] T004 [Red] Add `internal/specgen/gen_go_slice188b_test.go` asserting the real merge spec's `TryDispatch` turn never clones the domain directly after `a.turnMu.Unlock()`.
- [x] T005 [Red] Confirm the new test fails against the pre-fix emitter (`... clones under a released turn lock at line 77 ...`) and that the merge test loses tickets under load.

## Phase 3 — Green

- [x] T006 [Green] Remove the domain-mutation cut/reload from `nib/specgen/gen_go.go:renderDomainMutation`; keep effect/reminder/wake cuts untouched.
- [x] T007 [Green] Regenerate the three model-driven actors; only `internal/actor/gen/merge/merge_actor.gen.go` changes (121 insertions, 193 deletions).
- [x] T008 [Verify] `TestGenGo_Slice188bEffectDrivenDomainDecisionStaysLocked` and the full `internal/specgen` suite pass.
- [x] T009 [Verify] A temporary diagnostic loop (400 enqueues × 20 runs) plus the committed `TestGeneratedMergeActor_SerialDispatchAndDeduplication` survive 16-way CPU saturation with zero lost tickets; the diagnostic file was removed before the gate.

## Phase 4 — Gates

- [x] T010 `go test ./internal/actor/gen/merge/... ./internal/actor/gen/publication/... ./nib/actor/gen/registry/... -count=1` green.
- [x] T011 `go test ./nib/specgen/... ./cmd/sofa-spec-gen/... -count=1` green.
- [x] T012 `go run ./scripts/check-go-quality.go` exits 0.
- [x] T013 Update `/.sofa/artifacts/summary.md` factually.
