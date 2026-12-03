# Contract — trap poll runtime

Package: `github.com/lonegunmanb/sofa/internal/trap/runtime`.

Blueprint: `docs/stage5/052-trap-polling-probe-and-github-pr.md`.

## Sentinels

```go
var ErrPollTimeout = errors.New("trap poll timed out")
var ErrUnknownTrapType = errors.New("unknown trap poll handler")
var ErrProbeOutput = errors.New("trap probe output")
```

## Polling API (`poller.go`)

```go
const DefaultTrapPollInterval = trapspec.DefaultPollInterval // == time.Minute

type PollState string
const (
    PollWaiting  PollState = "WAITING"
    PollPass     PollState = "PASS"
    PollRework   PollState = "REWORK"
    PollPRClosed PollState = "PR_CLOSED" // reserved for 052b
)

type PollHandler interface {
    TrapType() string
    Poll(ctx context.Context, req PollRequest) (PollOutcome, error)
}

type Poller interface {
    Poll(ctx context.Context, req PollRequest) (PollOutcome, error)
    Types() []string
}

func NewDispatcher(handlers ...PollHandler) (*Dispatcher, error)
func (d *Dispatcher) Register(h PollHandler) error
func (d *Dispatcher) Poll(ctx context.Context, req PollRequest) (PollOutcome, error)
func (d *Dispatcher) Types() []string

func PollInterval(cfg trapspec.TrapConfig) time.Duration
func PollDeadline(armedAt time.Time, timeout *time.Duration) (time.Time, bool)
func PollExpired(armedAt, now time.Time, timeout *time.Duration) bool
func PollTimeoutError(address string, timeout time.Duration, lastObserved string) error
```

### `Register` rules

| Input | Result |
| --- | --- |
| `nil` handler | error |
| blank/whitespace `TrapType()` | error |
| duplicate `TrapType()` | error |
| otherwise | registered; order preserved |

### `Poll` normalization

| Input | Normalization |
| --- | --- |
| `ctx == nil` | `context.Background()` |
| `req.Now.IsZero()` | `time.Now()` |
| blank `req.TrapType` | `req.Config.Type` |
| blank `req.Address` | `req.Config.Address` |

- Unknown type → error wrapping `ErrUnknownTrapType`, listing registered types.
- Handler error → `fmt.Errorf("trap %s poll: %w", address, err)`.
- The dispatcher does **not** enforce `timeout`, register reminders, or sleep.

## Probe contract (`probe_handler.go`)

```go
type ProbeRunner interface {
    Invoke(ctx context.Context, inv ProbeInvocation) (cty.Value, error)
}

func NewProbeHandler(opts ProbeHandlerOptions) (*ProbeHandler, error) // Runner required
func (h *ProbeHandler) TrapType() string // trapspec.TypeProbe
func (h *ProbeHandler) Poll(ctx context.Context, req PollRequest) (PollOutcome, error)
```

### Preconditions

| Check | Failure |
| --- | --- |
| `cfg.Type` set and `!= "probe"` | error |
| blank `cfg.Tool` | error |
| `cfg.Sandbox` null / missing / wrong kind / blank address | wiring-bug error |
| `cfg.Input` not null/object/map, or not wholly known | error |
| `env_refs` destination invalid/reserved | error |
| `env_refs` source blank or missing/blank value | error, runner not called |

Reserved destination keys (case-insensitive prefixes `SOFA_`, `DAPR_`, `PLUGIN_`):
`GIT_DIR`, `GIT_WORK_TREE`, `GIT_INDEX_FILE`, `GIT_TERMINAL_PROMPT`.

### Output validation

| Condition | Result |
| --- | --- |
| `NilVal`, null, non-object, or not wholly known | error wrapping `ErrProbeOutput` |
| missing/blank/non-string `status` | error wrapping `ErrProbeOutput` |
| non-string `summary` | error wrapping `ErrProbeOutput` |
| unknown `payload` | error wrapping `ErrProbeOutput` |
| extra attributes | ignored |
| absent `payload` | `cty.NullVal(cty.DynamicPseudoType)` |
| present `payload` (including a typed null) | preserved exactly |
| absent/null `summary` | `""` |

Errors name the address and key; they never include payload content.

### Tool-output rejection (QC-008, QC-010, QC-011)

The reused `action "tool"` handler decodes a tool's typed output with `ctyjson.Unmarshal`, whose
errors quote payload-derived attribute names (for example `unsupported attribute
"unexpected_payload_key"`). Such a failure never reaches `validateProbeOutput` — it surfaces as
a tool invocation error — so the probe boundary classifies and sanitises it in the adapter.

Classification is **position-anchored**, never a substring search (QC-009): tool-authored text
must be unable to imitate a marker. The frozen layers compose a handler failure as
`action <address> tool "<tool id>" failed: <executor message>`, and the executor's own
output-contract failures are the *only* shapes that begin with one of these fragments right
after that wrapper:

| Executor fragment | Meaning |
| --- | --- |
| `output type mismatch: ` | the success response parsed but did not satisfy `output_type` |
| `output constraint failed: ` | the decoded output violated the declared output constraint |
| `invalid response: ` | a Go tool exited 0 but its success response did not parse |
| `invalid JSON stdout: ` | an external tool exited 0 but its stdout was not one JSON value |

Command diagnostics (and therefore any tool stderr) can only appear *after* `exited with
code <n>: ` or `execution error: ... (`, so they can never occupy the anchored position, no
matter which fragment they quote.

#### Redaction replay (QC-010)

`internal/action/runtime` runs `toolActionRedactError` over the entire composed message before
returning it, replacing every materialized env value of at least
`toolActionRedactMinLength` (= 3) bytes with `[REDACTED]` in sorted-key order. That rewrite
reaches the marker itself: a declared value of `mismatch` turns `output type mismatch:` into
`output type [REDACTED]:`, so matching rendered text literally loses the classification. The
probe therefore replays the substitution instead of matching text: `probeRedactedDiagnosticMatches`
walks the expected shape against the rendered message with a memoised DP in which each
`[REDACTED]` occurrence may stand for exactly one redactable value (or a run of glued values),
while every other byte must match literally. Classification is thus independent of what the
handler redacts, while the anchor position is unchanged.

| Condition | Result |
| --- | --- |
| rendered cause matches `action <addr> tool "<id>" failed: (go_tool\|external_tool) <id> ` followed by any fragment above, under redaction replay (prefix match) | error that satisfies `errors.Is(err, ErrProbeOutput)` |
| rendered cause matches `action <addr>: tool "<id>" returned invalid output type` exactly, under redaction replay (whole-message match) | error that satisfies `errors.Is(err, ErrProbeOutput)` |
| any other handler failure (compile, staging, sandbox, transport, nonzero exit, input rejection), **including one whose stderr quotes any fragment above or the whole wrapper** | ordinary error; **never** `ErrProbeOutput` |

The second row is reachable only when an accepted invocation carries a missing or mistyped
`ValidatedOutput`. The strict executor always sets `ValidatedOutput` from the
constraint-validated value before returning `accepted`, so the branch is retained as a
defensive whole-message match and is never inferred from free text.

Every classified and unclassified rendering is produced by the probe-owned
`probeToolFailureError`, which formats **only**
`trap <address> probe: tool "<tool id>" returned malformed output` (output rejection) or
`trap <address> probe: tool "<tool id>" invocation failed` (everything else) and keeps the
original cause reachable through `Unwrap`, so `errors.Is`/`errors.As` still match. The
handler-supplied message — stderr, decoder details, constraint issues — is never rendered, so
no payload attribute name or value can leak. `Poll` returns this error unchanged (it is already
address-scoped and safe) rather than re-wrapping it; an output violation is never mapped to
`WAITING`. The annotated fragments are the only signal the frozen `internal/tool/runtime` and
`internal/action/runtime` surfaces expose; if they ever stop emitting them, the sanitisation
still holds and only the `ErrProbeOutput` classification degrades, which is recorded in
`tasks.md` rather than misclassifying unrelated failures.

### Outcome mapping

| Condition | `State` | `Output` | Other fields |
| --- | --- | --- | --- |
| `status` ∈ `cfg.PassOn` (exact, trimmed) | `PASS` | `{outcome, summary, payload}` | `LastObserved` |
| first `cfg.Reworks[i].On` containing `status` | `REWORK` | `cty.NilVal` | `Summary` (tool summary, fallback status), `ReworkName`, `ReworkOn`, `LastObserved` |
| otherwise | `WAITING` | `cty.NilVal` | `LastObserved` |
| — | `PR_CLOSED` | never emitted by probe | — |

`pass_on` wins over `rework.on` (051 already rejects the overlap).

### Diagnostics redaction (QC-001)

`Poll` materializes the declared `env_refs` values before invoking the runner, so it owns the
only complete set of values that must never reach a diagnostic. Consequences:

- Runner failures are wrapped as `trap <address> probe poll: %w` around `probeRedactedError`,
  whose `Error()` scrubs every materialized value and whose `Unwrap()` returns the original
  cause, so `errors.Is`/`errors.As` still match.
- `LastObserved`, `Summary` and `ReworkOn` are scrubbed on the way out, because 052c
  interpolates `LastObserved` verbatim into `PollTimeoutError`. The raw status is still used
  for `pass_on`/`rework.on` matching and for `output.outcome`.
- The probe redactor replaces values of **any** length. The reused tool handler's redactor
  skips values shorter than three bytes (`toolActionRedactMinLength`), so delegation alone
  would not satisfy this guarantee.
- Each materialized value is registered together with its **trimmed** form. `resolveProbeEnv`
  accepts any non-blank value and forwards it verbatim, while `validateProbeOutput` trims the
  status and `mapProbeOutcome` trims the rework reason, so a padded credential
  (`"  secret  "`) echoed back is only matchable through its trimmed spelling.
- Each materialized value is also registered in its **NFC** form (`cty.NormalizeString`, the
  exact normalisation `cty.StringVal` applies), and its trimmed NFC form. The typed tool output
  path decodes with `ctyjson.Unmarshal`, so a decomposed credential (`"cafe\u0301…"`) echoed by
  the tool surfaces composed (`"café…"`) and would otherwise evade a byte-exact match. This
  normalisation is applied to diagnostic patterns only: the env map forwarded to the tool keeps
  the original bytes, and `pass_on`/`rework.on` matching still uses the raw decoded status.
- Only values are ever redacted; declared key/source names stay readable for debugging.

## Helpers

| Helper | Rule |
| --- | --- |
| `PollInterval(cfg)` | `cfg.PollInterval == nil` or `<= 0` → `DefaultTrapPollInterval`; else the value |
| `PollDeadline(armedAt, timeout)` | `nil` → zero time, `ok=false`; else `armedAt.Add(*timeout)`, `ok=true` |
| `PollExpired(armedAt, now, timeout)` | `nil` → `false`; else `!now.Before(armedAt.Add(*timeout))` |
| `PollTimeoutError(addr, timeout, last)` | wraps `ErrPollTimeout`; contains address, duration and last observed status; never secrets |

## `ActionToolProbeRunner`

```go
func NewActionToolProbeRunner(opts ActionToolProbeRunnerOptions) (*ActionToolProbeRunner, error)
func (r *ActionToolProbeRunner) Invoke(ctx context.Context, inv ProbeInvocation) (cty.Value, error)
```

Guarantees:

- Non-blank `ToolID` required; `Address` is diagnostics only.
- Exactly one temp work dir per invocation, removed with `defer os.RemoveAll`.
- `ActionAddress{Type: "tool", Name: <trap label>}`, resolved from the authoritative
  `ProbeInvocation.TrapName` (`req.TrapName`, else `cfg.Name`). Only when no label is available
  is the name derived from `Address` — and that fallback strips a trailing `[key]` instance
  suffix first, so `trap.probe.ready_check[blue]` and `trap.probe.ready_check[blue.v2]` both
  yield `ready_check` instead of `ready_check[blue]` / `v2]`.
- `NewHandler` seam receives `ToolActionBinding{ToolID, SandboxAddress}`; otherwise one
  `actionruntime.NewToolHandler` is built per call with the same binding.
- `handler.Type()` must be `"tool"`.
- Exactly one `Execute` with `Config: inv.Input`, `EnvVars: inv.Env`, `WorkDir: tmp`.
- No retry/timeout fields set.

## Deferred to other slices

| Behaviour | Owner |
| --- | --- |
| `github_pr` handler, CI settlement, `PR_CLOSED` | 052b |
| Reminder registration, outer `timeout`, daemon `PollTrap`, `after_chain` | 052c |
