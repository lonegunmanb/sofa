# Implementation Plan — Slice 213b

## Constitution Check

- **Spec first**: this plan and `tasks.md` precede production edits.
- **Sibling isolation**: no edits to merge actor, generated merge code, merge
  contracts, or TLA+ artifacts.
- **Quality gates**: focused helpers keep every function below the repo's
  `funlen`/`gocognit` limits; no `nolint` bypasses.
- **No test backdoors**: tests use the real `nib/client` against an `httptest`
  server rather than production test switches.

## Approach

1. **Bridge seam** — define the narrow `NibTaskClient` interface in
   `nib_task_bridge.go` for `SubmitTask`, `PauseTask`, `ResumeTask`, and
   `CancelTask`. `*nibclient.Client` satisfies it directly.
2. **Deterministic identity** — construct task identity from the run/node owner
   reference and generation using `model.TaskID`; use a stable owner kind and
   sub-ID for worker versus independent QC roles. Persist the deterministic
   identity with the dispatch intent before unlock; reconstruct it for an
   outstanding pre-submit node when a stop races the HTTP call.
3. **Spec builders** — build `model.TaskSpec` with executor `sofa.worker.v1`,
   opaquely encoded `runner.SofaWorkerTaskPayload` with a bound
   `Fence{TaskID,Generation}`, resource requirements from
   `workerspec.BlockAddress` + `sandboxspec.SchedulerDemandFor`, sensitive-value
   rejection, and logical `model.SecretRef` entries with consumer-compatible
   names and scopes. Never serialize plaintext secrets into the payload.
4. **Control helpers** — expose bridge methods that persist advancing control
   versions, submit tasks, pause tasks, cancel tasks, and enforce the
   `(ControlVersion, DecisionID)` resume fence before calling the client.
   Propagate persistence and control failures. Persist `SubmitUnconfirmed`,
   `ResumeInFlight`, and `NibPaused` intent so a stop arriving before, during,
   or after an RPC still fences the affected generation.
5. **RunActor integration** — add the bridge to `RunOptions`, track `TaskID`,
   `Generation`, `ControlVersion`, `PendingDecisionID`, and `DecisionAnswered`
   on `nodeStateRecord`/projections, and route dispatch/pause/cancel/resume and
   delete cleanup through the bridge. Fold accepted control outcomes into node
   state, preserve queued active status, retain the answered decision key until
   an accepted resume, and CAS resume writebacks. Normal construction fails
   closed without nib rather than silently falling back to the legacy scheduler;
   `NodeController` remains available for unrelated operations only, with no
   production `legacyTaskControl` switch. Tests/examples inject an explicit nib
   client at their boundary.
   - Fence the entire dispatch fold against persisted identity, generation, and
     control version before mutating node state; a late reply for a canceled
     generation is discarded. Confirmed pre-submit tombstone rejections and
     missing parked-task resume targets invalidate the dead identity so an
     explicit resume submits a fresh generation in the same reconcile turn.
   - Emit `llm_proxy` provider refs only for the effective worker, QC round, and
     applicable arbitration experts rather than every provider in the plan.
6. **Worker-death isolation** — verify there is no `OnWorkerDead` re-dispatch
   path in RunActor; add an explicit regression test for task-owned recovery.

## Verification

- `go test ./internal/actor/run -run 'TestAuditControls|TestAuditProviderRefs|TestQC213b' -count=1`
- `go test ./internal/actor/run ./internal/examples/minimal_domain -count=1`
- `go vet ./internal/actor/run/...`
- `golangci-lint run ./internal/actor/run/...`
- `go run ./scripts/check-go-quality.go`
- Write `/.sofa/artifacts/summary.md` with exact evidence.

## Risks and Mitigations

- **Large RunActor file**: keep bridge logic in the new file and only add small
  call-site helpers to `run_actor.go`.
- **State compatibility**: new persisted fields are `omitempty` and default to
  zero so existing snapshots decode unchanged.
- **Duplicate dispatch races**: deterministic `TaskID` persisted before HTTP
  plus nib's idempotent `SubmitTask` keeps retried dispatch safe, while pause
  and delete fence the same identity.
- **Stale control replies**: compare task identity, generation, prior control
  version, decision state, and pause intent under lock before writeback.
- **Pre-submit / ambiguous submits**: persist `SubmitUnconfirmed` and the
  deterministic identity before HTTP; treat tombstone or 404 responses as
  authoritative invalidation of that generation while preserving stop intent.
- **Provider credential leakage across tasks**: derive `SecretRefs` from the
  effective worker/QC/expert provider selection so unused plan providers are
  never resolved by the worker.

## QC-011..QC-016 Resolution

- QC-011: `foldDispatchOutcomeLocked` fences identity, generation, and control
  version before changing TaskID, generation, decisions, status, or errors; a
  delayed SubmitTask reply after force-cancel is discarded and resume submits
  generation N+1.
- QC-012: confirmed pre-submit tombstone rejections invalidate the matching
  generation even after a pause advanced `ControlVersion`, preserving PAUSED
  and triggering a fresh submission on explicit resume.
- QC-013: resume reserves `ControlVersion` and `ResumeInFlight` before the HTTP
  call, so a newer pause targets that version and stops the task in nib.
- QC-014: lost SubmitTask replies retain deterministic identity plus
  `SubmitUnconfirmed`; `nibWorkerNeedsStop` includes ambiguous submissions so
  PauseRun fences the potentially active task.
- QC-015: `collectNibProviderRefs` emits only effective worker/QC/expert
  provider credentials; a real two-provider HCL regression confirms the
  unrelated provider is absent from TaskSpec.SecretRefs.
- QC-016: removed the production `legacyTaskControl` field and every branch
  using it; `internal/examples/minimal_domain` now injects an explicit
  in-process nib client, and `NodeController` is no longer a task-control
  bypass.
