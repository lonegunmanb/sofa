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

## 6. Constitution Check

- Spec-first: this spec/plan/tasks precede test edits.
- TDD: parity tests are written before any gap-closure edits.
- Pure core: parity checks use deterministic in-process actors/harnesses.
- No production test backdoors: no `FAKE_*` code paths in production.
- Legacy untouched: zero edits under `internal/legacy/`.
