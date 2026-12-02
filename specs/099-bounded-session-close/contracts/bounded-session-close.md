# Contract — Bounded Session Close

## Host contract: `internal/session`

### Helper signature

```go
// closeSessionBounded closes sess with a hard deadline. It never blocks past the effective timeout,
// even if sess.Close ignores context cancellation. A timeout or close error is reported through
// onEvent as a single runtime.EventSessionWarning; a clean close emits nothing. It returns no value
// so it can never overwrite an already-successful WorkResult/QCResult.
func closeSessionBounded(
	sess runtime.Session,
	timeout time.Duration,
	onEvent func(runtime.Event),
	role string,
	round int,
	model string,
)
```

### Semantics

| Input | Behavior |
| :--- | :--- |
| `sess == nil` | No-op, returns immediately. |
| `timeout <= 0` | Uses `defaultSessionCloseTimeout` (10 s). |
| `onEvent == nil` | Close is still bounded; warnings are discarded. |
| `sess.Close` returns `nil` before deadline | Returns silently; no event. |
| `sess.Close` returns `err` before deadline | Emits one `EventSessionWarning` with `Text = "session close failed: <err>"`. |
| `sess.Close` still running at deadline | Emits one `EventSessionWarning` with `Text = "session close timed out after <dur>: <ctx error>"` and returns immediately. |

### Event fields on warning

- `Kind = runtime.EventSessionWarning`
- `Text` as above
- `SessionRole = role`, `Round = round`, `Model = model`
- `SessionID` supplied by the stamped callback (`stampSessionEvent`)

### Config additions

```go
type WorkSessionConfig struct { /* ... */ SessionCloseTimeout time.Duration }
type QCSessionConfig  struct { /* ... */ SessionCloseTimeout time.Duration }
```

## Plugin contract: `plugins/sofa-harness-copilot/internal/server`

### Timeout field & option

```go
const defaultSDKStopTimeout = 5 * time.Second

type Server struct { /* ... */ stopTimeout time.Duration }

// WithStopTimeout overrides the bounded disconnect/stop deadline.
func WithStopTimeout(d time.Duration) Option
```

### Bounded cleanup

```go
func cleanupManagedSession(managed *managedSession, timeout time.Duration) error
func boundedSDKCall(op string, timeout time.Duration, fn func() error) error
```

- `timeout <= 0` → `defaultSDKStopTimeout`.
- `Disconnect()` is attempted first (bounded), then `Stop()` (bounded). Both are always attempted.
- On timeout the returned error is `fmt.Errorf("copilot sdk %s timed out after %s", op, timeout)`
  where `op` is `"disconnect"` or `"stop"`.
- Multiple errors are joined with `errors.Join`.

### RPC behavior

`Server.CloseSession(ctx, req)`:

- Unknown session → empty response, no error (unchanged).
- Cleanup error (including timeout) → `&CloseSessionResponse{Error: classifyError(err)}`, `nil` gRPC
  error. A timeout message contains `"timed out"` and is classified `TRANSIENT` by `classifyError`.

`Server.storeSession(m)`:

- Replaced session cleanup uses `cleanupManagedSession(prev, s.sdkStopTimeout())` **after** releasing
  `s.mu`; cleanup errors are discarded (best-effort).
