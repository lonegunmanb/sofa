# Data Model — 099 Bounded Session Close

## Constants

| Name | Type | Value | Location | Purpose |
| :--- | :--- | :--- | :--- | :--- |
| `defaultSessionCloseTimeout` | `time.Duration` | `10 * time.Second` | `internal/session/runner.go` | Fallback host close deadline |
| `defaultSDKStopTimeout` | `time.Duration` | `5 * time.Second` | `plugins/sofa-harness-copilot/internal/server/server.go` | Fallback plugin disconnect/stop deadline |

## Configuration fields

### `session.WorkSessionConfig`

```go
// SessionCloseTimeout bounds the deferred session Close at the end of the Work phase.
// Values <= 0 fall back to defaultSessionCloseTimeout.
SessionCloseTimeout time.Duration
```

### `session.QCSessionConfig`

```go
// SessionCloseTimeout bounds the deferred session Close at the end of the QC phase.
// Values <= 0 fall back to defaultSessionCloseTimeout.
SessionCloseTimeout time.Duration
```

### `server.Server` (copilot plugin)

```go
// stopTimeout bounds sdkSession.Disconnect() and sdkClient.Stop() during CloseSession.
// Values <= 0 fall back to defaultSDKStopTimeout.
stopTimeout time.Duration
```

Set via `WithStopTimeout(d)`; `New` initializes it to `defaultSDKStopTimeout`.

## Timeout semantics

- `timeout <= 0` → default constant is used (never means "no timeout").
- `timeout > 0` → used verbatim; tests use `50 * time.Millisecond`.
- Timeout is measured with `context.WithTimeout` (host) / `time.NewTimer` (plugin) so a
  non-cooperative implementation cannot extend it.

## Invariants

1. **Never overwrite a successful result** — `closeSessionBounded` returns nothing; it cannot mutate
   `WorkResult` or `QCResult`. A close timeout is reported only as a warning event.
2. **Exactly one warning per failed close** — a timeout emits one `EventSessionWarning`; a non-nil
   close error emits one warning. A clean close emits none.
3. **No goroutine leak blocking the caller** — the worker goroutine writes to a buffered channel of
   capacity 1, so an abandoned goroutine never blocks on send.
4. **Attribution** — warning events carry `SessionRole`, `Round`, `SessionID`, `Model` from the
   session's stamped callback.
5. **Plugin lock discipline** — `storeSession` performs cleanup after releasing `s.mu`.

## Event contract

| Condition | Event kind | `Text` |
| :--- | :--- | :--- |
| `Close` returns error | `EventSessionWarning` | `session close failed: <err>` |
| `Close` exceeds deadline | `EventSessionWarning` | `session close timed out after <dur>: <ctx err>` |
| `Disconnect()`/`Stop()` exceeds deadline | n/a (plugin) | server returns `ErrorDetail` message `copilot sdk <disconnect\|stop> timed out after <dur>` |
