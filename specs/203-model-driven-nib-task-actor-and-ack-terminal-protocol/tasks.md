# Tasks - Slice 203

All tasks are complete. Each implementation task is preceded by the test that
drove it.

## Phase 1 - Red tests

- [x] T001 Add failing domain tests for the fixed submit window, duplicate
      submission and pre-submit Cancel/Pause tombstones.
- [x] T002 Add failing domain tests for stale generation/attempt/lease/sequence
      checkpoints and terminal settlements.
- [x] T003 Add failing domain tests for terminal receipt retention across
      `SubmitDeadline` expiry, ACK-idempotence and generation mismatch.
- [x] T004 Add failing domain tests for `DECISION_ANSWERED` no-auto-queue and the
      `(ControlVersion, DecisionID)` resume fence.
- [x] T005 Add failing domain tests for pause convergence, ClosedClaims-only
      release clearing and `ErrOutboxBackpressure`.
- [x] T006 Add failing generated-actor tests for reminder registration failure,
      write-before-save ordering, retained PendingReleases and restart ACK.
- [x] T007 Add failing `actorrt` tests for `BeforeSave` aborts, hook ordering and
      `KeepReminder` hold/unregister behaviour.

## Phase 2 - DTOs and pure domain

- [x] T008 Add Stage 13 timing constants, DTOs, terminal receipt, artifact pin,
      pending release/event types and `ErrOutboxBackpressure` in `nib/actor/task`.
- [x] T009 Add the deep-cloneable `State`, record and tombstone shape in
      `nib/actor/task/domain/state.go`.
- [x] T010 Implement `Submit` with deterministic identity, immutable
      `IssuedAt`/`SubmitDeadline`, clock-skew bounds and tombstone interception.
- [x] T011 Implement `Checkpoint` with the active quadruple fence and monotonic
      `CheckpointSeq`.
- [x] T012 Implement `Complete`/`finalizeTerminal` with pin, receipt, release
      obligation and owner event.
- [x] T013 Implement `SubmitDecision` and the two-key `Resume` fence.
- [x] T014 Implement `Pause`, `Cancel` and `ConfirmRelease` with zero-lease
      convergence and ClosedClaims-only clearing.
- [x] T015 Implement `AckTerminal`, retention `Sweep`, `AppendEvent` and
      `Project`.

## Phase 3 - Runtime write-ahead reminder

- [x] T016 Add `Config.BeforeSave` and `Config.KeepReminder` to
      `nib/actorrt`.
- [x] T017 Run `BeforeSave` inside the turn lock before every `SaveAtomic` and
      abort on error.
- [x] T018 Move empty-queue unregistration inside the turn-lock critical section
      for `FlushHeadOutbox`, `AckOutbox` and fallback drain.
- [x] T019 Materialize staged `PendingEvents` into the durable outbox in the
      same atomic save and enforce the 1024-row cap.

## Phase 4 - Model spec and code generation

- [x] T020 Add `contracts/actors/task_spec.go` with the finite control
      projection, 11 actions, exhaustive outcomes and TLA invariants.
- [x] T021 Pass `sofa-spec-gen --check` for `[SPEC001]`-`[SPEC008]`.
- [x] T022 Generate `nib/actor/gen/task/{domain_iface,task_actor}.gen.go` only
      through `sofa-spec-gen`.
- [x] T023 Add the hand-written `TaskLogic` adapter and `NewTaskActor` host with
      write-ahead registration, outbox materialization and `KeepReminder`.
- [x] T024 Add generated-actor tests proving fail-closed registration, ordering,
      retained obligations, restart read-back and ACK pin release.

## Phase 5 - Formal verification

- [x] T025 Generate `Task.tla` and `Task.cfg` through `sofa-spec-gen`.
- [x] T026 Run TLC over `Task` and fix the control projection until every
      invariant passes.
- [x] T027 Refresh all models in `verification/tla/generated/proofs.lock.json`
      with `--verify --force --update-lock` (Task: 148 distinct states).
- [x] T028 Run `go run ./cmd/sofa-spec-gen --verify --check-lock`.

## Phase 6 - Quality gates

- [x] T029 Run focused `go test` for `nib/actor/task/...`,
      `nib/actor/gen/task/...` and `nib/actorrt/...`.
- [x] T030 Run `go run ./cmd/hookspurity ./nib/...`.
- [x] T031 Run `go run ./cmd/nibboundary ./nib/...`.
- [x] T032 Run `golangci-lint run -c .golangci.yml` with `funlen <= 80`,
      `gocognit <= 30` and no bypassing `//nolint`.
- [x] T033 Run `go run ./scripts/check-go-quality.go`.
- [x] T034 Write the concise implementation summary.

## Phase 7 - QC-001 rework (durable release dispatch)

- [x] T035 Add a failing test proving the terminal-commit turn immediately
      dispatches `PendingReleases` through the registry boundary.
- [x] T036 Add failing tests proving an unconfirmed reply and a transient
      registry error both retain the obligation and the retry reminder.
- [x] T037 Add failing tests proving reminder turns retry outstanding releases
      and activation/restart re-drives a durable release.
- [x] T038 Add the consumer-side `nib/actor/task.ClaimReleaser` boundary, its
      `relay.ActorInvoker`-backed registry adapter (`InvokerClaimReleaser`), and
      inject it through `gen/task.Options`.
- [x] T039 Wire `Config.AfterCommit` to attempt every durable release outside
      the turn lock, clear only on `Closed`, and unregister the reminder in the
      same empty-queue critical section. Add the Dapr `ReminderCall` bridge.
- [x] T040 Re-run focused tests, `hookspurity`, `nibboundary`, touched-package
      `golangci-lint` and `go run ./scripts/check-go-quality.go`.
