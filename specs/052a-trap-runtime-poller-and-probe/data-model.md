# Data Model — 052a trap runtime poller + `probe` handler

## `PollState`

| Value | Meaning | Owner |
| --- | --- | --- |
| `WAITING` | Not yet decided; poll again on the next tick. | 052a |
| `PASS` | Outcome is in `pass_on`; advance the step. | 052a |
| `REWORK` | Outcome matched a `rework.on`; route rework. | 052a |
| `PR_CLOSED` | PR was closed unmerged; needs human intervention. | 052b (reserved) |

`probe` never returns `PR_CLOSED`.

## `PollRequest`

| Field | Type | Notes |
| --- | --- | --- |
| `Address` | `string` | Trap address; falls back to `Config.Address`. |
| `TrapType` | `string` | Routing key; falls back to `Config.Type`. |
| `TrapName` | `string` | Trap label, for diagnostics. |
| `Config` | `trapspec.TrapConfig` | Frozen plan-time snapshot; never mutated. |
| `Caller` | `cty.Value` | Evaluated caller object, available to future handlers. |
| `ArmedAt` | `time.Time` | When the step entered the armed state (052c). |
| `Now` | `time.Time` | Injected clock; zero → `time.Now()`. |
| `LookupEnv` | `func(string) (string, bool)` | Per-request env resolver; overrides the handler resolver. |

## `PollOutcome`

| Field | Type | Notes |
| --- | --- | --- |
| `State` | `PollState` | One of `WAITING`/`PASS`/`REWORK`. |
| `Output` | `cty.Value` | `PASS`: `{outcome, summary, payload}`; otherwise `cty.NilVal`. |
| `Summary` | `string` | Rework reason (tool summary, fallback status). Redacted. |
| `ReworkName` | `string` | Matched `rework` block name. |
| `ReworkOn` | `string` | The observed status that matched. Redacted. |
| `LastObserved` | `string` | Trimmed tool status for timeout diagnostics; redacted so `PollTimeoutError` can interpolate it safely. |
| `Details` | `map[string]string` | Reserved for 052b PR metadata. |

## Interfaces

```go
type PollHandler interface {
    TrapType() string
    Poll(ctx context.Context, req PollRequest) (PollOutcome, error)
}

type Poller interface {
    Poll(ctx context.Context, req PollRequest) (PollOutcome, error)
    Types() []string
}
```

`*Dispatcher` implements `Poller`.

## `Dispatcher`

| Field | Type | Notes |
| --- | --- | --- |
| `mu` | `sync.RWMutex` | Guards the map and order slice. |
| `handlers` | `map[string]PollHandler` | Keyed by exact `TrapType()`. |
| `order` | `[]string` | Registration order for `Types()`. |

## Probe types

### `ProbeInvocation`

| Field | Type | Notes |
| --- | --- | --- |
| `Address` | `string` | Diagnostics only. |
| `TrapName` | `string` | Authoritative trap label from `req.TrapName` / `cfg.Name`; becomes `ActionAddress.Name` (keyed instances keep the bare label). |
| `ToolID` | `string` | Required, trimmed. |
| `SandboxAddress` | `string` | Resolved from `cfg.Sandbox`; non-blank. |
| `Input` | `cty.Value` | Normalized object. |
| `Env` | `map[string]string` | Only declared `env_refs`, freshly built. |

### `ProbeRunner`

```go
type ProbeRunner interface {
    Invoke(ctx context.Context, inv ProbeInvocation) (cty.Value, error)
}
```

### `ProbeHandler`

| Field | Type | Notes |
| --- | --- | --- |
| `runner` | `ProbeRunner` | Required by `NewProbeHandler`. |
| `lookupEnv` | `func(string) (string, bool)` | Defaults to `os.LookupEnv`. |

### `ActionToolProbeRunner`

| Field | Type | Notes |
| --- | --- | --- |
| `opts` | `ActionToolProbeRunnerOptions` | Forwarded to `actionruntime.NewToolHandler`. |

## Invariants

1. `DefaultTrapPollInterval == time.Minute == trapspec.DefaultPollInterval`.
2. `Types()` order equals registration order; the returned slice is a copy.
3. Unknown types always wrap `ErrUnknownTrapType`; handler errors always name the address.
4. A handler error is never converted into any `PollState`.
5. The dispatcher never sleeps, never registers reminders, never enforces `timeout`.
6. `probe` requires a non-blank tool id and a resolved `kind == "sandbox"` reference.
7. Input is a wholly-known object; the config is never mutated.
8. Env contains exactly the declared `env_refs`; reserved destinations are rejected; error
   text never contains a value.
9. Diagnostics (`LastObserved`, `Summary`, `ReworkOn`, wrapped runner errors) never contain a
   materialized value in any spelling the diagnostic can carry: raw, whitespace-trimmed, or
   NFC-normalized (`cty.NormalizeString`, the form `cty.StringVal` produces). The env map
   forwarded to the tool keeps the original bytes.
10. Output contract violations wrap `ErrProbeOutput` without payload content. Every output
    rejection from the reused tool handler is classified as an output violation
    (`probeToolFailureError.Is(ErrProbeOutput)`): typed decode mismatch, declared-constraint
    failure, and an undecodable successful-process response for both tool protocols.
    Compile, staging, sandbox, transport and nonzero-exit failures are not, **even when their
    stderr quotes an output marker**, because classification is anchored to the executor's
    fixed message shape rather than searched for in the rendered text.
    `probeToolFailureError` renders only the trap address and tool id.
10a. Classification is independent of the handler's diagnostic redaction:
    `probeRedactedDiagnosticMatches` replays the `[REDACTED]` substitution (values of three
    bytes or more, sorted-key order) over the expected message shape, so a declared value that
    overlaps a marker cannot silently demote a genuine output violation to an ordinary error.
11. `PASS` output has exactly `outcome`, `summary`, `payload`; `REWORK`/`WAITING` carry
    `Output == cty.NilVal`.
12. Exactly one temp work dir per `ActionToolProbeRunner.Invoke`, removed on every path.
