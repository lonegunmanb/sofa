# Slice 203 - Model-Driven `nib.TaskActor` and ACK Terminal Protocol

## Delivered

- `nib/actor/task` - shared DTOs and boundary hooks: `SubmitTask`, `Checkpoint`,
  `CompleteTask`, `SubmitDecision`, `ResumeTask`, `PauseTask`, `CancelTask`,
  `AckTaskTerminal`, `ConfirmRelease`, `RetryQueues`, `GetTask`; `TerminalReceipt`,
  `ArtifactPin`, `PendingRelease`, `PendingEvent`, `Tombstone`, `ArtifactPinner`,
  `ClaimReleaser`; timing/retention constants and `ErrOutboxBackpressure` /
  `ErrNoReminderScheduler`.
- `nib/actor/task/domain` - pure, clock-injected reducer for the full lifecycle.
  No Git, HCL, cty, DAG or `sofa/internal` coupling; `hookspurity` clean.
- `contracts/actors/task_spec.go` - finite control projection, 11 actions,
  exhaustive outcome enums and TLA invariants.
- `nib/actor/gen/task` - `domain_iface.gen.go` and `task_actor.gen.go` emitted
  only by `sofa-spec-gen`; hand-written `logic.go` adapter and `actor.go` host
  wiring (write-ahead registration, outbox materialization, pin mirroring).
- `nib/actorrt` - `Config.BeforeSave` (runs inside the turn lock before every
  `SaveAtomic`, aborts the save on error) and `Config.KeepReminder`; empty-queue
  `UnregisterReminder` moved strictly inside the turn-lock critical section.
- `verification/tla/generated/{Task.tla,Task.cfg,proofs.lock.json}` regenerated;
  all 7 locked models re-verified.

## Protocol decisions

- Active fence `(Generation, Attempt, LeaseID)` plus monotonic `CheckpointSeq`
  guards checkpoints and terminal settlement; stale generations/attempts/leases
  are rejected without state mutation.
- Closed 11-state lifecycle; `WAITING_HUMAN`, `DECISION_ANSWERED` and `PAUSED`
  hold zero leases.
- `DECISION_ANSWERED` never auto-queues. `ResumeTask` requires a strict
  `ControlVersion` increase and, for decision resume, an exact `DecisionID`.
- `SubmitDeadline` (15m lifetime, 30s skew, 1h tombstones) only gates
  submission. Terminal settlement writes the receipt and
  `ArtifactPin("nib.terminal:<task>")` before returning; an unacked receipt is
  retained 7d and is never deleted on `SubmitDeadline` expiry. `AckTaskTerminal`
  releases the pin, is idempotent per generation, and keeps a 1h dedupe tail.
- Durable obligations are write-ahead: the retry reminder is registered inside
  the turn lock before the state save, and registration failure fails closed.
  The outbox is capped at 1024 (`ErrOutboxBackpressure`). `PendingReleases` are
  cleared only after a `ClosedClaims` confirmation; the reminder is unregistered
  only in the same lock once both outbox and releases are empty.

## QC-001 rework - automatic Registry release dispatch

The durable `PendingReleases` obligation is now delivered, not merely retained:

- `nib/actor/task.ClaimReleaser` (`ReleaseClaimReq` / `ReleaseClaimResp`) is the
  consumer-side release boundary injected through `gen/task.Options.Releaser`.
- `nib/actor/gen/task.InvokerClaimReleaser` adapts `relay.ActorInvoker` to the
  frozen singleton `ProcessRegistryActor` `ReleaseSlot` RPC. A nil RPC error is
  the `ClosedClaims` confirmation (the freed, queued-cancellation, early-close
  and already-empty verdicts all write the tombstone for a named claim key); a
  transport or domain error keeps the obligation.
- `Config.AfterCommit` runs outside the turn lock and attempts every durable
  release after each committed turn. It therefore covers the creating
  Complete/Pause/Cancel turn and every reminder-driven `RetryQueues` turn. A
  re-entrancy guard prevents a nested flush from double-dispatching.
- An unconfirmed (`Closed=false`) or failed reply leaves `PendingReleases`
  intact and keeps the retry reminder armed through the `KeepReminder` hook.
- `applyClosedRelease` clears through the domain `ConfirmRelease`, mirrors the
  generated control projection, and unregisters the reminder inside the same
  turn-lock critical section that observes both the outbox and release queue
  empty.
- `TaskActor.ReminderCall` bridges Dapr's durable reminder (including an empty
  payload) to the generated `DispatchReminder` -> `RetryQueues` turn.
  `SetStateManager` re-drives outstanding releases on activation so a restart
  recovers without waiting for the next tick.

QC-001 tests:
`TestImmediateReleaseDispatchClearsOnlyAfterClosedClaims`,
`TestUnconfirmedReleaseKeepsObligationAndReminder`,
`TestReminderRetriesTransientRegistryError`,
`TestRestartActivationRedrivesDurableRelease`,
`TestReminderCallBridgesDaprDelivery`,
`TestInvokerClaimReleaserCallsRegistryReleaseSlot`,
`TestInvokerClaimReleaserFailsClosedOnTransportError` and
`TestInvokerClaimReleaserRequiresInvoker`.

## Verification

- `go run ./scripts/check-go-quality.go` -> exit 0 on the final clean run
  (gofmt, vet, nibboundary, full `go test ./...`). An earlier in-flight run
  raced with the live edits and was discarded.
- `go test ./nib/actor/task/... ./nib/actor/gen/task/... ./nib/actorrt/... -count=1` PASS.
- `go run ./cmd/hookspurity ./nib/...` clean; `go run ./cmd/nibboundary ./nib/...`
  clean (`[NIB001]`/`[NIB002]`).
- `golangci-lint run -c .golangci.yml ./nib/actor/gen/task/... ./nib/actor/task/...`:
  0 issues, with `funlen <= 80` and `gocognit <= 30`; no `//nolint` used to
  bypass limits.
- `sofa-spec-gen --check` for `Task` OK; `--verify --check-lock` reports all 7
  models matching `proofs.lock.json`.
- TLC `Task` model: PASS, 148 distinct states. Full `verify-tla.sh` suite PASS.

## Environment caveat

The containerized TLC image could not be pulled (Docker registry connection
timeout). Formal verification used the same pinned `tla2tools.jar` through a
host OpenJDK 21 (`SOFA_TLC_RUNNER=java`); `check-lock` matched all 7 models.
Host-side containerized re-verification is the only outstanding follow-up.

## Scope

No changes to `wontonsched`, legacy `internal/actor/**`, `web/**`, server,
worker or CLI code. Cross-actor compose models are deferred to Slice 204 and
runtime wiring to Slice 205.
