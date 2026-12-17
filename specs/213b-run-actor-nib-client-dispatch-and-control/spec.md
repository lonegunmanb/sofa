# Specification — Slice 213b: RunActor nib/client Dispatch and Control

## Goal

Move RunActor node execution submission and lifecycle control onto the standard
`nib/client` HTTP protocol while preserving the existing RunActor state machine.
Worker loss recovery belongs to `nib.TaskActor` (`Attempt++`), so RunActor must
not submit a replacement task when a worker dies.

## Functional Requirements

1. **Pure TaskSpec construction**: `internal/actor/run/nib_task_bridge.go` builds
   deterministic `model.TaskSpec` values for worker nodes and independent QC
   executions with `Executor == "sofa.worker.v1"`, deterministic
   `model.TaskID(owner, generation)`, resource requests, opaque JSON payload,
   and secret references only (never plaintext secret values).
2. **Sensitive payload guard**: known sensitive values (`SensitiveVarValues` and
   prompt/system-prompt values marked sensitive) must never be serialized into
   `TaskSpec.Payload`; the bridge fails closed with `ErrNibTaskPayloadSensitive`
   before any HTTP call.
3. **Consumer-compatible SecretRefs**: git token/SSH refs are emitted in
   `git_cred_helper` scope, model-provider `APIKeyRef`/`BearerTokenRef` refs in
   `llm_proxy` scope, and remaining environment keys in `redact_only` scope.
   Logical `SecretRef.Name` values match the names consumers request.
4. **Resource mapping**: resolve the worker sandbox through
   `workerspec.BlockAddress` (including cty object addresses), map CPU, memory,
   host-only gate, GPU device counts (bare, vendor-qualified, and model-qualified
   GPU names), tolerations, and equality affinities into
   `model.ResourceRequest`.
5. **Submit through nib/client**: node dispatch calls `nib/client.SubmitTask`
   with the constructed spec. The deterministic `TaskID` and `Generation` are
   persisted before the HTTP call; accepted `QUEUED`/`CLAIMING`/`LAUNCHING`
   responses remain active as `QUEUED_SLOT` and are never re-submitted by a
   reconcile pass.
6. **Pause and cancel through nib/client**: pausing a node calls
   `nib/client.PauseTask`, and forced termination (including grace expiry and
   delete cleanup) calls `nib/client.CancelTask`, using the current generation
   and an advancing control version. Accepted outcomes are folded into node
   state (`PAUSED` settles the node, `PAUSING` remains active, `CANCELED` bumps
   the generation so resume submits fresh work). Cancellation failures propagate
   before delete cleanup is declared complete.
7. **Two-key resume fence**: resuming a node calls `nib/client.ResumeTask` with
   a strictly advancing `ControlVersion` and, for decision-answered work, the
   exact authoritative `DecisionID` retained until an accepted resume is
   persisted. Missing, stale, or mismatched keys are rejected before HTTP.
8. **Apply-time CAS**: accepted pause/resume replies re-check task identity,
   generation, prior control version, decision readiness/key, and current pause
   intent under the actor lock; superseding state is preserved and persistence
   failures propagate.
9. **No upper-layer worker-death re-dispatch**: RunActor does not implement or
   invoke an `OnWorkerDead` handler that re-submits work. Worker loss is owned
   by nib's TaskActor and is only observed by RunActor as generation-level task
   state.
10. **Routing boundary**: normal RunActor construction routes task submission
    and lifecycle control exclusively through `nib/client`. There is no
    production `legacyTaskControl` switch: supplying a `NodeController` without
    a nib bridge/client still fails task dispatch/control closed with
    `ErrNibTaskClientMissing`, while the `NodeController` remains available for
    unrelated operations. Tests and examples supply an explicit nib client at
    their boundary; dual-mode server assembly remains 214b's scope.

## Non-Functional Requirements

- All new production functions satisfy `funlen <= 80` and `gocognit <= 30`.
- No test-only branches or `FAKE_*` switches in production code.
- Parallel sibling isolation: `internal/actor/merge/**`,
  `internal/actor/gen/merge/**`, `contracts/actors/merge_spec.go`, and
  `verification/tla/generated/**` are untouched.
- Existing RunActor behavior and tests remain green.

## Acceptance Criteria

- `TestNibTaskBridge`, `TestQC213b*`, `TestPause`, and `TestRun` verify
  deterministic TaskSpec construction, sensitive-value rejection before HTTP,
  consumer-compatible secret refs, sandbox resource mapping, queued status
  preservation, pause/resume/grace-expiry/delete control, decision-key CAS
  lifecycle, blocked-submission stop races, and the two-key `ResumeTask` fence.
- Real `nib/server.PublicHandler` + task-domain regressions in
  `nib_task_bridge_real_nib_test.go` verify delayed SubmitTask replies after
  force-cancel, pre-submit pause tombstones recovering on explicit resume,
  pause fencing an in-flight ResumeTask, lost SubmitTask replies still being
  stopped by PauseRun, missing parked-task resume rebuilding a fresh
  generation, and two-provider HCL plans requesting only effective worker/QC
  provider credentials.
- `internal/examples/minimal_domain` supplies an explicit in-process nib client
  and passes without activating any production legacy task-control path.
- The RunActor package contains no `OnWorkerDead` re-dispatch implementation,
  and a regression verifies worker-death notifications do not cause an
  upper-layer re-submit.
- `go run ./scripts/check-go-quality.go` passes.
