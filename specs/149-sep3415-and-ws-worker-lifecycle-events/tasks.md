# Tasks — Slice 149 (SEP-3415 worker lifecycle events + WS `sofa.worker.events`)

Every phase is Red → Green → Refactor: the test task is executed and observed failing before the
implementation task it covers.

## Phase 1 — Catalogue and ingestor unit tests (Red)

- [x] T001 Add `TestSEP3415WorkerLifecycleCatalogueFiltersAndPoll` asserting the four descriptors'
      `delivery`/`inputSchema` properties and the aggregate `process_id`/`tainted_only`.
- [x] T002 Update the existing `events/list` length assertion from 8 to 12 and the name list.
- [x] T003 Add `TestObserveCapacityIgnoresTaintedFreeSlots` (16 slots, `taints:["maint"]`, depth 2 →
      `queue_blocked`).
- [x] T004 Add the poll-filter test (`sofa.worker.drained` + `tainted_only`, `task_kinds`, `reasons`,
      `target_statuses`, `process_id`).

## Phase 2 — Ingestor implementation (Green)

- [x] T005 Add the four `EventWorker*` name constants.
- [x] T006 Add `ProcessObservation.Taints` and fill it in `capacityFromRegistry`.
- [x] T007 Make `ObserveCapacity` count free slots only for untainted healthy workers.
- [x] T008 Implement `EventIngestor.ObserveWorkerEvent` with deterministic ids and the frozen payloads.
- [x] T009 Extend `matchesEventFilter` with `process_id`, `tainted_only` (`boolArg`) and the per-kind cases.

## Phase 3 — Catalogue implementation (Green)

- [x] T010 Add the four descriptors to `eventsCatalog()` before the aggregate entry.
- [x] T011 Extend the `EventControlAggregate` schema with `process_id` and `tainted_only`.

## Phase 4 — Stream, idempotency and webhook (Red → Green)

- [x] T012 Add the `events/stream` wire test for `sofa.control.event` + `process_id` + `event_names`
      (three causal frames, strictly advancing cursors).
- [x] T013 Add the idempotency assertion: re-feeding identical `(ProcessID, Seq)` grows neither the
      mirror nor a replayed poll page.
- [x] T014 Add `TestSEP3415Webhook_WorkerDrainedSubscriptionReceivesSignedCallback`.
- [x] T015 Implement whatever T012–T014 expose as missing (no webhook dispatcher change expected).

## Phase 5 — WebSocket bridge (Red → Green)

- [x] T016 Add `TestObserveForEventsProjectsWorkerLifecycleEvent` in
      `internal/server/mcp_event_observation_test.go` (including the unknown-kind no-op).
- [x] T017 Add the hub fan-out test: global `?topics=sofa.worker.events` receives `Type == "drained"`,
      `?topics=sofa-events` and `?run_id=run-1` do not.
- [x] T018 Subscribe `registry.DefaultWorkerEventsTopic` on `/pubsub/sofa-worker-events`.
- [x] T019 Add the worker-topic branch to `WSHub.HandlePubSubEvent` and the `observeForEvents` case.
- [x] T020 Keep worker frames non-droppable (`isDroppableStreamingFrame` unchanged) and assert it.

## Phase 6 — Wiring (Green)

- [x] T021 Add the `daprWorkerEventPublisher` adapter and inject `EventPublisher` in `server_cmd.go`.
- [x] T022 Inject the same publisher in `server_integration_test.go`.

## Phase 7 — Verification and artifacts

- [x] T023 `gofmt -s -w internal/mcpserver internal/server internal/cli`.
- [x] T024 `go vet ./...`.
- [x] T025 `go test ./... -count=1`.
- [x] T026 `go run ./scripts/check-go-quality.go`.
- [x] T027 Write `/.sofa/artifacts/summary.md`.
