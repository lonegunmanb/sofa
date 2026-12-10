# Tasks — Slice 161: `runner.StatusPaused`, `PauseRequested` plumbing, and daemon `pause_node` RPC

**Blueprint**: `docs/stage10/161-runner-paused-outcome-and-daemon-pause-node-rpc.md`
**Spec**: `specs/161-runner-paused-outcome-and-daemon-pause-node-rpc/spec.md`
**Plan**: `specs/161-runner-paused-outcome-and-daemon-pause-node-rpc/plan.md`

## Phase 1 — US2: daemon `pause_node` RPC

- [x] T001 [P] Red: `pause_node_test.go` — `TestWorkerDaemon_PauseNodeSetsFlagWithoutCancelling`
- [x] T002 [P] Red: `pause_node_test.go` — `TestWorkerDaemon_PauseNodeUnknownTaskIsNotAnError`
- [x] T003 [P] Red: `pause_node_test.go` — `TestWorkerDaemon_PauseNodeIsEpochFenced`
- [x] T004 [P] Red: `pause_node_test.go` — `TestWorkerDaemon_PauseNodeIsIdempotent`
- [x] T005 [P] Red: `pause_node_test.go` — `TestWorkerDaemon_PauseNodeValidatesPayload`
- [x] T006 Green: `daemon.go` — `PauseNodeRequest/Response`, `activeTask.pauseRequested`, route, `handlePauseNodeInvocation`
- [x] T007 Green: `daemon.go` — `runNodeTask` `pauseFlag` parameter and `PauseRequested: pauseFlag.Load`

## Phase 2 — US1: runner paused outcome

- [x] T008 [P] Red: `pause_outcome_test.go` — `TestWorkerRunner_PausedOutcomeMapsToStatusPaused`
- [x] T009 [P] Red: `pause_outcome_test.go` — `TestWorkerRunner_PauseRequestedNotWiredIntoQC`
- [x] T010 Green: `types.go` — `StatusPaused`, `NodeExecutionRequest.PauseRequested func() bool \`json:"-"\``
- [x] T011 Green: `worker_runner.go` — Work config `PauseRequested` and `case session.OutcomePaused`

## Phase 3 — US3: dispatcher boundary and test doubles

- [x] T012 Green: `internal/actor/node/types.go` — `WorkerDispatcher.PauseNode`
- [x] T013 Green: `internal/actor/node/actor.go` — `daprWorkerDispatcher.PauseNode`
- [x] T014 Green: `internal/actor/node/node_test.go` — `pauseNodeCall`, `pauseCalls`, `PauseNode`
- [x] T015 Green: `internal/actor/run/real_node_wakeup_test.go` — `noopNodeWorkerDispatcher.PauseNode`

## Phase 4 — Verification and artifacts

- [x] T016 `gofmt -l internal/worker internal/actor/node internal/actor/run` reports nothing
- [x] T017 `go vet ./...` clean
- [x] T018 `go test ./internal/worker/... ./internal/actor/node/... ./internal/actor/run/... -count=1` green
- [x] T019 `go test ./... -count=1` green
- [x] T020 `go run ./scripts/check-go-quality.go` passes
- [x] T021 Forbidden-area diff check (`contracts/actors`, `internal/actor/gen/{merge,registry}`, `verification/tla`, `wontonsched`) empty
- [x] T022 Write `/.sofa/artifacts/summary.md`
