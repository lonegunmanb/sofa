# Implementation Plan - Slice 203

## Approach

1. **DTO first.** Add `nib/actor/task/types.go` with the fixed Stage 13
   timing constants, request/response DTOs, `TerminalReceipt`, `ArtifactPin`,
   `PendingRelease`, `PendingEvent`, `ErrOutboxBackpressure` and the optional
   `ArtifactPinner` boundary.
2. **Pure domain.** Add `nib/actor/task/domain` with a JSON-persistable `State`
   and deterministic, clock-injected transitions: `Submit`, `Checkpoint`,
   `Complete`, `SubmitDecision`, `Resume`, `Pause`, `Cancel`, `AckTerminal`,
   `ConfirmRelease`, `Sweep`, `AppendEvent` and `Project`.
3. **Domain tests.** Cover the fixed submit window, pre-submit tombstones,
   stale quadruples, terminal pin/receipt retention, ACK dedupe, the two-key
   resume fence, pause convergence, ClosedClaims-only release clearing and
   outbox backpressure.
4. **Runtime write-ahead hook.** Extend `nib/actorrt.Config` with `BeforeSave`
   and `KeepReminder`. `Runtime.SaveAtomic` runs the hook under the turn lock
   before persistence; a hook error aborts the save. Outbox and ACK drains
   unregister only while holding the same turn lock that observed an empty
   queue.
5. **Model spec.** Add `contracts/actors/task_spec.go` with a finite control
   projection and exhaustive outcome switches for all eleven actions. The rich
   domain verdicts remain in `nib/actor/task/domain`; the spec projection is
   total.
   The hand-written `nib/actor/task.ClaimReleaser` boundary carries durable
   `PendingRelease` obligations to `ProcessRegistryActor.ReleaseSlot`; the
   generated turn never embeds a transport call.
6. **Generated actor.** Generate `nib/actor/gen/task/{domain_iface,task_actor}.gen.go`
   with `sofa-spec-gen`, then add the hand-written `logic.go` adapter and
   `actor.go` host. The host materializes staged domain events into the durable
   outbox in the same atomic save and registers the retry reminder write-ahead.
7. **Generated actor tests.** Prove registration failure aborts the terminal
   save, nil scheduler fails closed, registration precedes persistence,
   PendingReleases keep the reminder armed after the outbox drains, restart
   reads the receipt, and ACK releases the pin. Also prove the creating turn
   immediately dispatches the release, an unconfirmed/transient reply retains
   the obligation, reminder turns retry it, activation recovery redrives it, and
   the obligation clears only on `Closed`.
8. **Formal verification.** Generate `Task.tla`/`Task.cfg`, run TLC through the
   pinned `tla2tools.jar`, then refresh every model in the shared
   `proofs.lock.json` with `--verify --force --update-lock`.
9. **Gates.** Run `gofmt`, focused tests, `hookspurity`, `nibboundary`,
   `golangci-lint -c .golangci.yml` and `go run ./scripts/check-go-quality.go`.

## Design Notes

- **Reminder ordering.** The generic generator arms `ScheduleReminder` after a
  save, which is insufficient for the Stage 13 crash window. `TaskActor`
  therefore does not emit `ScheduleReminder`: `actorrt.BeforeSave` registers the
  durable reminder with the exact same `task-pending-retry` name before the
  state write, and the spec binds that name to the `RetryQueues` callback.
- **Single queue emptiness decision.** `KeepReminder` is evaluated while the
  turn lock is held. `TaskActor` keeps the timer armed while any
  `PendingReleases` remain, even if the business outbox is empty.
- **Release dispatch.** `Config.AfterCommit` runs outside the turn lock after
  every committed mutating turn. `TaskActor` uses it to attempt each durable
  release through `ClaimReleaser`; a re-entrancy guard prevents nested flushes
  from double-dispatching, and an unconfirmed reply simply leaves the release
  for the reminder-driven `RetryQueues` turn. `ReminderCall` bridges Dapr's
  empty reminder payload to the generated `DispatchReminder` router.
- **Tombstones.** A Cancel/Pause that arrives before Submit writes a 1-hour
  interception record. Submit rejects while the record is live and is safe to
  re-authorize only after it expires.
- **Terminal retention.** `SubmitDeadline` governs submission only. A
  `TerminalReceipt` is retained for 7 days unacked and for a short dedupe tail
  after ACK; both windows are swept by the reminder-driven `RetryQueues` turn.
- **Artifact pin.** The durable `ArtifactPin` record commits atomically with
  the receipt. `ArtifactPinner` is the optional external blob-store mirror and
  is deliberately not required for domain correctness.
- **TLA projection.** Control fields are bounded (`MaxAttempt`,
  `MaxCheckpointSeq`, `MaxControlVersion`) and `PendingReleases` uses a finite
  lease set. Every accepted branch is guarded by the same state predicate the
  domain enforces, so TLC cannot explore a phantom transition.
- **NIB isolation.** `nib/actor/task` imports only `nib/model` and the standard
  library; no `sofa/internal`, HCL, cty, Git or DAG package is reachable.
