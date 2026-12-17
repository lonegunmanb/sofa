# Slice 207 — Cluster Outbox/Inbox, Decision Center, ArtifactPin GC, and CLI Wait

## Scope and Boundary

Implemented Stage 13 Slice 207 inside the standalone `nib` substrate. No files under
`nib/redact/**`, `nib/actor/registry/**`, `nib/sched/**`, or `nib/llmproxy/**` were
touched, and `nib/` gained no `sofa/internal`, HCL, `cty`, or Git imports.

## Delivered

### Cluster Pub/Sub, Outbox, and Idempotent Inbox (QC-008)
- `nib/daprhost` renders `pubsub.redis` (Redis Streams) for cluster mode while keeping
  `pubsub.in-memory` as the default; `--redis-host`, `--redis-password`, and `--redis-tls`
  (plus `NIB_REDIS_HOST` / `NIB_REDIS_PASSWORD`) are wired through `nib server` and
  `nib worker`; the chaos Dapr component is named `sofa-pubsub`.
- `DaprRelayBus` now deduplicates outbox deliveries by durable
  `(SenderActorType, SenderActorID, MessageID)` identity, not transport CloudEvent ID:
  - retryable target failures release the in-flight record so a later delivery redispatches;
  - an accepted target whose `AckOutbox` settlement failed is remembered as accepted so
    later deliveries retry settlement only without re-invoking the target;
  - settled deliveries are skipped; wake deliveries keep bounded CloudEvent-ID dedupe.
- Write-ahead Reminder registration, `MaxPendingOutboxEvents = 1024`,
  `ErrOutboxBackpressure`, independent EventIDs, and in-turn synchronous unregister-on-empty
  invariants are preserved and test-covered.

### Generic OwnerRef Decision Center (QC-005)
- Added `OwnerRef`, `CreateDecisionRequest`, and `DecisionFilter` DTOs plus client methods.
- `POST /api/v1/decisions` routes by `OwnerRef`: linked decisions park the active task in
  `WAITING_HUMAN` via `TaskActor.WaitHuman`; taskless decisions create pure control-plane
  Human Trap records without creating an empty task.
- `POST /api/v1/decisions/{id}/answer` is idempotent for identical answers and conflicts on
  differing answers; linked answers drive `WAITING_HUMAN -> DECISION_ANSWERED` only and never
  auto-enqueue or auto-resume.
- Pausing a `DECISION_ANSWERED` task is rejected, and resuming a paused task that still
  carries a pending decision enforces the same exact `DecisionID` plus strictly increasing
  `ControlVersion` two-key fence.
- `GET /api/v1/decisions` supports owner/task/status filters.

### ArtifactPin Lifecycle and Blob GC (QC-001, QC-002, QC-003, QC-006)
- Added `nib/artifact/pin.go` with memory and file-backed stores, system
  `nib.terminal:<TaskID>` vs business pin validation, shared-key refcounting, and
  `Pin`/`Unpin`/`Get`/`List`/`IsProtected`/`ProtectedBlobKeys`.
- `FilePinStore.Pin` and `FilePinStore.Unpin` persist the candidate pin document before
  publishing changed refs in memory, so failed persistence or holder replacement preserves
  the previously durable protection.
- Added `nib/blob/gc.go` with fail-closed protection and `blob.KeyGuard`: per-key pin
  publication is serialized with the GC final protection check plus `Delete`, so a pin that
  becomes active during a sweep cannot be deleted.
- `TaskActor.beforeSave` mirrors the terminal pin to the external `Pinner` before the terminal
  envelope commits and before any release RPC, failing closed if publication fails and
  rolling the mirror back if the terminal save fails. Post-commit repair and
  `AckTaskTerminal` release remain idempotent; the server supplies a file-backed pin adapter.

### Server-Confirmed Client/CLI Wait (QC-007)
- TaskActor terminal commit publishes a `task_terminal` WS event on `nib.task.events`.
- `nib/client.WaitTask` uses Subscribe-Before-Snapshot, confirms terminals only from
  `GetTaskResp.Terminal`, and retries transient reconnect snapshot failures (`404`, `429`,
  `5xx`, transport errors) through the bounded backoff and resubscribe-before-snapshot loop;
  permanent client errors still fail.
- Added `nib wait <task_id>` with `--server`, `--token`, `--generation`, and `--timeout`.

### Outbox Chaos Contract and Pending Matrix (QC-004)
- Unskipped and de-registered `TestPendingOutboxFirstCrashRecovery` and
  `TestPendingOutboxSurvivesRedisFlash`; updated `TestPendingScenarioMatrixIsFullyBound`.
- Live scenarios now submit the typed deterministic `SubmitTaskReq` contract through
  `POST /api/v1/tasks` with the registered `nib.demo.v1` executor, assert `TaskActor`
  acceptance, preflight that the stack serves `TaskActor` and advertises `nib.demo.v1`, and
  treat a missing post-crash task as a hard failure.
- Added untagged `tests/chaos/outbox_contract_test.go` exercising the request shape against a
  real generated `TaskActor` over its Dapr HTTP contract: legacy flat payload rejection,
  typed acceptance, first-save crash recovery with one outbox delivery, retry/flash
  settlement without duplicate delivery, and lost-task rejection.
- Updated `tests/chaos/README.md` with live-stack requirements and daemon-free commands.

## Verification Evidence

- `go run ./scripts/check-go-quality.go`: PASS (gofmt, `go vet ./...`, `nibboundary`,
  golangci-lint 0 issues on all targets, `go test ./... -count=1` all ok).
- `go run ./cmd/hookspurity ./nib/...`: PASS.
- `go run ./cmd/nibboundary ./nib/...`: PASS.
- `go test -race -count=1 ./nib/artifact/... ./nib/blob/... ./nib/actor/task/domain/...
  ./nib/actor/gen/task/... ./nib/actor/relay/... ./nib/client/... ./nib/server/... ./cmd/nib/...`:
  PASS.
- `go test ./tests/chaos -count=1`: PASS (daemon-free topology, fixtures, and Outbox contract
  tests).
- `go test -tags=chaos -c -o /tmp/chaos207.test ./tests/chaos`: compile PASS.
- `go test -tags=chaos ./tests/chaos -count=1 -run TestPendingScenarioMatrixIsFullyBound`: PASS.
- `go test ./tests/arch -count=1`: PASS (dependency snapshot updated for intended nib imports).

## Host-Side Container Verification

The live `-tags=chaos` scenarios (`TestPendingOutboxFirstCrashRecovery`,
`TestPendingOutboxSurvivesRedisFlash`) require Docker/Podman, Redis, Toxiproxy, and a
`TaskActor`-serving `nib` stack, which is unavailable inside this Podman sandbox. Their
compilation, daemon-free matrix binding, and daemon-free real-`TaskActor` contract behavior
were verified here.

The Stage-A `tests/chaos/compose.yaml` still launches the legacy `sofa server` / `sofa worker`
binaries, which do not serve nib `TaskActor` or advertise `nib.demo.v1`; slice `216` switches
that topology to `nib server` / `nib worker`. Until then the live scenarios fail their
TaskActor preflight explicitly rather than passing without exercising `TaskActor`.

Host-side live verification command (after slice 216 topology switch):

```bash
go test -tags=chaos ./tests/chaos -count=1 -v -run 'TestPendingOutbox'
```
