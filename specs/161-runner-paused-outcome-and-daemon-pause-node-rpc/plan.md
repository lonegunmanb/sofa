# Plan — Slice 161: `runner.StatusPaused`, `PauseRequested` plumbing, and daemon `pause_node` RPC

## Approach

1. **Runner types (`internal/worker/runner/types.go`)**
   - `StatusPaused OutcomeStatus = "paused"` next to `StatusWaitingHuman`.
   - `NodeExecutionRequest.PauseRequested func() bool \`json:"-"\`` appended at the end of the
     struct; the JSON tag keeps the function field out of every serialized request.

2. **Runner mapping (`internal/worker/runner/worker_runner.go`)**
   - The Work `session.WorkSessionConfig` literal gains `PauseRequested: p.Req.PauseRequested`
     (Work phase only; QC/negotiation/arbitration literals untouched).
   - New `case session.OutcomePaused:` in the Work-result switch: persist the QC ledger (error
     checked, failure maps to `StatusFailed` + error) and return
     `NodeOutcome{Status: StatusPaused}, nil`. No second `saveCheckpoint`: the `sofa_pause` handler
     already persisted through `OnCheckpointRequested`.

3. **Daemon RPC (`internal/worker/daemon/daemon.go`)**
   - `PauseNodeRequest` / `PauseNodeResponse` next to the abort types with the verbatim JSON tags.
   - `activeTask.pauseRequested *atomic.Bool`; initialized only in `handleStartNodeInvocation`
     (node tasks), left nil for merge tasks.
   - `runNodeTask` gains `pauseFlag *atomic.Bool` after `abortedFlag` and sets
     `PauseRequested: pauseFlag.Load` (method value) on the `runner.NodeExecutionRequest`.
   - `handlePauseNodeInvocation` validates like the abort handler, looks up
     `nodeTaskKey(RunID, NodeAddr, Epoch)` under `d.mu`, stores `true` into the flag, and returns
     `Accepted=true`; a miss returns `Accepted=false` without error. It never cancels, never marks
     aborted and never deletes the task.
   - `RegisterHandlers` route table and its doc comment gain `pause_node`.

4. **Dispatcher boundary (`internal/actor/node`)**
   - `WorkerDispatcher.PauseNode` interface method.
   - `daprWorkerDispatcher.PauseNode` copied from `AbortNode` with the pause types, method literal
     and error strings.

5. **Test doubles**
   - `fakeWorkerDispatcher` gains `pauseCalls []pauseNodeCall` + locked append.
   - `noopNodeWorkerDispatcher` gains a no-op `PauseNode`.

6. **Tests written first (Red)**
   - `internal/worker/daemon/pause_node_test.go`: flag set without cancellation, unknown task,
     epoch fencing, idempotency, payload validation.
   - `internal/worker/runner/pause_outcome_test.go`: paused outcome maps to `StatusPaused` with
     exactly one persisted checkpoint and a nil decision request; QC ignores `PauseRequested`.
   - Reuses the existing `fakeService` / `invokeFakeHandler` / `funcNodeExecutor` /
     `fakeNodeReporter` daemon fixtures and the `scriptedSessionLauncher` / `scriptedOpener` /
     `scriptedSession` / `mockSandboxEngine` runner fixtures. A `countingNodeControlPlane` wrapper
     counts `BeginCheckpoint` calls to prove the pause path saves exactly once.

## Files

| Action | Path |
| --- | --- |
| Modify | `internal/worker/runner/types.go` |
| Modify | `internal/worker/runner/worker_runner.go` |
| Modify | `internal/worker/daemon/daemon.go` |
| Modify | `internal/actor/node/types.go` |
| Modify | `internal/actor/node/actor.go` |
| Modify | `internal/actor/node/node_test.go` |
| Modify | `internal/actor/run/real_node_wakeup_test.go` |
| Create | `internal/worker/daemon/pause_node_test.go` |
| Create | `internal/worker/runner/pause_outcome_test.go` |
| Create | `specs/161-runner-paused-outcome-and-daemon-pause-node-rpc/{spec,plan,tasks}.md` |

## Design decisions honoured

- D4: `PauseRequested` reaches the Work phase only.
- D5: dedicated `pause_node` Dapr method with epoch-fenced `Accepted` semantics and a per-task
  `*atomic.Bool`; no reuse of `AbortNode`.
- D6: `runner.StatusPaused` mirrors `session.OutcomePaused` so `NodeActor.ReportNodeOutcome`
  (slice `162`) can branch on it.
- §6 red lines: no Actor/TLA/wontonsched changes in this slice.

## Verification

- `gofmt -l internal/worker internal/actor/node internal/actor/run` (empty)
- `go vet ./...`
- `go test ./internal/worker/... ./internal/actor/node/... ./internal/actor/run/... -count=1`
- `go test ./... -count=1`
- `go run ./scripts/check-go-quality.go`
- Forbidden-area diff check (`contracts/actors`, `internal/actor/gen/{merge,registry}`,
  `verification/tla`, `wontonsched`) must be empty
