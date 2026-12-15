# Slice 207 — Cluster Outbox/Inbox, Generic Decision Center, ArtifactPin GC, and Confirmed CLI Wait

## Purpose

Complete the standalone `nib` distributed protocol substrate required by Stage 13
Phase F:

1. Cluster-mode Redis Streams Pub/Sub with durable write-ahead Outbox and
   idempotent consumer Inbox behavior.
2. A generic `OwnerRef`-routed Decision Center that supports both task-linked
   human decisions and taskless control-plane human traps without auto-enqueuing.
3. Full `ArtifactPin` lifecycle with blob GC protection across system terminal
   pins (`nib.terminal:<TaskID>`) and business pins.
4. Server-confirmed `nib` client/CLI `wait` that uses Subscribe-Before-Snapshot
   and reconnects without losing a terminal `TerminalReceipt`.

## Non-Goals / Forbidden Areas

- Do not modify `nib/redact/**`, `nib/actor/registry/**`, `nib/sched/**`, or
  `nib/llmproxy/**`.
- Do not import `sofa/internal/**`, HCL, `cty`, `golden`, or Git packages inside `nib/`.
- Do not make the Decision Center auto-enqueue or auto-resume a task.
- Do not add test backdoors to production code.
- Do not bypass `.golangci.yml` gates (`funlen <= 80`, `gocognit <= 30`, `nolintlint`).

## Functional Requirements

### R1 — Cluster Pub/Sub and Outbox/Inbox

- Local `daprhost` remains `pubsub.in-memory` by default.
- Cluster configuration renders `pubsub.redis` (Redis Streams) when a Redis host
  is configured, with `redisHost`, optional `redisPassword`, and optional TLS.
- `nib server` and `nib worker` accept cluster Redis configuration via flags and
  `NIB_REDIS_HOST` / `NIB_REDIS_PASSWORD`.
- Chaos `sofa-pubsub` component aligns with `daprhost.PubSubComponentName`.
- Actor Outbox keeps `MaxPendingOutboxEvents = 1024`, `ErrOutboxBackpressure`,
  independent `EventID`s never merged, write-ahead `RegisterReminder` before
  state commit (failure aborts save), and synchronous in-turn-lock-only
  `UnregisterReminder` when the outbox/release queue is empty.
- `DaprRelayBus` consumes with a bounded idempotent Inbox keyed by the durable
  `(SenderActorType, SenderActorID, MessageID)` identity, never by the
  transport CloudEvent `ID` alone, so Redis Streams redelivery cannot duplicate
  business execution:
  - a retryable target failure releases the in-flight dedupe record so a later
    delivery redispaches;
  - an accepted target whose `AckOutbox` settlement fails is remembered as
    accepted so later deliveries retry settlement only and never re-invoke the
    target;
  - a fully settled message is a no-op;
  - wake deliveries retain their bounded CloudEvent `ID` dedupe.

### R2 — Generic Decision Center

- `client.Decision` and create/list/answer APIs carry `OwnerRef` routing plus
  optional `TaskID`/`Generation`.
- `POST /api/v1/decisions` creates a pending decision:
  - with `TaskID`: parks the linked active `TaskActor` into `WAITING_HUMAN`
    with the decision ID as its pending decision.
  - without `TaskID`: creates a pure control-plane Human Trap decision (requires
    a valid `OwnerRef`).
- `POST /api/v1/decisions/{id}/answer` is idempotent for identical answers and
  conflicts on different answers.
  - linked task: drives `WAITING_HUMAN -> DECISION_ANSWERED` through
    `TaskActor.SubmitDecision`; never calls `ResumeTask` or tracks for dispatch.
  - taskless: persists the answer only.
- `TaskActor` exposes a `WaitHuman` transition to `WAITING_HUMAN` with zero
  leases and a durable `PendingRelease` when a lease was held.
- `TaskActor.ResumeTask` remains the only path back to `QUEUED`, requiring a
  strictly increasing `ControlVersion` and exact `DecisionID` from
  `DECISION_ANSWERED`. Pausing an answered task is rejected, and a paused task
  that still carries a pending decision enforces the same exact `DecisionID`
  fence on resume, so pause can never bypass the two-key gate.
- `GET /api/v1/decisions` supports filtering by `OwnerRef`, `task_id`, and
  `status`.

### R3 — ArtifactPin Lifecycle and Blob GC

- `nib/artifact/pin.go` provides an `ArtifactPin` registry supporting mount,
  query, list, unlock, and protected-key query, with memory and file-backed
  stores.
- System pins use `Holder = "nib.terminal:" + TaskID` and are distinguishable
  from business pins; spoofed/mismatched system holders are rejected.
- `nib/blob/gc.go` sweeps candidate blob keys and fails closed when no protector
  is configured. Any blob key referenced by any active pin is never deleted.
- Unpinning one holder never removes protection while another active holder
  still references the same key.
- `FilePinStore.Pin` and `FilePinStore.Unpin` persist the candidate pin
  document before publishing changed refs in memory; a persistence failure
  leaves the previously committed pin and its GC protection intact (including
  when a holder replacement fails).
- `blob.KeyGuard` serializes per-key pin publication with GC protection checks
  and deletion. `GC.Sweep` holds the key guard across the final protection
  check and `Delete`, while `Pin` holds the same guard while checking
  protection and publishing refs, so a pin cannot become active between the
  check and the delete.
- `TaskActor` mirrors its durable terminal pin into the external `Pinner`
  inside `beforeSave`, before the terminal envelope commits and before any
  release RPC, failing closed if the pin cannot be published; a failed
  terminal save rolls the mirror back. Post-commit repair and release on
  `AckTaskTerminal` remain idempotent.

### R4 — Server-Confirmed CLI Wait

- `nib/server` publishes a `task_terminal` WS event on `nib.task.events` when a
  TaskActor commits a terminal `TerminalReceipt`.
- `nib/client` provides `WaitTask` with Subscribe-Before-Snapshot on
  `/api/v1/ws?topics=nib.task.events`, snapshot confirmation via `GetTask`
  `TerminalReceipt`, and reconnect recovery that re-subscribes before each
  re-snapshot.
- Transient snapshot failures during reconnect (transport errors, HTTP `404`,
  `429`, or `5xx`) retry with the bounded backoff and
  subscribe-before-snapshot loop instead of terminating the wait; permanent
  client errors still fail.
- `cmd/nib` provides `nib wait <task_id>` with `--server`, `--token`,
  `--generation`, and `--timeout`, printing the confirmed terminal receipt.

### R5 — Chaos Pending Matrix

- Remove `t.Skip` from `TestPendingOutboxFirstCrashRecovery` and
  `TestPendingOutboxSurvivesRedisFlash`.
- Remove both entries from `pendingScenarioMatrix` and update
  `TestPendingScenarioMatrixIsFullyBound` plus `tests/chaos/README.md`.
- Both live scenarios submit the current typed `SubmitTaskReq` contract with a
  deterministic `model.TaskID(owner, generation)` and the registered
  `nib.demo.v1` executor through `POST /api/v1/tasks`, assert `TaskActor`
  acceptance, and preflight that the target stack serves `TaskActor` and
  advertises `nib.demo.v1`.
- The crash scenario treats a missing recovered task as a hard failure and
  verifies idempotent replay plus single terminal delivery; the Redis flash
  scenario verifies a task reaches `RUNNING`, crosses the flash, and adopts one
  `TerminalReceipt`.
- Add daemon-free contract tests covering the typed request shape, legacy
  rejection, real-`TaskActor` crash recovery, outbox delivery/flash retries,
  and lost-task failure.
- Compile-verify `-tags=chaos` in this container sandbox; live container run is
  documented as host-side verification. The Stage-A compose topology still
  runs the legacy `sofa` binaries; slice `216` switches it to the
  `nib server` / `nib worker` stack.

## Acceptance Criteria

1. Unit tests prove cluster Redis component generation, bounded Inbox
   dedupe by durable identity and settlement retry, write-ahead outbox/reminder
   invariants, OwnerRef decision routing, task-linked `DECISION_ANSWERED`
   without auto-enqueue, pause/resume decision fencing, taskless Human Trap,
   `ArtifactPin` persist-before-publish and per-key GC coordination, and
   CLI/client wait reconnect recovery.
2. `go run ./cmd/nibboundary ./nib/...` passes.
3. `go run ./scripts/check-go-quality.go` passes.
4. `go test -tags=chaos -c ./tests/chaos` compiles.
5. `go run ./cmd/hookspurity ./nib/...` passes for modified domain code.
