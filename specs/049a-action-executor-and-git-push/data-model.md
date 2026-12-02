# Data Model — Slice 049a

## 1. `ActionAddress`

```go
type ActionAddress struct {
    Type string // action type label, e.g. "git_push"
    Name string // action name label
    Key  string // golden for_each instance key, "" when not expanded
}
```

`String()` renders `action.<type>.<name>` and, when `Key != ""`,
`action.<type>.<name>["<key>"]` — matching the golden instance address from
`docs/hcl-contract.md` §6. The executor never builds or parses these addresses elsewhere; it only
uses them for diagnostics.

## 2. `Request`

| Field | Type | Meaning |
| --- | --- | --- |
| `Address` | `ActionAddress` | Diagnostics / result address. |
| `Type` | `string` | Dispatch key; must equal a registered `Handler.Type()`. |
| `Config` | `cty.Value` | Evaluated `config {}` object, already caller-bound by 050. `cty.NilVal` when the block declared no `config {}` (handlers reject it). |
| `Caller` | `cty.Value` | Evaluated `caller` object for handler diagnostics. Not interpreted by the executor. |
| `EnvRefs` | `map[string]string` | `dst env name -> host env var name`, copied verbatim from `ActionConfig.EnvRefs`. |
| `EnvVars` | `map[string]string` | Filled by `Executor.Run`; the only environment a handler may observe. |
| `Timeout` | `*time.Duration` | Per-attempt timeout from the outer `timeout` attribute; `nil`/non-positive means unbounded. |
| `Retry` | `provider.RetryOverride` | Parsed `retry {}` override. |
| `HasRetry` | `bool` | Whether `retry {}` was declared. |
| `WorkDir` | `string` | Per-attempt scratch dir created and removed by the executor. Overwritten by `Run`. |
| `LookupEnv` | `func(string) (string, bool)` | Scoped resolver handlers use for source credential refs. Defaults to the executor resolver. |
| `Git` | `git.Adapter` | Optional adapter for handlers that did not get one at construction. |

## 3. `Result`

```go
type Result struct {
    Output   cty.Value
    Attempts int           // 1-based attempt that produced the result
    Duration time.Duration // total wall time of the Run call
}
```

The executor overwrites `Attempts` and `Duration`; handlers only need to set `Output`.

## 4. `Handler` / `Executor`

```go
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
```

Defaults: `os.LookupEnv`, a `context`-aware timer sleep, `nil` git adapter, `nil` (falls back to
`provider.DefaultRetryPolicy()`), and `os.MkdirTemp("", "sofa-action-*")`.

Registration state: `map[string]Handler` + ordered `[]string`. Both are guarded by a
`sync.RWMutex`. `Types()` returns a copy so callers cannot mutate the order.

## 5. Retry / timeout resolution

1. `policy := *e.base` (default `provider.DefaultRetryPolicy()`).
2. If `req.HasRetry`: `policy, err = provider.MergeRetry(policy, req.Retry)`; a merge error aborts
   before the first attempt.
3. `maxAttempts := policy.LifecycleRetries + 1`.
4. For `attempt in [0, maxAttempts)`: optional `context.WithTimeout(ctx, *req.Timeout)`; delay
   after a retryable failure is `protocol.NextBackoff(attempt, policy.Interval,
   policy.MaxInterval)`.
5. A failure stops early (returns the wrapped error) when it is the last attempt, the error is
   permanent, the parent context is done, or `policy.ErrorMessageRegex` is non-empty and nothing
   matches.

## 6. `git_push` `config {}` cty shapes

`config {}` is never evaluated at plan time. At runtime 050 evaluates it with the real `caller`
object bound (`docs/hcl-contract.md` §6).

### 6.1 `from` — required code-producing object

Published by `worker`, `dynamic_worker`, `merge` (see `internal/worker/spec/schema.go`):

```
object({
  address:     string
  kind:        string   # "worker" | "merge" | "dynamic_worker" | ...
  name:        string
  url:         string
  work_branch: string
  commit_sha:  string
  artifact:    object(...)   # optional, worker only
  result:      string        # optional when a terminating tool exists
})
```

Validation: the value must be a known, non-null object whose type exposes `kind`, `name`,
`work_branch` and `commit_sha`; `kind` must be known, non-empty and not `"source"`; `commit_sha`
must be a known non-empty string satisfying `git.IsValidCommitSHA`. `work_branch` is used as the
fetch branch when known and non-empty, otherwise `ref` is used.

### 6.2 `into` — required `source` object

Published by `source` (`internal/source/schema.go.ExecuteDuringPlan`):

```
object({
  address:    string
  kind:       string  # "source"
  name:       string
  url:        string
  branch:     string
  commit_sha: string  # unknown at plan time
})
```

`buildSourceValue` deliberately does **not** publish `token_ref` / `ssh_key_ref`. The handler
therefore reads those two names *optionally* from the object when present: 049d injects them into
the evaluated `into` value before dispatch (they are host env-var names, never secret values), so
a plain plan-time `into = source.x` value still evaluates to "no credentials". Both are mutually
exclusive; both must be non-null strings when present.

### 6.3 `ref` / `force_with_lease`

```
ref              = string   # required, validated by spec.ValidateBranchName
force_with_lease = bool     # optional, default false
```

## 7. `git_push` runtime output

```
object({
  url:        string
  ref:        string
  commit_sha: string
})
```

Byte-identical (same attribute set and same attribute types) to the 048a plan-time
`newActionValue(..., {"url": unknown string, "ref": unknown string, "commit_sha": unknown string})`
published by `internal/action/spec.GitPushAction.ExecuteDuringPlan`.
