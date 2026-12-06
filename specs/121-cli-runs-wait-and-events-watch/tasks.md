# Tasks: Slice 121 — CLI `sofa runs wait` and `sofa events watch`

**Feature**: `specs/121-cli-runs-wait-and-events-watch/`
**Blueprint**: `docs/stage8/121-cli-runs-wait-and-events-watch.md`
**TDD order**: every RED task precedes its implementation task.

Legend: `[x]` done in this workspace. The host captures the workspace; no git command was run by the
agent.

## Phase 1 — Spec-first artifacts

- [x] T001 Author `spec.md` (problem statement, US1–US3, FR-001..FR-018, out of scope without any
      `082`–`093` IM artefact, success criteria).
- [x] T002 Author `plan.md` (Constitution Check, exact file table, data flow, decisions D1–D6, empty
      Complexity Tracking).
- [x] T003 Author `research.md` (R1–R10: wire shapes, cursor anchoring, no-cache passthrough,
      transport split, exit-code mapping).
- [x] T004 Author `data-model.md` (CLI errors, wire types, snapshots, NDJSON lines, exit contract).
- [x] T005 Author `contracts/cli-event-pipeline.md` (wait protocol, watch flags, error matrix).
- [x] T006 Author `quickstart.md`.
- [x] T007 Author `tasks.md` (this file).

## Phase 2 — RED

- [x] T008 Add `TestCLIRunsWait_NoCacheLinearizabilityStdinAndDeletedSemantics` to
      `internal/cli/events_cmd_test.go`: `echo '{"run_id":"r1"}' | sofa runs wait --output outputs`
      settles a cache-stale `RUNNING` projection into one line of `outputs` JSON with exit `0` and a
      `no-cache` header on **every** snapshot; an unknown run exits `1` with empty `stdout`; a run
      deleted mid-wait exits `1`, prints `{"status":"DELETED"}`, and writes `stderr` exactly once.
- [x] T009 Add `TestCLIRunsWait_DisconnectRecoversViaCursorAndTimeoutReturns124`: the fake stream
      drops after `v1:ep:6`, the reconnect must carry `cursor: v1:ep:6` and settle on the terminal
      event in the disconnect window (exit `0`); `--timeout 40ms` on an unfinished run returns `124`.
- [x] T010 Add `TestCLIEventsWatch_UmbrellaCursorOnceOnFailureAndInvalidEventExit2`:
      `--event sofa.run.state_changed --target-state FAILED --once` subscribes to
      `sofa.control.event` with `event_names` + `target_states`, prints one NDJSON line carrying its
      `cursor`, exits `0`; `--event sofa.bad.name` exits `2` with empty `stdout` and zero network
      calls.
- [x] T011 Run the focused RED command and record the failure evidence.

RED evidence (captured before the implementation landed, T011):

```
$ go test ./internal/cli/ -count=1 -run 'TestCLIRunsWait|TestCLIEventsWatch'
--- FAIL: TestCLIRunsWait_NoCacheLinearizabilityStdinAndDeletedSemantics
    Error: unknown command "wait" for "sofa runs"
    Error: unknown flag: --output
--- FAIL: TestCLIRunsWait_DisconnectRecoversViaCursorAndTimeoutReturns124
    Error: unknown command "wait" for "sofa runs"
--- FAIL: TestCLIEventsWatch_UmbrellaCursorOnceOnFailureAndInvalidEventExit2
    Error: unknown command "events" for "sofa"
    expected 2, actual 1 (invalid --event fell through to the generic failure path)
FAIL
```

## Phase 3 — GREEN

- [x] T012 Create `internal/cli/events_cmd.go`: SEP-3415 event names, `pollResult` /
      `eventOccurrence` wire types, and an `eventStreamClient` over `POST /mcp` JSON-RPC with a
      zero-timeout `http.Client` for SSE.
- [x] T013 Implement `poll` / `tail` / `openStream` / `streamOnce` / `pollOnce` / `consume`: stream
      first, reconnect from the last cursor on clean close, fall back to `events/poll` when the
      stream is unavailable, and surface heartbeat / `truncated` through `eventHandlers.onProgress`.
- [x] T014 Implement `fetchRunSnapshot` (mandatory `Cache-Control: no-cache`, optional
      `reveal_sensitive=true`), `resolveWaitRunID` (positional, `-`, stdin first non-empty line,
      `{"run_id": ...}` JSON) and `runRunsWait` implementing the four-step
      subscribe → snapshot → stream → settle protocol with `--timeout` mapping to `timeoutError`.
- [x] T015 Implement `settleRunWait`: exactly one compact JSON line on `stdout` (`RunDetailResponse`
      for `json`, the outputs object — `{}` for a deleted run — for `outputs`), then `nil` for
      `SUCCEEDED` and a single error for `FAILED` / `DELETED`.
- [x] T016 Implement `newEventsCommand` (`events` + `watch`) with `--event` (repeatable or
      comma-separated), `--namespace`, `--run`, `--target-state`, `--cursor`, `--once`, `--count`,
      `--timeout`, `normalizeEventNames` (unknown name → `&usageError{}`) and `eventSubscription`
      (single fine-grained name alone, otherwise `sofa.control.event` + `event_names`).
- [x] T017 Implement `runEventsWatch`: NDJSON `{eventId,name,timestamp,cursor,data}` per event,
      `--once`/`--count` exit `0` after the last requested event, `--timeout` → `timeoutError`.
- [x] T018 Wire `internal/cli/command.go`: `ExitTimeout = 124`, `timeoutError`
      (`Error()`/`Unwrap()`), the `ExitCode` mapping (after the `usageError` → `2` branch), and mount
      `newEventsCommand(opts)` at the command root.
- [x] T019 Wire `internal/cli/ops_cmd.go`: `wait` subcommand on `newRunsCommand` with `--output`,
      `--reveal-sensitive`, `--timeout` and client flags, delegating to `runRunsWait`.
- [x] T020 Run the focused GREEN command: `go test ./internal/cli/ -count=1 -run
      'TestCLIRunsWait|TestCLIEventsWatch'` → `ok github.com/lonegunmanb/sofa/internal/cli`.

GREEN evidence (T020):

```
$ go test ./internal/cli/ -count=1 -run 'TestCLIRunsWait|TestCLIEventsWatch'
ok  	github.com/lonegunmanb/sofa/internal/cli	2.018s
```

## Phase 4 — Refactor & hardening

- [x] T021 Refine the settle semantics: a terminal event ends the wait immediately and the final
      `no-cache` snapshot supplies the outputs, so a cache-stale projection cannot hang a settled run
      while `Outputs` stay complete (FR-009, plan D4).
- [x] T022 Keep `stdout` pure: retries, reconnects, heartbeats, poll fallbacks and snapshot
      corroboration never write to `stdout`; `FAILED` / `DELETED` print JSON once and let `cli.Run`
      write the error once to `stderr`.
- [x] T023 Remove unused test imports and leftover import guards from `events_cmd_test.go`.

## Phase 5 — Verification

- [x] T024 `gofmt -l internal/cli` is empty.
- [x] T025 `go run ./scripts/check-go-quality.go` exits `0` (gofmt + `go vet ./...` +
      `go test ./... -count=1`, including `internal/cli`).
- [x] T026 Confirm no `082`–`093` IM type, actor or design is imported, referenced or depended on.
- [x] T027 Write the change summary to `/.sofa/artifacts/summary.md`.

## Phase 6 — QC round 1 repair (protocol correctness)

- [x] T028 RED: fake `/mcp` records ordered `(kind, id, params, headers, query)` observations and
      serves wire-faithful SSE frames, HTTP 200 JSON-RPC refusals, and abrupt hijacked disconnects;
      the new subtests fail against the pre-repair client (QC-001..QC-007).
- [x] T029 Seed every `eventStreamClient` with its own 62-bit random JSON-RPC request-id start so two
      sessionless CLI invocations cannot collide on the `(session="", requestID)` stream admission key
      (QC-001).
- [x] T030 Classify a non-SSE `events/stream` response: decode the HTTP 200 JSON-RPC error, treat
      `-32602`/`-32020` as permanent (fail fast, no polling) and every other refusal as a recoverable
      transport failure that switches to `events/poll` instead of looping (QC-001).
- [x] T031 Adopt the cursor returned by `streamOnce` before any decision, so an abrupt disconnect
      resumes the poll fallback from the last delivered event; propagate `handlerError` separately
      so a handler failure is never retried or downgraded (QC-002).
- [x] T032 Page the poll fallback one event at a time (`maxEvents=1`) so the only cursor a client can
      print is the cursor of the single event it just emitted, and drain `hasMore` pages immediately
      (QC-003).
- [x] T033 Issue exactly one final `no-cache` GET after a terminal event, keep the observed event
      status when that response is not yet terminal, and route its deadline through `timeoutError`
      so the process exits `124` (QC-004).
- [x] T034 Print the blueprint's compact deletion document: `{"run_id":"<id>","status":"DELETED"}`
      for `--output json` and exactly `{}` for `--output outputs` (QC-005).
- [x] T035 Reject explicitly empty `--event`/`--target-state` selections with `exit 2` before any
      network call, while an absent flag keeps the unfiltered aggregate subscription (QC-006).
- [x] T036 GREEN: cover every pipeline invariant — poll-before-GET ordering, `cursor: null` tail
      anchor, no stream for a pre-settled run, heartbeat-only reconciliation, `truncated:true`
      reconciliation, final `no-cache` GET with outputs, `reveal_sensitive` confined to REST,
      poll fallback with delivery, watch resume/`--count`/`--timeout`, FAILED `1`, cancelled `130`
      and unique concurrent stream ids (QC-007).
- [x] T037 `gofmt -l internal/cli` is empty, `go test ./internal/cli/ -race` passes, and
      `go run ./scripts/check-go-quality.go` exits `0`.
- [x] T038 Update `/.sofa/artifacts/summary.md` with the QC repair results.
