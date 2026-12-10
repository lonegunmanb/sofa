# Plan — Slice 162: `NodeActor` cooperative pause state machine (`PausePending`, `Force`, `StatusPaused`)

## Approach

1. **Types (`internal/actor/node/types.go`)**
   - `PauseNodeReq` becomes `{Reason, Force}` with `force` tagged `omitempty`; delete `Mode`.
   - `PauseNodeResp` appends `PausePending bool`.
   - `GetNodeStateResp` deliberately unchanged (blueprint §3.5).

2. **Persisted state (`internal/actor/node/actor.go`)**
   - `persistedNodeState.PausePending` right after `ManualPaused`; `clone()` copies by value.

3. **`PauseNode` rewrite**
   - Terminal status: identical to today (ManualPaused=true, save, `Paused=true`).
   - `Force`: today's `immediate` branch verbatim, plus `PausePending=false` and
     `ManualPaused=true`.
   - Non-forced `QUEUED_SLOT`/`PENDING`: today's `planned` branch, plus `ManualPaused=true`.
   - Non-forced `RUNNING`: only `PausePending=true` (status and `ManualPaused` untouched);
     remember `WorkerAppID` + the locked `CurrentEpoch` and send
     `dispatcher.PauseNode(...)` after unlocking. `Paused=false`.
   - Any other status: only `ManualPaused=true`, `Paused=true`.
   - Side-effect order preserved and the pause RPC appended last, errors ignored.

4. **`ReportNodeOutcome`**
   - Early guard after the `Aborted` return: `StatusPaused` while not `RUNNING` saves the
     (lease-cleared) state, releases the lease, returns `Accepted=false` without an event.
   - New `case runner.StatusPaused`; `PausePending=false` added to every other branch.
   - Arbitration-directive clearing condition extended with `StatusPaused`.

5. **Lifecycle**
   - `OnWorkerDead`: a `PausePending` node becomes `PAUSED`/`ManualPaused` at `epoch+1` with a
     `PAUSED` event; no requeue, no dispatch, lease released.
   - `PausePending=false` next to every `ManualPaused=false` (8 sites: `StartOrResume`,
     `OnWorkerDead` already handled, `AdvanceForRework`, `ResetForRerun`, `ReportNodeOutcome`
     succeeded/fallback, `SubmitDecision` auto-resume, `prepareHumanWakeLocked`).

6. **Dispatch-race guards (D16)**
   - New private `pauseNodeFromPendingLocked` helper: status `PAUSED`, `ManualPaused=true`,
     `PausePending=false`, lease cleared, `PAUSED` event upserted (no epoch bump).
   - `enterQueuedSlot`: matching-epoch `PausePending` short-circuits before the cancel guard,
     saves, releases the pending claim and delivers the event without registering a reminder.
   - `dispatchCurrentEpoch` entry guard and re-lock guard do the same; the re-lock guard releases
     the grant that was just claimed. Neither calls `AbortNode`.

7. **`run_actor.go` compile adaptations**
   - `PauseRun`: `mode` remains a run-level variable until `163`;
     `&node.PauseNodeReq{Force: mode == "immediate", Reason: req.Reason}`.
   - `DeleteRun`: `Force: true, Reason: "delete_run"`.

8. **Tests written first (Red)** — `internal/actor/node/pause_cooperative_test.go`
   - The blueprint's 16 tests; persisted `pause_pending` is observed through the committed state
     JSON because `GetNodeStateResp` intentionally does not expose it.
   - Two new test-double capabilities in `node_test.go`: `fakeWorkerDispatcher.startEntered` /
     `startRelease` (block inside `StartNode` so a pause can be injected mid-dispatch) and
     `fakeSlotManager.claimHook` (inject a pause between claim and re-lock).

9. **Existing tests migrated** — all `node.PauseNodeReq{Mode: ...}` literals in
   `node_test.go`, `branch_local_fence_test.go`, `run/real_node_wakeup_test.go` become
   `Force: true` (immediate) or drop the field (planned); `run/run_test.go`'s
   `fakeNodeController.PauseNode` reads `req.Force` and mirrors the cooperative contract.

## Files

| Action | Path |
| --- | --- |
| Modify | `internal/actor/node/types.go` |
| Modify | `internal/actor/node/actor.go` |
| Modify | `internal/actor/run/run_actor.go` |
| Modify | `internal/actor/node/node_test.go` |
| Modify | `internal/actor/node/branch_local_fence_test.go` |
| Modify | `internal/actor/run/real_node_wakeup_test.go` |
| Modify | `internal/actor/run/run_test.go` |
| Create | `internal/actor/node/pause_cooperative_test.go` |
| Create | `specs/162-node-actor-cooperative-pause-state-machine/{spec,plan,tasks}.md` |

## Design decisions honoured

- D6: `ReportNodeOutcome` handles `runner.StatusPaused` before `default` can fail the node.
- D7: `RUNNING` + `PausePending` keeps `ManualPaused=false`, so checkpointing, blob minting,
  interjections and `OnWorkerDead` stay open until the hand-in.
- D8: `Force=true` reproduces the old `immediate` path; `DeleteRun` passes `Force: true`.
- D9: no reminder is added to `NodeActor`.
- D16: `PausePending` survives the `QUEUED_SLOT` fallback race and converts to `PAUSED`.
- §6 red lines: no Actor/TLA/wontonsched surface changes.

## Verification

- `gofmt -l internal/actor/node internal/actor/run` (empty)
- `go vet ./...`
- `go test ./internal/actor/node/... ./internal/actor/run/... -count=1`
- `go test ./... -count=1`
- `go run ./scripts/check-go-quality.go`
- Forbidden-area diff check (`contracts/actors`, `internal/actor/gen/{merge,registry}`,
  `verification/tla`, `wontonsched`) must be empty
