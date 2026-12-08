# Feature Specification: `sofa runs wait` Exits on `WAITING_HUMAN` with a Distinct Exit Code (`fix-issue24-runs-wait-waiting-human`)

**Feature Branch**: `fix-issue24-runs-wait-waiting-human`

**Created**: 2026-12-08

**Status**: Approved

**Input**: GitHub Issue #24; `internal/cli/events_cmd.go`, `internal/cli/command.go`, `internal/cli/ops_cmd.go`, `docs/stage8/121-cli-runs-wait-and-events-watch.md`.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Parked Runs End the Wait with Exit Code 3 (Priority: P1)

A worker pipeline runs `sofa runs wait <run_id>` to block until a run settles. Today a run that
parks on a human decision (`WAITING_HUMAN`) never settles, so the caller blocks until `--timeout`
and cannot tell "needs a human" from "broke".

`sofa runs wait` MUST treat `WAITING_HUMAN` as a distinct, prompt outcome:

- The run's settled `RunDetailResponse` JSON document is written to stdout exactly as in the
  terminal-state path (`--output json` prints the full detail; `--output outputs` prints the run's
  current outputs object).
- The command returns promptly with the dedicated process exit code `ExitWaitingHuman = 3`,
  distinct from `0` success, `1` failure, `2` usage, `124` timeout, and `130` interrupt.
- Exactly one line of JSON is written to stdout and nothing is written to stderr: exit `3` is an
  outcome, not an error line, so `| jq` consumers and `stderr` monitors are unaffected.

`WAITING_HUMAN` is detected through every path that can observe it:

| Path | Trigger |
| :--- | :--- |
| Initial snapshot | `GET /api/v1/runs/{id}` answers `WAITING_HUMAN` before the stream opens. The wait must not open a stream for a transition that already happened. |
| Run projection event | `sofa.run.state_changed` carries `status: "WAITING_HUMAN"`. |
| Decision card event | `sofa.decision.requested` announces a pending card. The card is **not** authoritative, so the wait reconciles the run projection before settling. |
| Reconciling snapshot | A heartbeat, a truncation notice, or the `events/poll` fallback discovers `WAITING_HUMAN` without a matching event. |

The wait observes `sofa.run.state_changed` and `sofa.decision.requested` on one contiguous
`sofa.control.event` aggregate cursor, because the two announcements are not ordered relative to
each other. `sofa.decision.requested` only triggers a snapshot reconcile; the run's own projection
decides whether the wait ends.

### User Story 2 - Opting Back Into Uninterrupted Waiting (Priority: P2)

A caller that wants the previous behavior (block until a terminal state, ignoring human
interventions) passes `--ignore-waiting-human`.

- The flag defaults to `false`.
- With the flag set, `WAITING_HUMAN` at startup, in a `sofa.run.state_changed` event, or in a
  reconciling snapshot does not settle the wait; `sofa.decision.requested` does not even trigger a
  reconcile.
- The wait still ends with `SUCCEEDED` (`0`), `FAILED` (`1`), `DELETED` (`1`), `--timeout` (`124`),
  or interrupt (`130`), exactly as today.

### Edge Cases

- A run parked in `WAITING_HUMAN` that is then deleted resolves as `DELETED` (`1`), matching the
  terminal-state contract; `WAITING_HUMAN` never masks a later terminal status.
- A terminal event that races ahead of the final read still wins: if the final `no-cache` read
  reports `SUCCEEDED`, the wait exits `0` even though `WAITING_HUMAN` had been observed.
- A deadline that expires while resolving a `WAITING_HUMAN` outcome still returns `124`.
- A `WAITING_HUMAN` run with `--ignore-waiting-human` and no further progress returns `124` on
  timeout (or keeps waiting when no `--timeout` was given).

## Requirements *(mandatory)*

- **FR-001**: `internal/cli/command.go` MUST define `ExitWaitingHuman = 3` and map a dedicated
  `waitingHumanError` to it in `ExitCode`.
- **FR-002**: `cli.Run` MUST NOT write `waitingHumanError` to stderr; the snapshot on stdout and the
  exit code are the entire contract.
- **FR-003**: `runRunsWait` MUST settle on `WAITING_HUMAN` discovered at the initial snapshot
  (without opening a stream), in a `sofa.run.state_changed` event (followed by exactly one final
  `no-cache` read), via `sofa.decision.requested` (reconciled against the run projection), and via
  any reconciling snapshot read (heartbeat, truncation, poll fallback).
- **FR-004**: `internal/cli/ops_cmd.go` MUST expose `--ignore-waiting-human` (default `false`) and
  pass it to `runRunsWait`.
- **FR-005**: All existing exit-code behavior (`0`, `1`, `2`, `124`, `130`), the
  Subscribe-Before-Snapshot ordering, `Cache-Control: no-cache` snapshots, and single-line stdout
  JSON MUST be preserved.

## Validation

- `go test ./internal/cli/ -run 'TestCLIRunsWait' -count=1`
- `go run ./scripts/check-go-quality.go`