# Tasks — Slice 165: `PAUSING` reconcile resend and `pause_grace` expiry force termination

Red → Green → Refactor order. Tasks are ticked as they complete.

## Phase 1 — Red (failing tests first)

- [x] T1 Author `internal/actor/run/pause_grace_test.go` with the 13 blueprint §3.6 tests
      (`ResendsToRunningWorkersEveryReconcile`, `DoesNotResendToSettledNodes`,
      `ResendsToQueuedSlotNodeAfterFailedFirstRpc`, `SkipsHostsWithIncompleteAfterChain`,
      `ForcePublishesReloadedState`, `StaleDeadlineDoesNotForceNextPause`,
      `NoDeadlineNeverForces`, `GraceNotExpiredDoesNotForce`,
      `GraceExpiredForcesWorkersAndCancelsMerges`, `GraceExpiryOnlyForcesOnce`,
      `SecondPauseImmediateForces`, `ForcePathLeavesRunningActionUntouched`,
      `ForcedPauseAppliesQueuedResume`, `NodeRPCRunsOutsideActorLock`) plus the local
      `pauseGraceRunState` reader and the injectable failing / re-entrant node controllers.
- [x] T2 Confirm Red: `go test ./internal/actor/run/ -run 'TestPausingTick_'` fails for the expected
      reasons (no resend, no grace-expiry force, deadline never cleared).

## Phase 2 — Green (implementation)

- [x] T3 `run_actor.go`: `pausingTickActions` type + `reconcilePlanResult.pausingTick` field.
- [x] T4 `run_actor.go`: `pausingTickActionsLocked` — pure resend/force computation with sorted
      canonical addresses and single-shot deadline clearing.
- [x] T5 `run_actor.go`: paused-branch wiring after the in-flight settle, gated on
      `st.Status == RunStatusPausing`, with `mutated`/`statusChanged` on the force path.
- [x] T6 `run_actor.go`: `executePausingTickActions` launched right after
      `releaseAfterSlotLeases`, reusing `pauseWorkers` / `forcePauseMerges`, reloading and
      re-syncing after a forced tick.
- [x] T7 `go test ./internal/actor/run/ -count=1` → green.

## Phase 3 — Verification / Refactor

- [x] T8 `gofmt -w internal/actor/run` and `go vet ./...` clean.
- [x] T9 `go test ./... -count=1` green and `go run ./scripts/check-go-quality.go` passes.
- [x] T10 Forbidden-area diff audit (`contracts/actors`, `internal/actor/gen/{merge,registry}`,
      `verification/tla`, `wontonsched`) empty; write `/.sofa/artifacts/summary.md`.
