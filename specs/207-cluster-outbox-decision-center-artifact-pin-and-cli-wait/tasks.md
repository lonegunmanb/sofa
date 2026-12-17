# Slice 207 Tasks

## T1 — Spec-First Artifacts
- [x] Create `spec.md`, `plan.md`, `tasks.md` under `specs/207-cluster-outbox-decision-center-artifact-pin-and-cli-wait/`.

## T2 — Cluster Redis Pub/Sub + Inbox
- [x] Add daprhost Pub/Sub options + `pubsub.redis` rendering + tests.
- [x] Wire `--redis-host` / `--redis-password` / `--redis-tls` into `nib server` and `nib worker`.
- [x] Align chaos `sofa-pubsub` component name.
- [x] Add bounded idempotent Inbox dedupe to `DaprRelayBus` + duplicate delivery tests.
- [x] Add/verify Outbox write-ahead, cap, and synchronous unregister tests.

## T3 — Generic OwnerRef Decision Center + Task Waiting
- [x] Add `OwnerRef`, `CreateDecisionRequest`, `DecisionFilter` to `nib/client` + client methods/tests.
- [x] Add `WaitHuman` DTO/domain/actor transition + exact pending-decision fence in `SubmitDecision`.
- [x] Add `WaitHuman` to server `TaskClient`/`DaprTaskClient` and decision create/list-filter/answer owner handling.
- [x] Add tests: taskless Human Trap, task-linked WAITING_HUMAN -> DECISION_ANSWERED without auto-enqueue, two-key ResumeTask, owner filtering/conflicts.

## T4 — ArtifactPin + Blob GC + TaskActor Wiring
- [x] Implement `nib/artifact/pin.go` with memory/file stores, system/business distinctions, protection queries + tests.
- [x] Implement `nib/blob/gc.go` and `LocalStore.List` + GC protection tests.
- [x] Wire TaskActor external pin mirror/release in `afterCommit` + server pin adapter + tests.

## T5 — Server-Confirmed Client/CLI Wait
- [x] Publish `task_terminal` WS event from TaskActor commit.
- [x] Implement `nib/client` reconnect-safe `WaitTask` with Subscribe-Before-Snapshot + tests.
- [x] Implement `cmd/nib` `wait` command + tests.

## T6 — Chaos Pending Tests + Docs
- [x] Unskip `TestPendingOutboxFirstCrashRecovery` and `TestPendingOutboxSurvivesRedisFlash`.
- [x] Remove them from `pendingScenarioMatrix` and update matrix test + chaos README.

## T7 — Verification + Summary
- [x] Run targeted tests, `go run ./cmd/hookspurity ./nib/...`, `go run ./cmd/nibboundary ./nib/...`.
- [x] Run `go run ./scripts/check-go-quality.go`.
- [x] Compile-verify `go test -tags=chaos -c ./tests/chaos`.
- [x] Update `tests/arch` dependency snapshot if imports changed.
- [x] Write `summary.md` and `/.sofa/artifacts/summary.md`.

## T8 — QC-001 Atomic Unpin Remediation
- [x] Add a regression test proving failed `FilePinStore.Unpin` persistence keeps `IsProtected` true and blocks blob GC deletion.
- [x] Persist the candidate pin document before publishing the unpin removal in memory.
- [x] Re-run targeted race tests, chaos-tag compilation, and `go run ./scripts/check-go-quality.go`.

## T9 — QC-002 ArtifactPin Replacement Atomicity
- [x] Persist the candidate pin document in `FilePinStore.Pin` before publishing replacement refs in memory.
- [x] Add regression coverage for a failed holder replacement, including `Get`, `IsProtected`, protected GC sweep, and reopen.

## T10 — QC-003 Concurrent Pin/GC Coordination
- [x] Add shared per-key `blob.KeyGuard` coordinating pin publication with GC protection checks and deletion.
- [x] Hold the key guard across the final protection check plus `Delete` in `GC.Sweep`, and fail closed when the race is lost.
- [x] Add deterministic interleaving and integration tests proving a pin published during sweep cannot be deleted.

## T11 — QC-004 Outbox Chaos Contract and TaskActor Stack
- [x] Replace the flat invalid chaos payload with typed deterministic `SubmitTaskReq` submissions via `POST /api/v1/tasks` using the registered `nib.demo.v1` executor.
- [x] Preflight that the chaos stack serves `TaskActor` and advertises `nib.demo.v1`; assert acceptance and fail closed when a recovered task is missing.
- [x] Add daemon-free contract tests covering legacy rejection, real-`TaskActor` acceptance, first-save crash recovery, outbox delivery across retries/flash, and lost-task rejection.
- [x] Update `tests/chaos/README.md` with the live-stack requirements and daemon-free verification commands.

## T12 — QC-005 Pause/Decision Fence
- [x] Reject pausing a `DECISION_ANSWERED` task so pause cannot clear or bypass the answer fence.
- [x] Enforce the exact `PendingDecisionID` when resuming a paused task that still carries a pending decision.
- [x] Add domain and HTTP regression tests for wrong/missing `DecisionID` and stale `ControlVersion`.

## T13 — QC-006 Terminal Pin GC Visibility
- [x] Mirror the terminal `ArtifactPin` in `TaskActor.beforeSave` before the terminal envelope commits and before release RPCs.
- [x] Fail closed when terminal pin publication fails and roll back the mirror if the terminal save fails.
- [x] Add a blocked-release regression test proving GC cannot delete the committed terminal artifact.

## T14 — QC-007 Wait Reconnect Transient Snapshot
- [x] Retry transient snapshot failures (`404`, `429`, `5xx`, transport) through the bounded resubscribe-before-snapshot loop while keeping permanent client errors fatal.
- [x] Add a disconnect/reconnect test with an initial transient `502` snapshot before the terminal receipt.

## T15 — QC-008 Inbox Retry and ACK Loss
- [x] Key outbox inbox dedupe by durable `(SenderActorType, SenderActorID, MessageID)` identity instead of transport CloudEvent ID.
- [x] Release retryable target failures for redispatch and remember accepted targets so lost `AckOutbox` retries settlement without re-invoking the target.
- [x] Add regression tests for transient target failure retries and ACK-loss settlement without duplicate acceptance.

## T16 — Final Verification and Artifacts
- [x] Run `go run ./scripts/check-go-quality.go`, `go run ./cmd/hookspurity ./nib/...`, and `go run ./cmd/nibboundary ./nib/...`.
- [x] Run race-enabled targeted tests, daemon-free chaos tests, `tests/arch`, and compile the `-tags=chaos` suite.
- [x] Write updated `specs/207-.../summary.md` and `/.sofa/artifacts/summary.md`.
