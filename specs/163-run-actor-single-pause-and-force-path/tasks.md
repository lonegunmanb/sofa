# Tasks — Slice 163: `RunActor.PauseRun` single semantics and Pause Immediate force path

All tasks are ticked: Red → Green → Refactor was executed in this order.

## Phase 1 — Red (failing tests first)

- [x] T1 Author `internal/actor/run/pause_single_test.go` with the 14 blueprint §3.8 tests
      (`NoInFlightGoesStraightToPaused`, `RunningWorkerGetsCooperativeRequestAndRunGoesPausing`,
      `QueuedSlotWorkerPausedImmediately`, `ImmediateForcesEverything`, `ImmediateUpgradesPausing`,
      `NonForceDoesNotCancelMergeTickets`, `PositiveGraceStoresDeadline`,
      `InvalidGraceAndImmediateRejected`, `FreshPauseClearsStaleDeadline`,
      `ReenteringPausingKeepsDeadline`, `SkipsHostsWithIncompleteAfterChain`,
      `NonForceSettlesWhenOnlyQueuedNodesRemain`, `IsIdempotent`, `NodeHandInSettlesRunPaused`,
      `RejectsDeletingAndTerminal`) plus the `intPtr` / `pauseSingle*` helpers.
- [x] T2 Add `TestPauseRun_WaitsForEveryInFlightWorkerToHandIn` (two parallel workers) so the
      "one hand-in is not enough while another worker is in flight" rule is pinned explicitly.
- [x] T3 Confirm Red: `go vet ./internal/actor/run/` failed with
      `unknown field Immediate in struct literal of type run.PauseRunReq` at
      `pause_single_test.go:204` — the tests compile against the new API, the API does not exist yet.

## Phase 2 — Green (implementation)

- [x] T4 `internal/actor/run/types.go`: replace `PauseRunReq{Mode, Reason}` with
      `PauseRunReq{Reason string; GraceSeconds *int; Immediate bool}` (JSON
      `reason` / `grace_seconds` / `immediate`, `omitempty`) using the blueprint §3.1 doc comment
      verbatim.
- [x] T5 `internal/actor/run/run_actor.go`: add `PauseGraceDeadline` / `PausedAt` to
      `persistedRunState` right after `ManualPaused`.
- [x] T6 `internal/actor/run/run_actor.go`: rewrite `PauseRun` per blueprint §3.2 steps 1–14
      (validation → reject → `prev` capture → D14 deadline/`PausedAt` bookkeeping → `toPause`
      collection with `!hasIncompleteAfterChain` → merge collection only when forced with
      `Reason: "pause:force"` → `PAUSED`/`PAUSING` decision → save → unlock → node RPCs → forced
      merge cancellation → re-lock settle → `syncOperatorAndEvents`).
- [x] T7 Extract `pauseWorkers` (node RPC fan-out + `updateNodeEpochFromRPC`) and
      `forcePauseMerges` (`CancelByRun` + non-`MERGED` candidate pruning, reusable by slice 165).
- [x] T8 Keep the non-forced path from cancelling any merge ticket (design D10) and stop pausing hosts
      that are only projected `RUNNING` because of an incomplete `after` chain.
- [x] T9 `internal/server/handlers.go`: transitional `{mode, reason}` body decode (Retains the
      `?mode=` override, the `planned` default and the `invalid pause mode %q` message) mapping to
      `run.PauseRunReq{Reason, Immediate: mode == "immediate"}`.
- [x] T10 `internal/server/mcp_write_port.go`: `&run.PauseRunReq{Immediate: mode == "immediate"}`.
- [x] T11 `internal/server/server_test.go`: `memBackend.PauseRun` derives `planned`/`immediate` from
      `req.Immediate` so the existing `runID:planned|immediate` assertions keep passing.
- [x] T12 `go test ./internal/actor/run/ -run 'TestPauseRun|TestRunActor_Pause' -count=1` → green.

## Phase 3 — Test migration (blueprint §3.6, no test deleted)

- [x] T13 `run_test.go` `TestRunActor_PausePlannedImmediateResumeAndDeferredDeleteCleanup` renamed to
      `TestRunActor_PauseAndPauseImmediateResumeAndDeferredDeleteCleanup`; the "planned" segment now
      asserts `PAUSING` + a non-forced `PauseNode`, then a simulated `node.StatusPaused` hand-in for
      `w1` settles the run to `PAUSED` while `w2` never starts. The plan is serial (`w2` upstream
      `worker.w1`), so `w1` is the only in-flight worker: the two-worker interleaving the blueprint
      sketches (`w1` hand-in keeps `PAUSING` because `w2` is still in flight) is pinned instead by T2
      `TestPauseRun_WaitsForEveryInFlightWorkerToHandIn`, which uses a parallel two-worker plan.
      The "immediate" segment became `PauseRunReq{Immediate: true}`.
- [x] T14 `run_test.go` `TestRunActor_CascadeResetClearsBothBaseSHAAndBasedSource` →
      `PauseRunReq{}`.
- [x] T15 `run_test.go` `TestRunActor_ResumeRunDispatchesAnsweredWaitingHumanWorker` →
      `PauseRunReq{Immediate: true}`.
- [x] T16 `run_actor_test.go` `TestRunActor_PauseAndResumeResumeAtNextPendingAfterStep` →
      `PauseRunReq{}` (still expects `PAUSING`).
- [x] T17 `run_actor_test.go` `TestRunActor_AfterStepResultDropsStaleEpoch` →
      `PauseRunReq{Immediate: true}`.
- [x] T18 `after_taints_test.go` `TestRunActor_AfterActionQueuedLeaseIsReleasedOnImmediatePause` →
      `PauseRunReq{Immediate: true}`.
- [x] T19 `serialized_worker_repair_test.go`
      `TestRunActor_SerializedWorkerPlannedPauseSettlesBetweenSlices` → `PauseRunReq{}` (assertions
      unchanged).
- [x] T20 `async_delete_test.go` `TestRunActor_DeletingRunRejectsRestartPaths` → `PauseRunReq{}`.
- [x] T21 `real_node_wakeup_test.go` `TestRunActor_WakeFailedNodeHonoursManualPause` →
      `PauseRunReq{}`; its `node.PauseNodeReq` calls carry no `Mode` (already migrated by slice 162,
      verified).
- [x] T22 `run_integration_test.go` `TestIntegration_AfterChain_PauseResume` (`integration` tag) →
      `PauseRunReq{}`, still expecting `PAUSING`.

## Phase 4 — Refactor & verification

- [x] T23 Refactor: shared helper `pauseWorkers` / `forcePauseMerges`, single `intPtr` helper in the
      package, tests assert `directRunClient` sentinel errors (`require.ErrorIs` / `EqualError`)
      instead of raw `ErrorCode` fields.
- [x] T24 `gofmt -l internal` → no output.
- [x] T25 `go vet ./...` → clean.
- [x] T26 `go test ./internal/actor/run/ ./internal/server/ ./internal/mcpserver/ ./internal/cli/ -count=1` → all ok.
- [x] T27 `go run ./scripts/check-go-quality.go` → gofmt + `go vet ./...` + `go test ./... -count=1` all pass.
- [x] T28 Red line check: no diff under `contracts/actors`, `internal/actor/gen/{merge,registry}`,
      `verification/tla`, or `wontonsched`.
