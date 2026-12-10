# Tasks: `173-cli-sofa-runs-ask-streaming-command`

Strict TDD order: failing tests are authored before implementation. All tasks are complete (`[x]`).

## Story 1 - Subscribe-before-send streaming ask (P1)

- [x] T001 Red: create `internal/cli/runs_ask_test.go` with a real `websocket.Accept` mock on
      `/api/v1/ws` plus a POST mock, asserting the exact route
      `run_id=run-1&topics=sofa.node.sidecar`.
- [x] T002 Red: assert zero first-packet loss when the mock emits `sidecar.delta` before the POST
      returns `202`; run `go test ./internal/cli/ -run TestRunsAsk` and confirm the unknown-command
      failure.
- [x] T003 Red: assert `turn_id` filtering drops foreign-turn events and that stdout receives the
      matching deltas.
- [x] T004 Red: assert `sidecar.reasoning_delta` is silent by default and mirrored to stderr under
      `--reasoning`.
- [x] T005 Red: assert `sidecar.turn_completed` backfills a missing suffix from `Text` after a
      dropped delta.
- [x] T006 Red: assert `--json` emits matching `SidecarEvent`s as NDJSON lines only.
- [x] T007 Red: assert `sidecar.turn_failed` and `sidecar.session_closed` exit `1`.
- [x] T008 Green: add the CLI wire mirrors (`sidecarEventsTopic`, `sidecarEvent`,
      `sidecarAskRequest/sidecarAskAccepted`, status/close views) and `newRunsAskCommand`.
- [x] T009 Green: implement dial → buffered reader goroutine → POST → turn-filtered stream loop with
      stderr tool/reasoning rendering and completion suffix backfill.
- [x] T010 Green: implement the single `GET .../sidecar-ask` reconciliation on early WebSocket close.

## Story 2 - Status and close modes (P1)

- [x] T011 Red: assert `--status` GETs `/api/v1/runs/run-1/nodes/worker.build/sidecar-ask` and
      prints the capability/history summary, with `--json` emitting the raw document.
- [x] T012 Red: assert `--close` DELETEs the same path and prints `closed=true|false`.
- [x] T013 Green: implement `runRunsAskStatus` and `runRunsAskClose`.

## Story 3 - Flag validation and exit codes (P1)

- [x] T014 Red: table-driven conflicts (`no question`, `question+--status`, `--status+--close`,
      `--status+--reset`, `--close+--role`, invalid `--role`) exit `2` with no HTTP request.
- [x] T015 Red: assert coded `400`, `404 NODE_NOT_FOUND`, `409 SIDECAR_BUSY`, and
      `422 UNSUPPORTED_CAPABILITY` exit `2` and surface the code; `503` exits `1`.
- [x] T016 Red: assert `--timeout` expiry exits `124`.
- [x] T017 Green: add `usageErrorf`, mutual-exclusion normalization, coded-`APIError` → `*usageError`
      mapping, and deadline → `*timeoutError` mapping.

## Story 4 - Client and mounting (P1)

- [x] T018 Red: assert `APIError.Code` carries the server `{"code": ...}` value through a `--status`
      `404` path.
- [x] T019 Green: add `APIError.Code` and parse `json:"code"` in `decodeHTTPError`.
- [x] T020 Green: mount `newRunsAskCommand(opts)` in `newRunsCommand`.

## Final verification

- [x] T021 `gofmt -l internal/cli` reports no files.
- [x] T022 `go vet ./internal/cli/...` passes.
- [x] T023 `go test ./internal/cli/ -run TestRunsAsk -count=1` passes.
- [x] T024 `go test ./internal/cli/... -count=1` passes.
- [x] T025 `go run ./scripts/check-go-quality.go` passes.
- [x] T026 Write `/.sofa/artifacts/summary.md`.
