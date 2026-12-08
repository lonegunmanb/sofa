# Tasks: `sofa runs wait` Exits on `WAITING_HUMAN` with a Distinct Exit Code (`fix-issue24-runs-wait-waiting-human`)

**Input**: `specs/fix-issue24-runs-wait-waiting-human/{spec.md,plan.md}`

## Phase 1: Tests First (Red Phase — MUST fail before implementation)

- [x] T001 [US1] Add `TestCLIRunsWait_WaitingHumanExitCode3` in `internal/cli/events_cmd_test.go`
      covering a run already `WAITING_HUMAN` at startup: exit code `3`, one-line status-`WAITING_HUMAN`
      JSON on stdout, empty stderr, no stream opened, no-cache snapshots.
- [x] T002 [US1] Add the `--output outputs` subtest proving the parked outputs object is printed and
      the exit code is still `3`.
- [x] T003 [US1] Add the `sofa.run.state_changed` subtest proving the event settles the wait after
      exactly one final no-cache read and that the stream subscribes to `sofa.control.event` with
      both `sofa.run.state_changed` and `sofa.decision.requested` in `event_names`.
- [x] T004 [US1] Add the `sofa.decision.requested` subtest proving the card is reconciled against
      the run projection instead of settling the wait by itself.
- [x] T005 [US1] Add the heartbeat/reconciling snapshot subtest proving a missed event is caught and
      exits `3`.
- [x] T006 [US2] Add `TestCLIRunsWait_IgnoreWaitingHuman` covering startup `WAITING_HUMAN` continuing
      to `SUCCEEDED` (`0`), `WAITING_HUMAN` transitions ignored before a `FAILED` event (`1`), decision
      cards not reconciling under the flag, and `--timeout` still returning `124`.
- [x] T007 Run the focused suite and confirm the new tests fail for the expected reason (`1` /
      "unexpected status WAITING_HUMAN") before the implementation lands.

## Phase 2: Implementation (Green Phase)

- [x] T008 [US1] In `internal/cli/command.go` add `ExitWaitingHuman = 3`, the `waitingHumanError`
      type, the `ExitCode` mapping, and the `cli.Run` stderr suppression for that sentinel.
- [x] T009 [US1] In `internal/cli/events_cmd.go` settle `WAITING_HUMAN` at the initial snapshot
      without opening a stream.
- [x] T010 [US1] Extend `checkSnapshot` and the `onEvent` handler (run-state and decision-card
      events) to settle or reconcile `WAITING_HUMAN`, gated by `ignoreWaitingHuman`.
- [x] T011 [US1] Switch the wait subscription to the `sofa.control.event` aggregate over
      `sofa.run.state_changed` + `sofa.decision.requested` using `eventSubscription`.
- [x] T012 [US1] Add the `run.RunStatusWaitingHuman` branch to `settleRunWait` returning
      `waitingHumanError` after the payload is written.
- [x] T013 [US2] In `internal/cli/ops_cmd.go` add `--ignore-waiting-human` (default `false`) and pass
      it through `runRunsWait`.

## Phase 3: Verification & Docs

- [x] T014 Run `go test ./internal/cli/ -count=1` (full package) and `go run ./scripts/check-go-quality.go`.
- [x] T015 Document the `ExitWaitingHuman = 3` contract and `--ignore-waiting-human` in
      `docs/stage8/121-cli-runs-wait-and-events-watch.md`.