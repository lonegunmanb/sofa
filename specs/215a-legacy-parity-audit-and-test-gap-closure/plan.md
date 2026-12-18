# Plan: Slice 215a — Legacy Parity Audit and Test Gap Closure

## 1. Baseline Findings

The new architecture already has focused unit tests in its owning packages.
This slice consolidates them into an explicit parity verification suite and
closes any observable gap from the parity matrix.

## 2. Slice Deliverables

1. `tests/integration/legacy_parity_audit_test.go` — `TestLegacyParityAudit`
   with eight deterministic, in-process parity tests that drive the new
   architecture (not the legacy stack) and assert the required positive and
   negative behaviors.
2. `docs/stage13/215a-parity-checklist.md` — evidence table mapping each of the
   eight §2.4 responsibilities to the exact runnable new-architecture test
   functions and the verification command.
3. If any parity check exposes a genuine new-path coverage hole, add the
   focused regression test in the owning new package (never `internal/legacy`).

## 3. Old-Path Parity Table

This slice is read-only with respect to production wiring, but every legacy
`NodeActor` responsibility and its old call sites must map to a verified new
destination before 215b–215c delete the legacy stack.

| Old flag / caller / field | New destination |
| :--- | :--- |
| `internal/legacy/node/actor.go` `NodeActor` checkpoint diary/recovery (`CheckpointSeq`, `CheckpointRecord`, epoch restore) | `nib/actor/gen/task` `TaskActor` (`CheckpointSeq` monotonic fence, `Attempt++` on worker death) + `nib/checkpoint` `SnapshotStore`/`CheckpointRecord` |
| `internal/legacy/node` pause/cancel/lease release (`ProcessRegistry` slot release, compensating release after pauses/cancels) | `nib/actor/gen/task` `TaskActor` `Pause`/`Cancel`/`ConfirmRelease` + `nib/actor/gen/registry` `ProcessRegistryActor` `ClosedClaims` and pre-registered Reminder `PendingReleases` |
| `internal/legacy/node` human wait + interjection drain (`Checkpoint-and-Exit`, interjection queue) | `nib` Decision Center + `TaskActor` `WaitForHuman`/`SubmitDecision`/`Resume` (`DECISION_ANSWERED` `(ControlVersion, DecisionID)` dual-key) + `nib/worker` `Runtime.Decisions()` drain |
| `internal/legacy/worker/daemon` Sidecar Ask fork registration and session quota/stall watchdog | `nib/session` (`SessionManager`, `StallWatchdog`, `QuotaTracker`) through `nib/worker` `Runtime.Sessions()` and `OnSessionOpened` |
| `internal/legacy/node` Gatekeeper self-check revision loop inside one attempt | `internal/worker/runner` `sofa.worker.v1` Gatekeeper loop keeping the same `TaskID`/`Generation`/`Attempt` |
| `internal/legacy/node` QC rejection / arbitration / Merge rework | `internal/actor/run` `RunActor` / `Arbitrator` submitting a new `Generation + 1` `TaskSpec` through `nib/client`; `internal/worker/runner` merge executor |
| `internal/legacy/node` Diverge candidate parallelism and promotion | `internal/actor/run` `RunActor` concurrent independent `TaskSpec`s with distinct `OwnerRef.SubID`s and promotion of the best successful candidate |
| `internal/legacy/node` `after_chain` / `TrapPoller` slot-holding polling | `internal/actor/run` `RunActor` 0-slot control-plane Webhook Trap (`OnWebhookTrapObservation`) and taskless Human Trap backed by nib Decision Center (`TaskID == ""`) |

## 4. Test Strategy & Negative Cases

`TestLegacyParityAudit` runs all eight subtests in-process:

- Checkpoint parity: stale attempt cannot advance `CheckpointSeq`; worker death
  increments `Attempt` and requeues only after claim closure; a new store
  instance restores the persisted two-phase checkpoint record.
- Pause/cancel parity: unconfirmed release keeps `PendingReleases`; closed
  release converges to paused; cancel terminalizes while retaining release
  obligation; registry `ClosedClaims` rejects replay.
- Human handoff parity: resume with wrong `ControlVersion` or wrong
  `DecisionID` is rejected; exact dual-key resume succeeds; runtime decision
  drain delivers interjections.
- Sidecar parity: `Runtime.Sessions()` exposes the registered live session and
  fork capability; unsupported fork is rejected; quota exhaustion refuses
  further reservations while rollback restores one.
- Gatekeeper parity: a failed gatekeeper keeps the same task identity and
  re-runs within the single attempt.
- QC/arbitration/merge parity: rework submits `Generation + 1`; stale
  generation cannot pass the terminal-ack/decision fence.
- Diverge parity: candidates receive distinct `OwnerRef.SubID` and isolated
  terminal fencing; promotion selects the best successful candidate.
- Post-gate parity: probe/webhook trap and after action claim zero slot leases;
  human trap creates a taskless Decision Center card and rejects stale replay.

## 5. Verification

- `go test ./tests/integration/... -run TestLegacyParityAudit -count=1`
- `go test ./<changed_pkg> -race -count=1` for every modified package
- `golangci-lint run ./<changed_pkg>/...` for every modified package
- `go run ./cmd/nibboundary ./nib/...` if any `nib/` file is touched
- `go run scripts/check-go-quality.go`

## 6. Round 1 QC Rework (d68a8d6)

QC-001, QC-002 and QC-003 are genuine wiring gaps exposed by the parity tests:

- Row 3: `SofaWorkerExecutor` emits `DecisionRequest` in `sofa.worker.outcome`, but the
  embedded `TaskWorker` never turns it into a nib Decision Center card, and
  `TaskWorker.waitForHuman` only calls the generated `WaitForHuman` RPC (no `DecisionID`).
  The board endpoint also routes to the legacy `NodeActor` instead of the active
  `TaskWorker` on the new work plane.
- Row 4: `POST /sidecar_ask` still calls the legacy daemon client/embedded daemon; the
  embedded nib mount does not expose the new work-plane `Runtime.Sessions()` fork path.
- Row 6: `SofaWorkerExecutor` drops `NodeOutcome.ArbitrationDecision` from the worker outcome
  handoff, so RunActor cannot project an actionable arbitration card or drive the real
  `Generation + 1` resume. Merge rework must also be exercised through the RunActor merge
  notification path, not by literal generation fixtures.

### Old-Path Parity Table (Round 1 rework)

| Old flag / caller / field | New destination |
| :--- | :--- |
| `internal/legacy/node/actor.go` worker `DecisionRequest` outcome handling (`appendDecisionRequestEntryLocked`, `PendingDecisionID` park) | `internal/worker/runner` `sofa.worker.outcome` payload (`DecisionRequest`, outcome digest) -> production worker handoff creates a task-linked nib Decision Center card (`TaskID`, `Generation`, deterministic `ID`) and calls `TaskActor.WaitHuman`; answer via `POST /api/v1/decisions/{id}/answer` -> `TaskActor.SubmitDecision` -> `ResumeTask` -> `Runtime.Decisions().DrainDecisions()` |
| Legacy board/interjection delivery to `NodeActor` (`internal/server/handlers.go` board route; `internal/legacy/node/actor.go` interjection queue) | Board endpoint on the new work plane resolves the active `nib/worker` task and injects exactly once via `TaskWorker.EnqueueDecision` so the running `Work` loop observes it through `Runtime.Decisions()` |
| `internal/legacy/worker/daemon/daemon.go` `InvokeSidecarAsk` / embedded daemon sidecar | Production `sidecar_ask` route resolves the active `TaskWorker` (`SessionsForTask`) and calls the new work-plane Sidecar executor against `Runtime.Sessions()` with native fork (`ForkFromSessionID`), returning structured unsupported-capability errors for unsupported roles |
| `internal/legacy/node/actor.go` arbitration card + human resume (`ArbitrationDecision`, expert opinions, checkpoint binding) | `SofaWorkerExecutor` preserves `NodeOutcome.ArbitrationDecision` (trigger round, expert opinions, checkpoint binding) in the worker outcome event and `nib` outcome envelope; `RunActor` projects an actionable arbitration Decision Center card and resumes through `ResumeTask` with `Generation + 1` and the selected directive |
| Legacy `MergeActor` rework notification -> Node rework | `RunActor.OnMergeEvent` production bridge handles `MergeEpoch`/`SourceEpoch`, `ReworkSource`, target branch/SHA, and report by submitting exactly one new `TaskSpec` at `Generation + 1` for the conflicted node while leaving integrated/running siblings untouched and fencing stale replay |

## 6. Constitution Check

- Spec-first: this spec/plan/tasks precede test edits.
- TDD: parity tests are written before any gap-closure edits.
- Pure core: parity checks use deterministic in-process actors/harnesses.
- No production test backdoors: no `FAKE_*` code paths in production.
- Legacy untouched: zero edits under `internal/legacy/`.

### Round 1 Rework Design

The production handoff remains inside the new `nib` work plane and uses
consumer-side capabilities rather than importing sofa's legacy `internal` types:

1. **Worker human handoff (QC-001)**: extend the nib executor outcome with the
   decision-card request and arbitration payload emitted by an executor. The
   serving `TaskWorker` owns a narrow `DecisionService` boundary that creates
   (idempotently by task/generation/request) and persists the linked Decision
   Center card, then parks the task through `TaskClient.WaitHuman` with that
   exact `DecisionID`. The card answer flows through the nib Decision Center
   handler to `TaskActor.SubmitDecision`/`ResumeTask`; the resumed dispatch
   carries `DecisionAnswer` into the worker and the running runtime drains one
   `Decision` injection. The embedded sofa server supplies the concrete
   Decision Center implementation.
2. **Board interjection (QC-001)**: the sofa board route resolves the active
   nib work-plane task for the node and calls the new generic worker
   `EnqueueDecision` boundary (or a server-side worker invoker for the same
   endpoint) instead of invoking legacy `NodeActor`. The worker accepts exactly
   one board decision for the active task and `Runtime.Decisions()` drains it
   once.
3. **Sidecar Ask (QC-002)**: the embedded worker mounts a sidecar route backed
   by `TaskWorker.SessionsForTask` and the new `SidecarExecutor`-equivalent
   native fork opener. The production sofa backend resolves the active worker
   and task through the nib work plane, calls that route with the requested
   role, forwards structured unsupported-capability errors, and never silently
   falls back to the legacy daemon. The adapter reconstructs the real
   read-only/container `RecordJSON` and enforces native-fork support.
4. **Arbitration and rework (QC-003)**: preserve `ArbitrationDecision` and its
   checkpoint binding in the nib outcome/event and expose a generic pending
   decision payload. An owning `RunActor` projects the actionable arbitration
   card when the worker parks, and a human `clarify_and_rework` answer submits
   one new `TaskSpec` at the preceding generation + 1. Merge rework remains a
   `RunActor` merge-notification responsibility and is verified through the
   real `NibClient` merge topology, without a literal generation shortcut.
