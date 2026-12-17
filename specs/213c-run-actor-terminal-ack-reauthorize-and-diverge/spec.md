# 213c: RunActor Terminal Ack Reauthorize and Diverge

## Objective

Enforce nib's terminal adoption and generation-isolation protocol on `RunActor`:

1. **Three-step `AckTaskTerminal` order (Iron Rule 6)**: when a terminal result is adopted,
   (a) create sofa-owned `ArtifactPin`s when downstream still consumes output artifacts,
   (b) atomically persist the adopted terminal result in the upper state store, and
   (c) only then call `nib/client.AckTaskTerminal(TaskID, Generation)`.
2. **Seven-day `RESULT_UNKNOWN` arbitration**: when long-failure recovery observes
   `GetTask == NOT_FOUND`, compare the persisted original `IssuedAt` with
   `7d - 2*MaxClockSkew`. Inside the window, safely call `ReauthorizeSubmit`; outside the
   window, deterministically move to `RESULT_UNKNOWN` and never auto-re-execute.
3. **Rework `Generation + 1` and Diverge candidate isolation**: QC/arbitration rework submits a
   new `Task` at `Generation + 1`; Diverge assigns each candidate branch an independent
   `OwnerRef.SubID` and submits independent `TaskSpec`s concurrently, then promotes the best
   candidate.

## Forbidden Areas

- Never invert the `AckTaskTerminal` three-step order.
- Never auto-rerun a task after the 7-day retention window.
- Do not modify `internal/actor/merge/**`, `internal/actor/gen/merge/**`,
  `contracts/actors/merge_spec.go`, or `verification/tla/generated/**`.
- Do not modify `after_chain` slot-holding trap behavior (owned by 213d).
- No test backdoors in production code; honor `.golangci.yml` limits (`funlen <= 80`,
  `gocognit <= 30`) without complexity-bypassing `//nolint`s.

## Acceptance Criteria

1. Unit tests assert by call sequence number that `AckTaskTerminal` is strictly after sofa-owned
   `ArtifactPin` creation and upper state store terminal persistence.
2. With `GetTask == NOT_FOUND` and elapsed time beyond `7d - 2*MaxClockSkew`, the actor records
   `RESULT_UNKNOWN` with zero automatic resubmissions; within the window it invokes
   `ReauthorizeSubmit`.
3. Rework increments `Generation` by one for a fresh `TaskID`; Diverge candidates use distinct
   `OwnerRef.SubID` values and independent `TaskSpec`s.
4. `go test ./internal/actor/run/... -run 'TestNibTerminalAck|TestWorkPromotion'` passes.
5. `go run ./scripts/check-go-quality.go` passes.
