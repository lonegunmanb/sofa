# Slice 213b — RunActor nib/client Dispatch and Control

## Changes

- Added `internal/actor/run/nib_task_bridge.go`:
  - Narrow `NibTaskClient` interface satisfied directly by `*nibclient.Client` for
    `SubmitTask`, `PauseTask`, `ResumeTask`, and `CancelTask`.
  - Deterministic `OwnerRef` (`sofa`/`sofa.node`/runID/nodeAddr, QC suffix `:qc`)
    and `model.TaskID(owner, generation)`.
  - Pure `BuildTaskSpec` and `BuildWorkerTaskSpec` with `Executor: "sofa.worker.v1"`,
    encoded `runner.SofaWorkerTaskPayload` carrying a bound
    `Fence{TaskID,Generation}`, validated logical `SecretRefs`, and resource mapping.
  - Sensitive payload fail-closed check: `SensitiveVarValues` and marked
    prompts/system prompts are rejected with `ErrNibTaskPayloadSensitive` before any
    HTTP call.
  - Consumer-compatible `SecretRefs`: logical `Name == Source` for git token/SSH
    refs (`git_cred_helper`), model-provider `APIKeyRef`/`BearerTokenRef`
    (`llm_proxy`), and remaining env keys (`redact_only`, deduplicated/upgraded when
    also used as a credential).
  - Provider credentials are derived only from the effective worker, effective QC
    round, and applicable arbitration expert selections (`collectNibProviderRefs`),
    so unrelated providers in the plan are never resolved for a worker task.
  - Resource mapping uses `workerspec.BlockAddress` (including cty object addresses),
    preserves CPU, memory, host-only gate, GPU device counts (bare, vendor-qualified,
    and model-qualified names), tolerations, and equality affinities.
  - Status mapping preserves accepted `QUEUED`/`CLAIMING`/`LAUNCHING` as
    `QUEUED_SLOT`, `PAUSING` as active/`RUNNING`, and `PAUSED` as `PAUSED`.
  - `advanceNibControlTargets` persists advancing control versions (and reconstructs
    the deterministic pre-submit identity for outstanding dispatches) before HTTP and
    propagates save errors.
  - Stop eligibility (`nibWorkerNeedsStop`) includes active slots plus persisted
    `SubmitUnconfirmed` and `ResumeInFlight` intents, so ambiguous submissions and
    in-flight resumes remain fenced by pause/cancel/delete.
  - Two-key `Resume` fence requires strictly advancing `ControlVersion`, rejects
    any supplied `DecisionID` without an authoritative matching
    `PendingDecisionID`, and requires a matching decision key for
    decision-answered resumes.
- Wired `internal/actor/run/run_actor.go` and `types.go` / `task_dispatcher.go`:
  - `RunOptions.NibClient` / `NibBridge` seam; normal construction with only
    `ClientProvider` (and even with a `NodeController`) fails task dispatch/control
    closed with `ErrNibTaskClientMissing`. There is no production
    `legacyTaskControl` switch; `NodeController` remains for unrelated operations.
  - Dispatch persists deterministic `TaskID`/`Generation`/`SubmitUnconfirmed` before
    the HTTP call. Resume reserves advancing `ControlVersion` plus `ResumeInFlight`
    before `ResumeTask`, and `NibPaused` tracks parked generations so dispatch-time
    resume targets the right task.
  - `foldDispatchOutcomeLocked` fences the entire reply against persisted task
    identity, generation, and control version before mutating TaskID, generation,
    decision state, status, or error, so delayed replies cannot roll back a newer
    stop/resume. Confirmed pre-submit tombstone rejections and missing parked-task
    resume targets (`TASK_NOT_FOUND`) invalidate the dead identity and arm a reconcile
    wake so explicit resume submits a fresh generation in the same turn.
  - Pause/force-pause/delete route through `PauseTask`/`CancelTask`; accepted control
    results are folded into node state (`PAUSED` settles, `PAUSING` stays active,
    `CANCELED` bumps generation and clears `TaskID` so resume submits a fresh task).
  - Pausing-tick pause/cancel errors propagate instead of being discarded.
  - Decision lifecycle tracks `PendingDecisionID` and `DecisionAnswered` separately,
    retains the exact answered key until an accepted resume, rejects missing/stale
    keys, and allows same-epoch/same-status `ANSWERED` card updates through duplicate
    event intake.
  - Resume writeback CAS re-checks task identity, generation, prior control version,
    decision readiness/key, and current pause intent under lock, and propagates
    persistence errors.
  - Delete selects every owned nonterminal nib task independently of legacy slot
    activity (including `PAUSED` and `WAITING_HUMAN`), excludes terminal
    `SUCCEEDED`/`FAILED` tasks, and fails before cleanup completes if
    cancellation fails.
  - Persisted `TaskID`, `Generation`, `ControlVersion`, `PendingDecisionID`,
    `DecisionAnswered`, `SubmitUnconfirmed`, `ResumeInFlight`, and `NibPaused` shape
    the dispatch/control state transitions (with omitempty JSON compatibility).
  - `BuildWorkerTaskSpec` exposes the stored plan archive through
    `TaskSpec.Inputs` (`ArtifactRef{Name: "plan", BlobKey, Digest}`) while the payload
    keeps the relative `BundleDir` (`config` or `modules/<path>`). The worker executor
    fetches the blob, verifies its SHA-256 digest, and extracts it into an isolated
    temporary bundle directory before execution, matching legacy daemon behavior.
  - Forced pause persists `ForcePause` as a retryable intent for both immediate and
    grace-expired cancellations. `foldNibPauseOutcome` keeps a `PAUSING` worker active
    even when its pre-pause state was `PENDING` with an unconfirmed submit or resume,
    and only settles the run after all active worker stop targets are confirmed paused
    or canceled. Failed cancellations remain `PAUSING` and are retried by reconcile;
    unpausable `after` steps do not block a forced pause from settling. Delayed resumes
    accepted after a newer pause are reconciled with a higher `ControlVersion` stop
    before the run is allowed to remain parked.
  - Complexity refactors without `nolint`: extracted `prepareNibWorkerIdentity`,
    `prepareNibWorkerResume`, and `resumeOneNibTask` to keep functions within
    `funlen <= 80` and `gocognit <= 30`.
- Updated `internal/examples/minimal_domain`:
  - `runtime.go` now supplies an explicit in-process `NibClient`
    (`nibclient.go`), so the example exercises the nib boundary instead of
    activating a production legacy task-control path.
  - `hooks.go` passes custom research values through standard prompt fields so the
    bridge preserves them.
- Added regression coverage:
  - `nib_task_bridge_test.go`, `nib_task_bridge_qc_test.go`, and
    `nib_task_bridge_runactor_test.go` cover QC-001..QC-010 plus fail-closed
    production routing.
  - New `nib_task_bridge_real_nib_test.go` uses real `nib/server.PublicHandler` and
    real task-domain `Submit`/`Project`/`Pause`/`Resume`/`Cancel` transitions for:
    `TestAuditControlsDelayedSubmitAfterForceCancel`,
    `TestAuditControlsPreSubmitPauseTombstoneRecoversOnResume`,
    `TestAuditControlsPauseFencesInFlightResumeReply`,
    `TestAuditControlsLostSubmitReplyThenPauseStopsQueuedTask`,
    `TestAuditControlsMissingParkedTaskResumeRebuildsFreshGeneration`,
    `TestRound2ResumeDeliveryAfterNewerPause`,
    `TestRound2ResumeLostReplyAfterNewerPause`,
    `TestRound2UnconfirmedLeasePauseKeepsActive`,
    `TestRound2ForceCancelRetryAfterFailure`, `TestRound2BundleTaskSpecInputs`, and
    `TestAuditProviderRefsOnlyEffectiveSelection`.

## QC Issue Resolution

- QC-001 resolved: known sensitive values are rejected before `SubmitTask`; no
  plaintext reaches HTTP.
- QC-002 resolved: SecretRef names/scopes match git helper, llm proxy, and redaction
  consumer contracts.
- QC-003 resolved: actual worker sandbox objects resolve via `BlockAddress` and map
  host gate, CPU/memory, GPU counts, and equality affinities.
- QC-004 resolved: accepted pre-running tasks stay `QUEUED_SLOT`; no duplicate submit.
- QC-005 resolved: accepted pause/cancel outcomes fold into node state and public
  pause/resume (including grace expiry) behaves correctly.
- QC-006 resolved: answered readiness and exact key are retained until accepted resume;
  pending cards never trigger `ResumeTask`.
- QC-007 resolved: delete cancels parked PAUSED/WAITING_HUMAN nib tasks and propagates
  cancellation failure.
- QC-008 resolved: delayed/stale resume replies cannot roll back newer control
  versions or decisions; save errors propagate.
- QC-009 resolved: normal construction cannot silently route task control through the
  legacy scheduler.
- QC-010 resolved: durable dispatch identity is persisted/reconstructed so racing
  pause/delete fences the submission; control-version save errors propagate.
- QC-011 resolved: the entire dispatch fold is fenced against persisted identity,
  generation, and control version before any mutation; a late SubmitTask reply after
  an immediate pause/force-cancel is discarded while PAUSED generation N+1 remains,
  and explicit resume submits generation N+1.
- QC-012 resolved: confirmed pre-submit PAUSE tombstones invalidate the matching
  generation even when a pause advanced `ControlVersion`, preserving PAUSED and
  arranging a valid fresh submission on explicit resume instead of returning 404.
- QC-013 resolved: resume persists its reserved `ControlVersion` and `ResumeInFlight`
  before HTTP so a newer pause targets it with a higher version and stops the task in
  nib; delayed resume replies cannot leave the run PAUSED while nib keeps executing.
- QC-014 resolved: lost SubmitTask replies retain identity plus `SubmitUnconfirmed`,
  which is included in `nibWorkerNeedsStop`; public PauseRun fences and stops the
  potentially queued task before reporting PAUSED.
- QC-015 resolved: provider credential refs come only from effective worker/QC/expert
  selections; a real two-provider HCL regression confirms an unused provider's
  credential is absent from `TaskSpec.SecretRefs`.
- QC-016 resolved: the production `legacyTaskControl` switch and branches are
  removed; `NodeController` is kept for unrelated operations and the
  `minimal_domain` example now injects an explicit nib client at its boundary.
- QC-017 resolved: `recordNibTaskResumedOutcome` / `pauseSupersededResume` detect an
  accepted resume racing a newer manual pause, query nib's authoritative state, and
  issue a higher-version stop (or mark `PAUSING`) before settling. Ambiguous resume
  RPC errors after a pause are reconciled through the same nib query/re-stop path, so
  an accepted resume with a lost reply cannot leave nib queued. Real-nib regressions
  cover before-delivery (delivered and lost reply) and after-acceptance holds.
- QC-018 resolved: a `PAUSING` pause outcome keeps the matching node active
  (`RUNNING`) even when it was `PENDING` with `SubmitUnconfirmed` or `ResumeInFlight`,
  retains the run in `PAUSING`, and settles only after release confirmation and
  reconcile. The real-nib regression binds an active lease, triggers public `PauseRun`,
  confirms release, and verifies `PAUSED` convergence.
- QC-019 resolved: `ForcePause` is persisted for immediate and grace-expired stops,
  cancellation failures propagate and keep the run reconcilable in `PAUSING`, and
  reconcile retries the unresolved targets before settling or applying a queued resume.
  Regressions cover both immediate and grace-expired failure followed by successful
  reconcile to `CANCELED`/`PAUSED`.
- QC-020 resolved: the worker bridge preserves the plan archive blob key, SHA-256, and
  root/module relative bundle path in the actual submitted `TaskSpec`; real-nib
  assertions cover both root and module worker submissions. The executor resolves
  plan inputs against the shared blob namespace (unwrapping the attempt-scoped
  wrapper) and its regression verifies archive fetch, SHA-256 digest checking,
  extraction, and cleanup while the store is attempt-scoped.

## Verification

- Slice gate before round-2 rework: `go run ./scripts/check-go-quality.go` — PASS
  (`0 issues.`; incremental mode
  `2 direct, 9 affected package(s)`, all green including `cmd/sofa`,
  `cmd/sofa-ui-demo`, `internal/actor/run`, `internal/cli`,
  `internal/examples/minimal_domain`, `internal/mcpserver`, `internal/server`,
  and `internal/uidemo`); `go test ./internal/examples/minimal_domain -count=1` — PASS.
- Round-2 targeted verification: `go test ./internal/actor/run -count=1` — PASS (full
  package, including `TestRound2*`, `TestAuditControls*`, and pause/after-chain
  regressions); `go test ./internal/actor/run -run
  'TestRound2|TestAuditControls' -count=1` — PASS; `go test
  ./internal/worker/runner -run TestMaterializeTaskBundleResolvesVerifiedPlanArchive
  -count=1` — PASS; `go test ./internal/worker/runner -count=1` — PASS;
  `go vet ./internal/actor/run ./internal/worker/runner` — PASS;
  `golangci-lint run ./internal/actor/run/... ./internal/worker/runner/...` — PASS
  (`0 issues.`).

## Sibling Isolation

- No edits to `internal/actor/merge/**`, `internal/actor/gen/merge/**`,
  `contracts/actors/merge_spec.go`, or `verification/tla/generated/**`.
- No build-tagged `formal`/`chaos` tests were added or required for this slice; no
  `verify-tla.sh --force` or `SOFA_TLA_FORCE=1` was used.
