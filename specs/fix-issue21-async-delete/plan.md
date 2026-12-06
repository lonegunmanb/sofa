# Implementation Plan: Async Run Deletion (`fix-issue21-async-delete`)

## Architecture

```
CLI (sofa delete --no-wait --timeout)
  └─ apiClient.DELETE /api/v1/runs/{id}?no_wait=true  (client timeout override)
       └─ server.handleDeleteRun ─ Backend.DeleteRun(ctx, runID, noWait)
            └─ daprBackend ─ RunActor.DeleteRun(DeleteRunReq{NoWait})
                 ├─ already DELETED → {Deleted:true, DELETED} + unregister delete reminder
                 ├─ NoWait=false    → finishDelete(ctx) synchronously
                 └─ NoWait=true     → persist DELETING + publish DELETING
                                      + register deterministic delete reminder
                                      + go finishDelete(context.WithoutCancel(ctx))
                                      → {Deleted:false, DELETING}
```

`finishDelete` holds the existing cleanup phases (pause nodes, cancel merges, delete managed
branches, blobs, config scope, operator index, worker bundles) behind an `atomic.Bool` in-flight
guard, so the background goroutine and a concurrently firing reminder can never run cleanup twice.

## Changes

### `internal/actor/run/types.go`
- `RunStatusDeleting`.
- `DefaultDeleteReminderName = "run-delete"`, `DefaultDeleteReminderInterval = 30s`.
- `DeleteRunReq.NoWait bool`.
- `ReminderScheduler.EnsureDeleteReminder` / `UnregisterDeleteReminder`; Dapr adapter delegates to
  `RegisterActorReminder` / `UnregisterActorReminder`.

### `internal/actor/run/run_actor.go`
- `RunActor` gains `deleteInFlight atomic.Bool`.
- `ensureDeleteReminder(ctx) error`: arms the delete reminder on
  `protocol.NewStepContext(context.WithoutCancel(ctx), protocol.DefaultFastActorRPCTimeout)`, logs and
  returns failures; `DeleteRun` arms before launching the detached cleanup and degrades the
  acknowledgement with `DeleteRunResp.Warning`.
- `ReminderCall`: recognize the delete reminder; on `!exists` unregister the fired reminder; on
  `DELETING` retry `DeleteRun`, otherwise unregister the delete reminder; treat `DELETING` like a
  terminal/paused state for reconcile/trap reminders.
- `DeleteRun`: idempotent `DELETED` short-circuit, `NoWait` fast path, sync path via `finishDelete`.
- `finishDelete`: extracted existing cleanup with in-flight guard; always unregisters the delete
  reminder on success (plus reconcile and trap-poll reminders).
- Deleting fences in `Reconcile`, `OnNodeEvent`, `StartRun`, `PauseRun`, `ResumeRun`, `RerunNode`,
  `WakeFailedNode`, `SubmitTrapDecision`.

### `internal/server/`
- `Backend.DeleteRun(ctx, runID, noWait bool)`; `handleDeleteRun` parses `no_wait`
  (`true`/`1`); `CachingBackend` forwards and invalidates; `MCPDeleteRun` forwards
  `RunLifecycleQuery.NoWait`.
- `ws_hub.go` invalidates the run-state cache when a raw frame reports `DELETING`/`DELETED`, so
  observation reads the fresh terminal status and `EventIngestor` records the transition.

### `internal/mcpserver/`
- `RunLifecycleQuery.NoWait` and the `delete_run` tool input/argument forwarding.

### `internal/cli/`
- `clientFlags.Timeout time.Duration`; `newAPIClient` overrides the default 30s client timeout.
- `sofa delete` adds `--no-wait` / `--timeout` and appends `?no_wait=true`.

## Testing Strategy (Red → Green → Refactor)

- `internal/actor/run/async_delete_test.go`: async returns `DELETING`, registers the delete
  reminder, publishes `DELETING`, background cleanup completes to `DELETED` and unregisters every
  reminder; sync unregisters a pre-registered delete reminder; reminder retries a failed cleanup;
  reminder self-unregisters when the Run state is gone; deleting fences reject state transitions.
- `internal/server/async_delete_test.go`: query plumbing, MCP `no_wait`, and `DELETING` → `DELETED`
  ingestion with stale-cache invalidation.
- `internal/cli/cli_delete_test.go`: `--no-wait` query, `--timeout` override, and no-flag defaults.

Test-only fakes: `fakeReminderScheduler` implements the two new reminder methods;
`fakeGitAdapter.DeleteRemoteBranch` gains an optional gate/failure counter for deterministic async
ordering; `memBackend.DeleteRun` records `noWait`.

## Verification

```
gofmt -l internal cmd
go vet ./...
go test ./internal/actor/run ./internal/server ./internal/cli ./internal/mcpserver -count=1
go run ./scripts/check-go-quality.go
```
