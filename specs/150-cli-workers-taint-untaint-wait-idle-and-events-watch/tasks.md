# Tasks — Slice 150 (CLI worker taints, zero-race drain wait, worker event watch)

Every phase is Red → Green → Refactor: the failing test is written and executed before the
implementation it covers.

## Phase 1 — Red: CLI taint/drain test matrix

- [x] T001 Update `workersCLIFixture` with `taints` (`["upgrading","canary"]`, `[]`) and
      `last_rejections.tainted`, and assert the new `TAINTS` column (`-` vs `canary,upgrading`) plus
      the `tainted=2` funnel summary.
- [x] T002 Add a fleet fake (GET `/api/v1/workers`, `PUT`/`PATCH .../taints`, `/mcp`
      `events/poll` + `events/stream`) with per-read snapshot control and request recording.
- [x] T003 Add `TestCLIWorkersTaintAndUntaintRESTVerbs`: `PATCH add`, `PATCH add` sorted, `--replace`
      `PUT`, `PATCH remove`, `--all` `PUT []`, `--all` + positional → exit `2`, no tokens and no
      `--all` → exit `2`, invalid token → exit `2` with zero requests.
- [x] T004 Add `TestCLIWorkersWaitIdleSubscribeBeforeSnapshotOrdering` (idle tainted machine → one
      JSON line, exit `0`, no `events/stream` call) and `TestCLIWorkersWaitIdleNotFound` (`1`).
- [x] T005 Add `TestCLIWorkersTaintWaitDrainsOnEvent` (`taint --wait`, `drained` event, exit `0`).
- [x] T006 Add `TestCLIWorkersWaitIdleConcurrentClearAborts` (path A pre-cleared → `3` and
      `--allow-untainted` waits to `0`; path B mid-wait `taints_cleared` → `3`).
- [x] T007 Add `TestCLIWorkersWaitIdleSuspectBusyThenDead` (`SUSPECT` keeps waiting, `drained` with a
      still-busy snapshot keeps waiting, second `drained` settles `0`; `DEAD` → `1`).
- [x] T008 Add `TestCLIWorkersWaitIdleTimeout` (exact `{"process_id":"w1","settled":false,
      "aborted_reason":"timeout"}` + `124`) and the stdin `{"process_id":…}` handoff.
- [x] T009 Add `TestCLIEventsWatchWorkerTaintedOnly` (NDJSON, exit `0`, `arguments.process_id` /
      `arguments.tainted_only`) and accept the four new event names.
- [x] T010 Run `go test ./internal/cli/... -count=1` and confirm the new tests fail for the expected
      reasons (missing commands/flags, wrong header).

## Phase 2 — Green: exit code, REST client, list column

- [x] T011 `command.go`: `ExitTaintsCleared = 3`, `taintsClearedError`, `ExitCode` mapping.
- [x] T012 `client.go`: `putWorkerTaints`, `patchWorkerTaints`, `workerTaintsPath`,
      `normalizeTaintResult` + `workerTaintsResult`, `patchWorkerTaintsBody`.
- [x] T013 `workers_cmd.go`: `Taints` on the list entry, `Tainted` on the funnel entry, `TAINTS` column,
      `workersCmd` short description.

## Phase 3 — Green: taint / untaint / wait-idle

- [x] T014 `taint` + `untaint` subcommands with `spec.NormalizeTaintSet` pre-validation, `--replace`,
      `--json`, mutual-exclusion rules.
- [x] T015 `wait-idle` subcommand with positional/stdin resolution, `--allow-untainted`, `--timeout`.
- [x] T016 Shared drain engine: `fetchWorkersSnapshot` (tail anchor), `classifyWorkerSnapshot`,
      `waitWorkerIdleWithClient`, `workerWaitResult`, `writeWorkerWaitResult`,
      `terminalWorkerWaitError`, `onEvent` / `onProgress` wiring and the timeout JSON-before-`124`
      guarantee.
- [x] T017 `taint --wait` hand-off into the shared drain engine.

## Phase 4 — Green: events watch filters

- [x] T018 Four `sofa.worker.*` constants + `knownEventName`, `--worker` / `--tainted-only` flags and
      `eventSubscription` arguments.

## Phase 5 — Refactor & verify

- [x] T019 Refactor while green; keep `internal/cli` free of `internal/mcpserver` / `internal/actor`
      imports.
- [x] T020 `gofmt -s -w internal/cli`, `go vet ./...`, `go test ./internal/cli/... -count=1`,
      `go test ./... -count=1`, `go run ./scripts/check-go-quality.go`.