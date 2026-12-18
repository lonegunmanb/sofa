# Plan: 213c

## Scope

- Create `internal/actor/run/nib_terminal_ack.go` for terminal adoption orchestration and
  `IssuedAt` / `RESULT_UNKNOWN` / `ReauthorizeSubmit` classification.
- Modify `internal/actor/run/run_actor.go` to wire terminal adoption, rework `Generation + 1`,
  and long-failure recovery.
- Modify `internal/actor/run/work_promotion.go` to support Diverge multi-candidate
  `OwnerRef.SubID` isolation and best-candidate promotion.
- Create `internal/actor/run/nib_terminal_ack_test.go` covering ordering, 7-day arbitration,
  generation bump, and Diverge isolation.

## Design

1. Extend `NibTaskClient` with `AckTaskTerminal` and `ReauthorizeSubmit` as needed; keep the
   bridge thin and pure-DTO.
2. Persist the original submission `IssuedAt` on the node record before submitting; never
   extend it on retries.
3. On terminal adoption, compute whether downstream consumes output artifacts, pin them via a
   sofa-owned pin boundary, persist the adopted terminal state atomically, then ACK.
4. On recovery `NOT_FOUND`, classify by `now - IssuedAt` against
   `task.UnackedTerminalRetention - 2*task.MaxClockSkew`. Expired => `RESULT_UNKNOWN` terminal
   marker with no resubmit; unexpired => `ReauthorizeSubmit` with the original persisted
   issue/deadline metadata.
5. Rework paths advance `Generation` and reset the task identity; Diverge candidates derive
   `SubID = <node>[:candidate]` (or equivalent deterministic candidate suffix) and submit
   independent `TaskSpec`s.

## Verification

- `go test ./internal/actor/run/... -run 'TestNibTerminalAck|TestWorkPromotion'`
- `go run ./scripts/check-go-quality.go`
- Record host-side result in `/.sofa/artifacts/summary.md`.

## Verified nib protocol facts

- `nib` retains an unacknowledged `TerminalReceipt` for `task.UnackedTerminalRetention` (7 days);
  `task.MaxClockSkew` is 30s. A missing task surfaces as `TASK_NOT_FOUND`.
- `task.AckTaskTerminalReq{TaskID, Generation, AckedAt}` is exposed by `nib/client.Client`
  and `nib/server`; ACK rejects generation mismatches and is idempotent/deduped after adoption.
- `nib/client.Client` has no dedicated `ReauthorizeSubmit` method. `SubmitTask` validates a
  fresh `IssuedAt`/`SubmitDeadline` window; sofa's `ReauthorizeSubmit` action is therefore a
  guarded resubmission of the same deterministic `(Owner, Generation)` `TaskSpec` with a new
  submission window only after `GetTask` proves `NOT_FOUND` and the original persisted
  `IssuedAt` is still inside `7d - 2*MaxClockSkew`.
- `internal/actor/gen/merge/domain` already codifies the cutoff as
  `ResultUnknownAt(issuedAt, occurredAt)` and the `RESULT_UNKNOWN:` message prefix.
