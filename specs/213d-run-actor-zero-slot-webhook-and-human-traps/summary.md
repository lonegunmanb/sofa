# 213d Summary: RunActor Zero-Slot Webhook and Human Traps

## Changes

- Removed the after-chain `ProcessRegistryActor` slot lease path: deleted
  `internal/actor/run/after_slot_manager.go` and removed `AfterSlotManager` wiring,
  `ClaimSlot`/`ReleaseSlot` calls, slot parking/lease ledgers, and retry/lease fields from
  `after_chain.go`, `after_chain_poll.go`, `task_dispatcher.go`, `run_actor.go`, and `types.go`.
- Kept an empty deprecated `AfterSlotManager` type and nil `NewDaprAfterSlotManager` compatibility
  shim because `internal/cli/server_cmd.go` is an out-of-scope file that still references the
  constructor.
- Converged webhook-class traps (`probe` / `github_pr`) and after actions to zero-slot control-plane
  execution. Workers are selected read-only via `ProcessLister`; no slot lease or pending claim is
  requested.
- Added `internal/actor/run/nib_decision_trap.go` to back `trap "human"` with taskless nib Decision
  Center records (`TaskID == ""`) through a narrow `NibDecisionClient` (`CreateDecision` /
  `ListDecisions`):
  - Deterministic owner refs use `Namespace=sofa`, `Kind=sofa.node`, `ID=runID`,
    `SubID=<host canonical>` and `CorrelationID=trap-human:<stepIndex>:<epoch>`.
  - Decision Center ids are run-scoped (`nibTrapDecisionID` hashes run id, host canonical address,
    step index and epoch) so concurrent runs sharing a node address cannot collide in the global
    Decision Center store.
  - Duplicate creates ignore the Decision Center `409 DECISION_ALREADY_EXISTS` response.
  - `RunActor.ListDecisions` merges taskless Decision Center trap cards into its projection.
  - `Reconcile` polls answered Decision Center records before planning and applies the answer
    without recursive Reconcile calls.
- Updated tests:
  - `after_taints_test.go` replaces the legacy slot-holding tests with a recording forbidden slot
    manager and asserts zero claims/releases for after actions and probe traps, plus a full
    taskless Decision Center human-trap lifecycle test (create, list, answer, reconcile, idempotent
    replay) and a two-run regression test proving distinct Decision Center ids for the same node
    address.
  - `self_host_pipeline_test.go` adds a ProcessRegistry check asserting no ephemeral after-action or
    trap-poll leases and no queued after-chain claims.

## QC Rework (Round 1)

- QC-001 (`NIB_TRAP_LIST_PANIC`): `RunActor.ListDecisions` now skips the legacy `NodeController`
  fan-out when no controller is configured and returns RunActor/nib trap cards for both scoped and
  unscoped listings.
- QC-002 (`NIB_TRAP_REWORK_PANIC`): nib-only trap rework advances the caller/target epoch and task
  generation locally, skips `FallbackAdvancing`/`AdvanceForRework`, and re-dispatches through the
  normal nib task path; replay does not duplicate work.
- QC-003 (`NIB_TRAP_CARD_LOSS`): taskless human-trap card metadata is persisted in
  `persistedRunState.NibTrapDecisions` and merged into `ListDecisions`, preserving `TrapOptions`,
  `Options`, labels, required-feedback flags, `TrapType`, `TrapName`, `CommitSHA`, `Artifacts`,
  category and context snapshot.
- QC-004 (`NIB_TRAP_OUTCOME_MISMATCH`): `applyTrapAnswerLocked` routes from one declared human
  choice (`selected_option`, falling back to `outcome` only when no selection is supplied) and
  validates required feedback before routing. Conflicting `outcome` values cannot reverse a
  rejection, and outcome-only rejections still require feedback.
- QC-005 (`NIB_TRAP_UNCORRECTABLE_ANSWER`): when a stored nib answer fails validation,
  `rotateNibTrapCardLocked` durably issues a fresh taskless card id (`TrapCardAttempt`); correction
  completes without replaying the rejected answer.
- QC-006 (`AFTER_WORKER_ELIGIBILITY`): `afterStepDispatch`, polling-trap actions and task requests
  carry evaluated tolerations; `selectHealthyWorker` enforces `ToleratesAll(tolerations, taints)`
  for read-only zero-slot selection. Mixed-pool and no-eligible-worker regressions assert zero
  slot claims/releases.
- QC-007 (`WEBHOOK_TRAP_STILL_WORKER_POLL`): added `RunActor.OnWebhookTrapObservation`
  (`WebhookTrapObservationReq`/`Resp`) to advance an armed polling trap from a control-plane
  observation without a worker process, poll token, slot lease or placeholder task.
- QC-008 (`SELF_HOST_SLOT_ASSERTION_SCOPE`): clarified the self-host assertion as a residual-lease
  check rather than proof that no transient lease was ever held.
- Added focused regressions in `internal/actor/run/nib_trap_qc_regression_test.go` covering all
  seven blockers; `ListDecisions` and webhook observation were split into helpers to keep
  `gocognit <= 30` and satisfy `nilerr`.

## QC Rework (Round 2)

- QC-009 (`WEBHOOK_PR_CLOSED_REWORK_PANIC`): `applyPRClosedContinueRework` now receives the
  nib-only mode from `applyTrapDecisionAnswer`. When no legacy `NodeController` exists, it advances
  the caller `CurrentEpoch` and nib task generation locally, clears `FallbackAdvancing`, resets the
  serialized suffix, and lets normal reconciliation dispatch the fresh generation with no
  `AdvanceForRework` call or legacy placeholder task. The legacy controller path is unchanged.
  `TestRunActor_NibOnlyPRClosedContinueReworkDispatchesFreshGeneration` proves observation,
  `continue_rework`, exactly one fresh generation, and replay idempotence with a nil controller.
- QC-010 (`WEBHOOK_PROBE_INVALID_PR_CLOSED`): added `validatePRClosedTrapType` so PR_CLOSED is
  accepted only for `github_pr` steps. `OnWebhookTrapObservation` validates before clearing
  `PollInFlight` or mutating the step, returning `ErrCodeInvalidInput`; the poll-reply path
  validates before clearing the fencing token and returns a rejected `TrapPollResultResp`.
  `TestRunActor_WebhookProbeRejectsPRClosedPreservingArmedGate` proves a probe rejects PR_CLOSED,
  creates no PR card, remains ARMED with its reminder and poll-in-flight state intact, and still
  accepts PASS.

## QC Rework (Round 3)

- QC-011 (`MERGE_TRAP_REUSES_APPROVAL`): added `trapExecutionEpoch` as the single authoritative trap
  execution epoch (`MergeEpoch` with positive fallback for merge hosts, `CurrentEpoch` otherwise).
  It now governs taskless human-trap card IDs, owner correlation, persisted metadata, answer
  matching/fencing, rework routing and invalid-answer card rotations. Merge hosts therefore create
  distinct epoch-1 and epoch-2 cards across reruns instead of reusing the prior answered Decision
  Center id.
  `TestRunActor_MergeHumanTrapRerunRequiresFreshEpochApproval` approves merge epoch 1, reruns the
  merge with a different commit SHA, proves the old approval cannot complete the rerun, and proves
  the distinct epoch-2 card reviews the new commit before completion.
- QC-012 (`MERGE_WEBHOOK_REPLAY`): `trapExecutionEpoch` now also governs poll-trap arming/reminders,
  poll action and reply fencing, webhook request validation and webhook response epoch reporting.
  `TestRunActor_MergeWebhookReplayFencedByMergeEpoch` accepts an epoch-1 PASS observation, reruns
  the merge to epoch 2 with a different commit, proves replaying the identical epoch-1 request is
  ignored while the gate remains ARMED, and proves a current epoch-2 observation advances it.
- Deflaked the polling-trap reminder tests: `TestRunActor_ProbeTrapPollsZeroSlot` and
  `TestRunActor_SerializedWorkerTrapParksSuccessor` now wait for the immediate poll reply to be
  persisted (`awaitAfterStepSettled`) before advancing the clock and firing the periodic reminder,
  eliminating the race where a reminder could reconcile while the first poll was still in flight.

## QC Rework (Round 4 - Arbitration)

- QC-013 (`ZERO_SLOT_HOST_WORKER_PLACEMENT`): `selectHealthyWorker` in
  `internal/actor/run/after_chain.go` now accepts `requireHostSandbox` and filters out workers with
  `AllowHostSandbox=false` before ranking by load. Both `executeAfterStepTask` and `pollTrapOnce` in
  `internal/actor/run/task_dispatcher.go` derive that requirement from `Sandbox.Runtime == "host"`
  (action request / trap poll request), preserving taint toleration filtering and read-only
  selection with no `ClaimSlot`/`ReleaseSlot` calls.
  `TestRunActor_ZeroSlotHostSandboxActionSelectsHostCapableWorker` and
  `TestRunActor_ZeroSlotHostSandboxProbeSelectsHostCapableWorker` prove that a mixed pool with an
  idle host-disabled worker and a host-capable worker selects the eligible worker, forwards
  `sandbox.runtime = "host"`, and records zero slot claims.
- QC-014 (`NIB_WORKER_RERUN_REUSES_TRAP_EPOCH`): `trapExecutionEpoch` already exposes
  `max(CurrentEpoch, Generation)` for worker/dynamic_worker/serialized_worker; synchronous nib-only
  reruns now also synchronize `CurrentEpoch` with the fresh `Generation` in
  `resetRerunCascadeRecordLocked` (when `NodeController == nil` and not async) and set
  `RerunEventFloor` to the same epoch. `OnNodeEvent`, trap card IDs/owner references, reminders,
  `ListDecisions`, and webhook fencing therefore all observe the same fresh generation epoch.
  Legacy `NodeController` and async rerun paths are unchanged.
  `TestRunActor_NibOnlyWorkerRerunRequiresFreshHumanTrapDecision` proves a rerun dispatches
  generation 2, requires a new epoch-2 pending card, rejects reuse of the generation-1 approval,
  exposes epoch 2 through `ListDecisions`, and completes only after the fresh answer.
  `TestRunActor_NibOnlyWorkerRerunFencesStaleProbeWebhook` proves replaying the generation-1 PASS
  observation is rejected as stale with the gate still ARMED, while a fresh epoch-2 observation
  advances it to SUCCEEDED. Both regressions assert zero slot claims.

## Verification

- QC-013/QC-014 focused regressions
  `go test ./internal/actor/run -run 'TestRunActor_(ZeroSlotHostSandboxActionSelectsHostCapableWorker|ZeroSlotHostSandboxProbeSelectsHostCapableWorker|NibOnlyWorkerRerunRequiresFreshHumanTrapDecision|NibOnlyWorkerRerunFencesStaleProbeWebhook)$' -count=1 -v`
  — PASS.
- `go test ./internal/actor/run -count=1` — PASS (`ok ... 5.717s`).
- `go vet ./internal/actor/run` — PASS.
- `golangci-lint run ./internal/actor/run/...` — PASS (`0 issues`).
- `gofmt -l internal/actor/run/` — clean.
- Per the current QC criteria, repo-wide `scripts/check-go-quality.go` and `go test ./...` were not
  re-run for this rework round; the gatekeeper had already validated the base commit.
- `go test ./internal/actor/run -run 'TestRunActor_MergeHumanTrapRerunRequiresFreshEpochApproval|TestRunActor_MergeWebhookReplayFencedByMergeEpoch' -count=1 -v` — PASS (both round-3 regressions).
- `go test ./internal/actor/run -run '^TestRunActor_ProbeTrapPollsZeroSlot$' -count=100` — PASS.
- `go test ./internal/actor/run -count=3` — PASS (`ok ... 16.939s`).
- `go test ./internal/actor/run -count=1` — PASS (`ok ... 5.716s`).
- `golangci-lint run ./internal/actor/run/...` — PASS (`0 issues`).
- `go run ./scripts/check-go-quality.go` — PASS (`0 issues`; incremental mode, all 9 affected
  packages green after the deflake).
- `go test -tags=integration ./internal/actor/run -run '^$'` — BLOCKED by a pre-existing,
  unrelated compile error in `internal/actor/run/run_integration_test.go:258`
  (`plan.ToolSpec` passed where `nib/tool/runtime.ToolSpecDTO` is required). No formal/chaos tagged
  files exist in `internal/actor/run`. Host-side container integration verification was therefore
  not executed.
