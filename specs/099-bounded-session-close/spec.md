# Feature 099 — Bounded Session Close (`bugfix-harness-c-bounded-session-close`)

**Slice key**: `bugfix-harness-c-bounded-session-close`
**Parent bugfix**: `bugfix-harness-observability-and-hang-prevention` (Stage 5 P0), subtask **C**
**Status**: Implemented

## Context

In real bootstrap runs, `sofa-harness-copilot` (Work phase teardown) and `sofa-harness-agy` (QC phase)
hung for 14–17 minutes with no logs and no progress. Root cause: after `RunTurn` has already produced
its final result, the host's teardown path calls

```go
_ = sess.Close(context.Background())   // internal/session/runner.go:155 and :259
```

with **no deadline**. If the harness plugin never acknowledges the gRPC `CloseSession` RPC, the host
blocks forever inside the deferred `Close`. Because the block happens inside the deferred call, control
never returns to `WorkerRunner`, and the outer `handle.Close()` (`pluginClient.Kill()`) — the only
mechanism that unconditionally reaps the plugin process tree — is **unreachable**.

The same defect exists inside the `copilot` plugin: `cleanupManagedSession` calls
`cur.Disconnect()` and `managed.client.Stop()` with no timeout (`server.go:738-759`). On Windows,
`copilot-runtime.exe` can keep a pipe open, so `Stop()` never returns and the `CloseSession` RPC
deadlocks.

Passing a `context.Context` alone is **not** sufficient: a blocking gRPC client, an uncooperative
SDK, or a mock session may ignore `ctx.Done()` entirely. The only reliable guard is to run the close
in a goroutine and have the caller `select` on completion vs. a deadline, then abandon the goroutine.

## User Stories

### US-1 — Work phase always returns its result (P0)

As an operator running a Work session, when the harness plugin hangs during session teardown, the
host must still return the already-computed `WorkResult` (session ID, outcome, diaries, quota) rather
than hanging, and must surface a warning event so the stall is observable and auditable.

### US-2 — QC phase always returns its verdict (P0)

As an operator running a QC audit, when the plugin hangs during teardown, the host must still return
the `QCVerdict` and issue a warning event.

### US-3 — Copilot plugin `CloseSession` never deadlocks (P0)

As a host calling `CloseSession` on `sofa-harness-copilot`, when the underlying SDK `Disconnect()` or
`Stop()` hangs, the RPC must return a structured error within a bounded time instead of blocking.

## Acceptance Scenarios (from blueprint C.3)

1. **AS-1 (RED before fix)** — `RunWorkPhase` with a `Session` whose `Close(ctx)` blocks forever
   (ignoring `ctx.Done()`) and whose `RunTurn` succeeds, configured with
   `SessionCloseTimeout: 50 * time.Millisecond`, returns **without error**, preserves the complete
   `WorkResult`, completes in well under 500 ms, and emits at least one
   `runtime.EventSessionWarning` whose text contains `"session close timed out"`.
2. **AS-2 (RED before fix)** — `RunQCPhase` under the same blocked-`Close` conditions returns the
   correct `QCVerdict`, completes in well under 500 ms, and emits the warning event.
3. **AS-3** — A `SessionCloseTimeout <= 0` config falls back to `defaultSessionCloseTimeout` (10 s);
   a fast close path is unaffected and no warning is emitted.
4. **AS-4 (RED before fix)** — `Server.CloseSession` on the `copilot` plugin with an `sdkClient` whose
   `Stop()` blocks forever (and a server configured with a 50 ms stop timeout) returns within ~500 ms
   with a non-nil `Error` whose message contains `"timed out"`.
5. **AS-5 (RED before fix)** — Same as AS-4 for a blocking `sdkSession.Disconnect()`.

## Functional Requirements

- **FR-1** The host MUST bound every session `Close` with a configurable deadline
  (`SessionCloseTimeout`), defaulting to 10 s when unset (`<= 0`).
- **FR-2** A close timeout MUST NOT alter or overwrite an already-successful `WorkResult`/`QCResult`
  or turn a successful phase into an error.
- **FR-3** A close timeout or close error MUST emit exactly one `runtime.EventSessionWarning`
  attributable to the emitting session role/round/model.
- **FR-4** The bounded close MUST NOT block past the deadline even if the underlying `Close`
  implementation ignores context cancellation.
- **FR-5** The `copilot` plugin MUST bound both `Disconnect()` and `Stop()` with a configurable
  timeout (default 5 s), and `CloseSession` MUST return a classified error instead of deadlocking.
- **FR-6** `storeSession`'s best-effort cleanup of a replaced session MUST use the same bounded
  cleanup and MUST NOT hold the server lock during cleanup.

## Non-Goals

- No changes to `StallWatchdog` turn cancellation (subtask D, `internal/session/watchdog.go`).
- No changes to CLI/server defaults or plugin log capture (subtasks B / A).
- No changes to harness runtime `Session` interface or `Event` types.
- No new external dependencies.
