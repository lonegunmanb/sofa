# Tasks: Slice 146 — Dispatch Tolerations and `after` Slot Leases

Blueprint: `docs/stage9/146-actor-dispatch-tolerations-and-after-slot-leases.md`
Spec: `spec.md` · Plan: `plan.md`

TDD order: every story lists its failing (Red) test tasks **before** the implementation tasks that
make them pass (Green), followed by the shared refactor/verification gates.

## Phase 1 — US1: worker and merge claims carry tolerations (P1)

- [x] T001 Red: `TestNodeActor_ClaimSlotCarriesWorkerTolerationsAndTaskKind`
      (`internal/actor/node/tolerations_test.go`) — the fake registry records
      `Tolerations = ["zone:canary","gpu"]` and `TaskKind = "worker"`; fails while the node sends
      neither.
- [x] T002 Red: `TestGeneratedMergeActor_ClaimCarriesCandidateTolerations`
      (`internal/actor/gen/merge/tolerations_test.go`) — a streamed candidate enqueued with
      `Tolerations = ["merge-zone"]` must produce a claim with those tolerations and
      `TaskKind = "merge"`.
- [x] T003 Red: `TestRunActor_MergeTolerationsWaitForRuntimeReferenceThenEnqueueResolved`
      (`internal/actor/run/merge_tolerations_test.go`) — a merge whose `tolerations` reads
      `worker.plan_target.work_branch` must not enqueue while that node is pending, then enqueue the
      resolved token set (verified Red by stubbing out the `tolerations_expr` dependency gate).
- [x] T004 Red: `TestRunActor_DivergedMergeTolerationsComeFromOverlay` — the overlay wins over the
      plan expression (verified Red by disabling the merge override branch).
- [x] T005 Green: `internal/actor/node/actor.go` — `ClaimSlotReq{Tolerations: slices.Clone(spec.Worker.Tolerations), TaskKind: registry.TaskKindWorker}`.
- [x] T006 Green: `isZeroWorkerConfig` honours `Tolerations`, so a worker start request whose only
      non-zero field is `Tolerations` is merged into the node spec instead of being discarded.
- [x] T007 Green: `internal/actor/merge/types.go` — `Tolerations` on `CandidateTicket` and
      `EnqueueCandidateReq` (wire DTOs only, no legacy state-machine change).
- [x] T008 Green: `internal/actor/gen/merge` — ticket build (`slices.Clone(req.Tolerations)`),
      `cloneCandidateTicket`, `domain.cloneCandidate`, and the `ClaimSlotReq` in `effects.go` with
      `TaskKind: registry.TaskKindMerge`.
- [x] T009 Green: `RunActor` merge streaming — `EnqueueCandidateReq.Tolerations = mat.Tolerations`,
      `mat.Tolerations = slices.Clone(overridden.Tolerations)` on the `diverge` branch, and the
      `tolerations_expr` block references folded into `areMergeBaseDepsSucceeded` (both the
      module-scoped and the flat branch).

## Phase 2 — US2: `after` action slot leases (P1)

- [x] T010 Red: `TestRunActor_AfterActionClaimsSlotWithTolerationsAndReleasesIt`
      (`internal/actor/run/after_taints_test.go`) — scenario A: the claim carries
      `["canary-zone"]`, `TaskKind = "action"`, `OwnerActorType = "TaskDispatcher"`, the
      `after-action/<run>/<host>/e…` lease key; the slot stays held while `ExecuteAction` blocks and
      is released exactly once afterwards.
- [x] T011 Red: `TestRunActor_AfterActionParksInQueuedSlotUntilATaintIsCleared` — scenario B: the
      step parks in `QUEUED_SLOT` with a future `NextSlotRetryAt`, the worker is never called, the
      run does not fail, an immediate `Reconcile` does not re-claim, and after clearing the taint
      plus advancing past the deadline the step is granted and the run succeeds.
- [x] T012 Red: `TestRunActor_AfterActionQueuedLeaseIsReleasedOnImmediatePause` — scenario B′:
      `PauseRun(immediate)` surrenders the parked `after-action/…` queued entry.
- [x] T013 Green: `internal/actor/run/types.go` — `AfterSlotManager` interface,
      `AfterStepRecord.{DispatchInFlight,DispatchStartedAt,NextSlotRetryAt,SlotLeaseKey}`,
      `AfterStepResultNotification.{SlotQueued,RetryAfter,RetryReason}`.
- [x] T014 Green: `RunActorOptions.SlotManager` + a Dapr fallback (`after_slot_manager.go`,
      `NewDaprAfterSlotManager`) and `TaskDispatcherOptions.SlotManager`.
- [x] T015 Green: `after_chain.go` — `applyeval.EvalAfterActionTolerations` in
      `buildAfterStepRequest`, `afterStepDispatch.tolerations`, `startAfterStepAttemptLocked(...,
      retry bool)`, deterministic `afterActionLeaseKey`, `afterDispatchGrace` self-heal,
      `clampAfterSlotRetry`.
- [x] T016 Green: `task_dispatcher.go` — `executeAfterStepTask` claims through
      `claimAfterTaskSlot` (three-state sandbox mapping, `ProcessID`/`AllocatedDevices` stamped,
      `defer ReleaseSlot`) and reports `SlotQueued`/`RetryAfter`/`RetryReason` on refusal, keeping
      the legacy `ProcessLister` path when no slot manager is configured.
- [x] T017 Green: `after_chain.go` `OnAfterStepResult` park branch — `QUEUED_SLOT` status, retry
      deadline, ledger tracking, duplicate-event suppression, and **no** `wakeReconcileAsync`.
- [x] T018 Green: `after_chain.go` `planAfterStepsForHostLocked` `case node.StatusQueuedSlot`
      honouring the retry deadline and keeping `QUEUED_SLOT`; `dispatchAfterStep` accepts both
      `RUNNING` and `QUEUED_SLOT`.
- [x] T019 Green: `after_chain.go` lease ledger — `trackAfterSlotLeaseLocked`,
      `untrackAfterSlotLeaseLocked`, `reconcileAfterSlotLeasesLocked`,
      `releaseStaleAfterSlotLeases` (from the top of `Reconcile`), `releaseAfterSlotLeases`
      (registry call outside the actor lock).

## Phase 3 — US3: polling trap probes (P1)

- [x] T020 Red: `TestRunActor_PollTrapClaimsSlotWithTolerationsAndNoQueue` — scenario D: exactly one
      claim with `["probe-zone"]`, `TaskKind = "trap_poll"`, `NoQueue = true` and the
      `after-trap/<run>/<host>/e…` lease key; the slot is released after the poll.
- [x] T021 Green: `after_chain_poll.go` — `trapPollAction.tolerations`,
      `evalPollTrapTolerationsLocked` (`applyeval.EvalPollTrapTolerations`) at both the arm and the
      due sites, tolerations forwarded through `dispatchTrapPoll`.
- [x] T022 Green: `task_dispatcher.go` `pollTrapOnce(ctx, ad, pl, slots, token, tolerations, req)` —
      `NoQueue: true` claim, `defer ReleaseSlot`, retryable refusal so `PollInFlight` clears and the
      `poll_interval` cadence retries.

## Phase 4 — Wiring, refactor and verification

- [x] T023 Green: `internal/cli/server_cmd.go` — the existing registry client is passed to both
      `run.Options.SlotManager` and `TaskDispatcherOptions.SlotManager` in
      `newControlPlaneWiring`.
- [x] T024 Refactor: test harness (`run_test.go`, `run_actor_test.go`) gains `RunOptions` `tune`
      hooks plus `runHarness.slotMgr` / `startAfterChainRunTuned`, so scenario tests inject a fake
      slot manager without touching production signatures.
- [x] T025 Verify: `gofmt -s -w internal/actor/node internal/actor/merge internal/actor/run
      internal/actor/gen/merge internal/cli` — clean.
- [x] T026 Verify: `go vet ./...` — clean.
- [x] T027 Verify: `go test ./... -count=1` — all 71 packages `ok`.
- [x] T028 Verify: `go run ./scripts/check-go-quality.go` — exit 0.