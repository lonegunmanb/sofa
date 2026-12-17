# Slice 207 Implementation Plan

## 1. Cluster Pub/Sub + Outbox/Inbox

- Extend `nib/daprhost` with explicit Pub/Sub component options:
  - default `pubsub.in-memory`;
  - `pubsub.redis` rendering for cluster mode with `redisHost`, password, TLS;
  - keep `WriteComponents` backwards compatible and add an options-aware API.
- Wire `daprhost.Options.PubSub` through `cmd/nib` `server` and `worker`
  flags/env (`--redis-host`, `--redis-password`, `--redis-tls`).
- Align chaos `redis-pubsub.yaml` component name to `sofa-pubsub`.
- Add a bounded idempotent Outbox Inbox to `relay.DaprRelayBus`:
  - key by durable `(SenderActorType, SenderActorID, MessageID)`, not the
    transport CloudEvent `ID`;
  - track `in-flight`, `accepted`, and `settled` separately so transient target
    failures release the record for redispatch while an accepted message whose
    `AckOutbox` failed retries settlement only (never re-invokes the target);
  - keep bounded CloudEvent-ID dedupe for wake deliveries.
- Keep `actorrt` write-ahead reminder and synchronous unregister invariants and
  add focused tests where coverage is thin.

## 2. OwnerRef Decision Center + Task Wait/Answer Flow

- Extend `nib/client` types:
  - `Decision.OwnerRef`, `CreateDecisionRequest`, `DecisionFilter`.
  - `CreateDecision`, variadic `ListDecisions(ctx, filters...)`.
- Extend `nib/actor/task` DTOs and domain with `WaitHumanReq`/`WaitHumanResp`
  and `WaitHuman` transition:
  - active task -> `WAITING_HUMAN`, clears lease, queues `PendingRelease` if
    needed, binds `PendingDecisionID`.
  - idempotent for the same pending decision; rejects terminal/paused/other
    pending decisions.
- Add `TaskActor.WaitHuman` in the hand-written actor wrapper, reusing
  `saveEnvelope`/`flushOutbox` so outbox/reminder invariants hold.
- Tighten `SubmitDecision` to require exact `PendingDecisionID` when one is set.
- Reject `Pause` while `DECISION_ANSWERED` and keep enforcing the exact
  `PendingDecisionID` when resuming a paused task that still carries a pending
  decision, so pause cannot bypass the two-key fence.
- Extend `server.TaskClient`/`DaprTaskClient` with `WaitHuman`.
- Server routes:
  - `POST /api/v1/decisions` (create; task link calls `WaitHuman`; taskless
    requires valid `OwnerRef`);
  - `GET /api/v1/decisions` filtering by owner/task/status;
  - answer handler validates owner conflicts, stays idempotent, never resumes
    or dispatches.
- Publish `decision_created`/`decision_answered` WS task events.

## 3. ArtifactPin + Blob GC + TaskActor Pin Wiring

- New `nib/artifact/pin.go`:
  - `Pin`, `PinScope`, `PinStore`, `MemoryPinStore`, `FilePinStore`;
  - validation of holders, refs, and system `nib.terminal:<TaskID>` namespace;
  - `Pin`/`Unpin`/`Get`/`List`/`IsProtected`/`ProtectedBlobKeys`.
- Make `FilePinStore.Unpin` persist the candidate pin document before mutating
  the in-memory registry so failed persistence preserves GC protection.
- Apply the same persist-before-publish rule to `FilePinStore.Pin` so a failed
  holder replacement keeps the original refs and GC protection live.
- New `nib/blob/gc.go`:
  - `KeyLister` optional interface, `Protector` interface, `GC` runner;
  - fail-closed when protector is missing;
  - add per-key `KeyGuard` shared with pin stores to serialize pin publication
    with the GC protection check plus `Delete`, and add `List` to `LocalStore`.
- Wire `TaskActor` terminal pin mirror/release:
  - `gentask.Options` accepts an optional terminal notifier;
  - `beforeSave` mirrors the terminal pin to `Pinner` before the envelope
    commits and before any release RPC, failing closed if pin publication
    fails and rolling the mirror back if the terminal save fails;
  - `afterCommit` performs idempotent repair and `AckTaskTerminal` releases the
    mirror;
  - server `RegisterActors` passes a `task.ArtifactPinner` adapter backed by the
    configured `artifact.PinStore`;
  - `cmd/nib server` creates a durable file-backed pin store under state-dir.
- Tests: pin lifecycle, system/business distinction, shared-key protection,
  GC retention/deletion, file persistence, TaskActor mirror/release.

## 4. Server-Confirmed Wait + CLI

- Add `task_terminal` WS publish on TaskActor terminal commit:
  - `gentask` notifier -> `server.ActorHostConfig.TerminalNotifier` -> WSHub
    `nib.task.events` event.
- Add `nib/client/wait.go`:
  - Subscribe-Before-Snapshot loop over `GetTask` + `WatchEvents`;
  - terminal confirmed only via `GetTaskResp.Terminal`;
  - on disconnect/error, backoff, re-subscribe, then re-snapshot; transient
    snapshot failures (`404`, `429`, `5xx`, transport) retry inside the same
    bounded loop while permanent client errors fail;
  - context cancellation honored.
- Add `cmd/nib/wait_cmd.go` and register `nib wait <task_id>`.
- Tests: initial terminal, live event confirmation, disconnect and reconnect
  with terminal missed during outage, context cancellation.

## 5. Chaos + Verification

- Unskip and de-register the two Outbox chaos tests; update the daemon-free
  matrix test and `tests/chaos/README.md`.
- Rewrite live Outbox submission helpers to the typed deterministic
  `SubmitTaskReq` contract through `POST /api/v1/tasks` with `nib.demo.v1`,
  preflight that the stack serves `TaskActor`, assert acceptance, and hard-fail
  when a post-crash task is missing.
- Add untagged `tests/chaos/outbox_contract_test.go` exercising the request
  shape against a real generated `TaskActor` over Dapr HTTP plus crash
  recovery, outbox retry/flash settlement, and lost-task rejection without a
  container daemon.
- Run targeted tests, `gofmt`, `go vet`, `go run ./cmd/hookspurity ./nib/...`,
  `go run ./cmd/nibboundary ./nib/...`, `golangci-lint` via
  `go run ./scripts/check-go-quality.go`, and compile `-tags=chaos`.
- Update architecture dependency snapshot if `nib` imports change.
- Write artifact summary at `specs/207-.../summary.md` and
  `/.sofa/artifacts/summary.md`.
