# Spec: Slice 121 — CLI `sofa runs wait` and `sofa events watch`

**Feature**: `specs/121-cli-runs-wait-and-events-watch/`
**Blueprint**: `docs/stage8/121-cli-runs-wait-and-events-watch.md`
**Design**: `docs/stage8/mcp-and-sep3415-events-design.md` §5
**Depends on**: slice `118` (SEP-3415 `events/poll` + `events/stream`) and slice `115b`
(`Cache-Control: no-cache` run snapshot passthrough).

## 1. Problem statement

Shell scripts, CI jobs and Unix pipelines need to block on a Run without busy-polling REST and
without racing the server's two-second `CachingBackend` window. Slice 121 adds two pipe-friendly CLI
commands that reuse the single-subscription SEP-3415 client:

- `sofa runs wait [run_id]` — block until one Run reaches a terminal state, then print one compact
  JSON line and exit `0` (`SUCCEEDED`), `1` (`FAILED` / deleted) or `124` (timeout).
- `sofa events watch` — follow the dedicated `sofa.control.event` aggregate stream as NDJSON, each
  line carrying its own cursor, with `--once` / `--count` for trigger scripts.

Both commands write only compact JSON to `stdout`; diagnostics and the terminal error go to
`stderr` exactly once through the normal `cli.Run` path.

## 2. User stories

- **US1 — No-cache linearizable wait**: as a pipeline author, `echo '{"run_id":"r1"}' | sofa runs
  wait --output outputs` returns the final outputs immediately even when the server cache still holds
  an older `RUNNING` projection, because the snapshot is requested with `Cache-Control: no-cache`.
- **US2 — Semantic exit codes**: as a script author, I branch on `0` (success), `1` (failed /
  deleted / unknown run) and `124` (timeout) without parsing JSON.
- **US3 — Cursor-resilient event trigger**: as an operator, `sofa events watch --event
  sofa.run.state_changed --target-state FAILED --once` prints one NDJSON event with a cursor and
  exits `0`, surviving a mid-stream disconnect by reconnecting from the last cursor.

## 3. Functional requirements

- **FR-001** `internal/cli/command.go` defines `ExitTimeout = 124`.
- **FR-002** `internal/cli/command.go` defines `type timeoutError struct { err error }` and
  `ExitCode` maps it to `ExitTimeout`; `usageError` still maps to `ExitUsage`, and `Run` still maps
  a caller-cancelled context (`context.Canceled`) to `ExitInterrupt = 130` first.
- **FR-003** `sofa runs wait [run_id]` is mounted under `sofa runs` and reuses `bindClientFlags`
  (`--server` / `SOFA_SERVER_ADDR`, `--token` / `SOFA_API_TOKEN`).
- **FR-004** When `run_id` is omitted or `-`, `runs wait` reads the first non-empty line of `stdin`
  and accepts either a bare id or `{"run_id":"..."}`.
- **FR-005** `runs wait` supports `--output json|outputs` (default `json`), `--reveal-sensitive`
  (only forwarded as `?reveal_sensitive=true` on the human-issued REST snapshot) and
  `--timeout <duration>`.
- **FR-006** Subscribe-Before-Snapshot: before any snapshot, the command calls `/mcp`
  `events/poll` with `name = "sofa.run.state_changed"`, `arguments = {"run_id": id}` and
  `cursor: null` to anchor the current tail cursor.
- **FR-007** The startup snapshot is `GET /api/v1/runs/{run_id}` with `Cache-Control: no-cache`. A
  `404` at startup means the id never existed: nothing is written to `stdout` and the command exits
  `1`.
- **FR-008** An already-terminal startup snapshot (`SUCCEEDED` / `FAILED` / `DELETED`) is settled
  without opening a stream.
- **FR-009** Otherwise the command opens `events/stream` from the anchored cursor. On heartbeat or
  `truncated: true` it re-reads the `no-cache` snapshot. On disconnect it reconnects from the last
  cursor, falling back to `events/poll` when the stream is unavailable. A terminal
  `sofa.run.state_changed` event settles the wait immediately: the final `no-cache` snapshot supplies
  the printed `Outputs`, and if that read is unexpectedly non-terminal the event's own status is
  retained instead of waiting forever.
- **FR-010** A mid-wait snapshot `404` means the Run was deleted while waiting; that is reported as
  status `DELETED`.
- **FR-011** Output is exactly one compact JSON line on `stdout`: the full `RunDetailResponse` for
  `--output json`, or the outputs object for `--output outputs` (a deleted run prints `{}`).
- **FR-012** Exit codes: `SUCCEEDED` → `0`; `FAILED` / `DELETED` → `1` (JSON first, then one
  `stderr` error through `cli.Run`); usage errors → `2`; timeout → `124`; `SIGINT` → `130`.
- **FR-013** `sofa events` is mounted at the task root with a `watch` subcommand and reuses
  `bindClientFlags`.
- **FR-014** `events watch` supports `--event` (repeatable or comma-separated), `--namespace`,
  `--run`, `--target-state`, `--cursor`, `--once`, `--count`, `--timeout`.
- **FR-015** Every `--event` name is validated before any network call against the seven SEP-3415
  names; an unknown name returns `&usageError{...}` → exit `2` with empty `stdout`.
- **FR-016** A single fine-grained `--event` with no `--target-state` subscribes directly to that
  name. The default, multiple names, or a target-state combination subscribes to the aggregate
  `sofa.control.event` with an `event_names` filter, so one stream keeps one contiguous cursor.
- **FR-017** Each matched event is written immediately as one compact NDJSON line
  `{eventId, name, timestamp, cursor, data}`; no diagnostic, retry or heartbeat text reaches
  `stdout`.
- **FR-018** `--once` equals `--count 1`. Reaching the requested count exits `0`; exhausting
  `--timeout` first exits `124`.

## 4. Out of scope

- Any Stage 7 Track A (`082`–`093`) IM gateway type, actor or design. This slice has zero imports or
  references to it.
- Webhook subscriptions (`119`) and the `sofa mcp stdio` bridge (`120`).
- Server-side changes: `/mcp` events and the `no-cache` REST passthrough already exist.

## 5. Success criteria

- `go test ./internal/cli/ -count=1` passes the three named RED-first tests.
- `go run ./scripts/check-go-quality.go` passes (`gofmt`, `go vet ./...`, `go test ./... -count=1`).
- Existing commands, exit codes and output formats are unchanged.
