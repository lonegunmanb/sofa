# Research — 099 Bounded Session Close

## Pre-change evidence (file:line)

### Host: two unbounded `sess.Close(context.Background())` calls

```
internal/session/runner.go:154-156   (RunWorkPhase)
	defer func() {
		_ = sess.Close(context.Background())
	}()

internal/session/runner.go:258-260   (RunQCPhase)
	defer func() {
		_ = sess.Close(context.Background())
	}()
```

Both use `context.Background()` — no deadline, and no goroutine isolation, so a non-returning
`Close` blocks the deferred call forever. `RunWorkPhase`/`RunQCPhase` therefore never return, the
`WorkerRunner` never regains control, and `handle.Close()` (`pluginClient.Kill()`) is unreachable.

### Plugin: unbounded `Disconnect()` / `Stop()`

```
plugins/sofa-harness-copilot/internal/server/server.go:738-759   (cleanupManagedSession)
	if cur := managed.currentSDK(); cur != nil {
		if err := cur.Disconnect(); err != nil { ... }     // no timeout
		managed.replaceSDK(nil)
	}
	if managed.client != nil {
		if err := managed.client.Stop(); err != nil { ... } // no timeout
		}
	}
```

`CloseSession` (`server.go:726-736`) calls `cleanupManagedSession` synchronously, so a hung
`Disconnect()`/`Stop()` deadlocks the `CloseSession` RPC. On Windows `copilot-runtime.exe` may keep
its stdio pipe open, making `Stop()` never return (blueprint subtask C, section 0 table row C).

## Why `context.Context` alone is insufficient

`sdkSession.Disconnect()` and the plugin-side `sdkClient.Stop()` take **no context argument** —
there is no cancellation hook to thread through. Even for `Session.Close(ctx)`, a blocking gRPC
client, an uncooperative SDK transport, or a test/mock session can ignore `ctx.Done()` and continue
blocking. A `context.WithTimeout` therefore only provides a *signal*; it cannot preempt the call.
Consequently the calling goroutine must not be the one executing the blocking call.

The required pattern is the classic **goroutine + select** isolation:

```go
done := make(chan error, 1)
go func() { done <- fn() }()
select {
case err := <-done:      // completed in time
case <-deadline.C:       // bounded; abandon goroutine, it can still send (buffer size 1)
}
```

A buffered channel of capacity 1 guarantees the abandoned goroutine never blocks on send, so it is
garbage-collected cleanly once the underlying call eventually returns (or the process is killed).

## Windows / PowerShell `copilot-runtime.exe` pipe case

On Windows the copilot CLI runtime child process communicates over stdio pipes. If the runtime
ignores termination (or a shell wrapper such as PowerShell holds the pipe open), the SDK `Stop()`
call blocks on pipe teardown. Without a bounded stop, the `CloseSession` RPC (and any host waiting on
it) hangs indefinitely. Bounding `Stop()` lets `CloseSession` return a structured `TIMEOUT` error and
lets the host fall back to `pluginClient.Kill()` which force-kills the process tree.

## Alternatives considered

| Alternative | Rejected because |
| :--- | :--- |
| Thread a context into SDK calls | `Disconnect()`/`Stop()` have no ctx parameter; cannot change the vendored SDK contract in this slice. |
| Rely on `context.WithTimeout` only | Non-cooperative implementations ignore `ctx.Done()`; caller still blocks. |
| Rely on the `StallWatchdog` | Watchdog detects stalls *during turns*, not during teardown; teardown runs after the last turn. Also owned by subtask D. |
| Add a new dependency (e.g. `errgroup`, `timeout` helper) | Standard library `goroutine + select` is sufficient; no new dependencies permitted. |

## Decision

Implement `closeSessionBounded` (host) and `boundedSDKCall` (plugin) using goroutine + select with a
buffered result channel, emitting warning/error surfaces without mutating successful results.
