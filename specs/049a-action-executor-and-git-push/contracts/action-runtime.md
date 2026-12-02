# Contract — `internal/action/runtime` executor

## 1. Types

```go
type ActionAddress struct { Type, Name, Key string }
func (a ActionAddress) String() string
//   Key == ""  -> action.<type>.<name>
//   Key != ""  -> action.<type>.<name>["<key>"]

type Request struct {
    Address   ActionAddress
    Type      string
    Config    cty.Value
    Caller    cty.Value
    EnvRefs   map[string]string
    EnvVars   map[string]string
    Timeout   *time.Duration
    Retry     provider.RetryOverride
    HasRetry  bool
    WorkDir   string
    LookupEnv func(string) (string, bool)
    Git       git.Adapter
}

type Result struct {
    Output   cty.Value
    Attempts int
    Duration time.Duration
}

type Handler interface {
    Type() string
    Execute(ctx context.Context, req Request) (Result, error)
}

type ExecutorOptions struct {
    Handlers        []Handler
    LookupEnv       func(string) (string, bool)
    Sleep           func(context.Context, time.Duration) error
    Git             git.Adapter
    BaseRetryPolicy *provider.RetryPolicy
    TempDir         func() (string, error)
}

func NewExecutor(opts ExecutorOptions) *Executor
func (e *Executor) Register(h Handler) error
func (e *Executor) Types() []string
func (e *Executor) Run(ctx context.Context, req Request) (Result, error)

type PermanentError struct{ Err error }
func (e *PermanentError) Error() string
func (e *PermanentError) Unwrap() error
func Permanent(err error) error
func IsPermanent(err error) bool
```

nil `ctx` is treated as `context.Background()`.

## 2. Registration invariants

1. `Register(nil)` → `action runtime: handler must not be nil`.
2. `Register` with `strings.TrimSpace(h.Type()) == ""` →
   `action runtime: handler type must not be empty`.
3. `Register` with `h.Type()` differing from its trimmed form →
   `action runtime: handler type %q must not contain surrounding whitespace`.
4. A second handler with the same type →
   `action runtime: handler for action type %q is already registered`; the original handler
   remains registered and `Types()` is unchanged.
5. `Types()` returns registration order and a defensive copy.
6. `NewExecutor` registers `ExecutorOptions.Handlers` in order. The first failure is retained and
   reported by `Run` as `action runtime: executor initialization failed: <err>`; `Types()`
   reflects only the successfully registered handlers.

## 3. Run invariants

1. **Dispatch** — `req.Type` selects exactly one handler. Missing →
   `action runtime: unknown action type %q (registered: <comma-separated Types()>)`; with no
   handlers the registered list renders as `<none>`.
2. **Env isolation** — `req.EnvVars` is built only from `req.EnvRefs` via the executor
   `LookupEnv`; no host variable is copied. Handlers receive `EnvVars` and a non-nil `LookupEnv`
   (`req.LookupEnv` when set, otherwise the executor resolver). Missing or whitespace-only source
   value →
   `action <address> env_refs["<dst>"] ("<src>") is not set or empty`, raised before any handler
   call and never retried.
3. **Retry policy** — when `req.HasRetry` is true the effective policy is
   `provider.MergeRetry(base, req.Retry)`; a merge failure returns
   `action <address> retry: <err>` before the first attempt. Otherwise the base policy applies
   (`provider.DefaultRetryPolicy()` when `BaseRetryPolicy` is nil).
4. **Attempts** — `maxAttempts = policy.LifecycleRetries + 1`. The first attempt is attempt 0;
   `Result.Attempts` and error wording use 1-based counts.
5. **Timeout** — when `req.Timeout != nil && *req.Timeout > 0`, every attempt runs under
   `context.WithTimeout`. Expiry returns
   `action <address> timed out after <duration>` and never retries.
6. **Cancellation** — when the parent context is done the executor returns `ctx.Err()` and never
   sleeps.
7. **Stop conditions** — a non-final failure stops retrying when it is permanent
   (`IsPermanent`), or when `policy.ErrorMessageRegex` is non-empty and no expression matches the
   error message.
8. **Backoff** — the delay after a retryable failure at attempt `i` is exactly
   `protocol.NextBackoff(i, policy.Interval, policy.MaxInterval)`, delivered through `Sleep`.
   A `Sleep` error is returned unwrapped (it is the context error).
9. **Exhaustion** — returns
   `action <address> failed after <n> attempt(s): <last error>` wrapping the last handler error.
10. **Scratch dir** — a fresh directory is created per attempt via `TempDir`, exposed as
    `req.WorkDir`, and removed best-effort before the next attempt/return. The executor never
    writes into the run workspace.

## 4. Error catalogue

| Condition | Message |
| --- | --- |
| nil handler | `action runtime: handler must not be nil` |
| empty handler type | `action runtime: handler type must not be empty` |
| whitespace-padded handler type | `action runtime: handler type %q must not contain surrounding whitespace` |
| duplicate handler | `action runtime: handler for action type %q is already registered` |
| option handler failed to register | `action runtime: executor initialization failed: <err>` |
| unknown type | `action runtime: unknown action type %q (registered: <list>)` |
| unset/blank env ref | `action <address> env_refs["<dst>"] ("<src>") is not set or empty` |
| scratch dir creation failure | `action <address>: create attempt workspace: <err>` |
| invalid retry override | `action <address> retry: <err>` |
| attempt timeout | `action <address> timed out after <duration>` |
| exhausted retries | `action <address> failed after <n> attempt(s): <last error>` |

## 5. Layering rule

`internal/action/runtime` MUST NOT import `internal/harness/runtime`, `internal/worker/daemon`,
`internal/planner` or `internal/applyeval`. It MUST NOT read `os.Environ` inside a handler; the
executor owns environment access.
