# Contract — trap plan node and `.sofaplan` export

This contract is frozen for `051b` and consumed by `051c` (`internal/applyeval`). It describes the
exact `plan.NodeSpec` produced for every planned `trap` block and the exact `Config` object shape.

## 1. Node identity

| Field | Value |
| --- | --- |
| `Kind` | `trap` (already allowed by `internal/plan/model.go`) |
| `Address` | `trap.<type>.<name>`; for `for_each`, golden instance addresses carry `[<key>]` (`trap.human.review[blue]`) |
| `CanonicalAddress` | `c.CanonicalAddress(address)` (module prefix preserved) |
| `Dependencies` | exported ancestors, matching every other node |
| `Origin` | `blockOrigin` of the HCL block |

A `trap` block is exported as a pure declaration node **even when no `after` chain references it**.
It never gains runtime-only fields.

The planner recognizes a trap through a **local** interface (never exported from
`internal/trap/spec`):

```go
type trapPlannedBlock interface {
    golden.Block
    TrapConfig() trapspec.TrapConfig
}
```

## 2. `encodeTrapConfig(cfg trapspec.TrapConfig, each cty.Value) cty.Value`

`Config` is a `cty.ObjectVal` with exactly these keys (all lowercase snake case):

| Key | Type | Value |
| --- | --- | --- |
| `address` | string | `cfg.Address` (includes `[<key>]` for instances) |
| `type` | string | `cfg.Type` (`human` / `timer` / `probe` / `github_pr`) |
| `name` | string | `cfg.Name` |
| `timeout_nanoseconds` | number \| null | `cfg.Timeout` in ns; `null` when nil |
| `timeout_raw` | string | `cfg.TimeoutRaw` |
| `pass_on` | list(string) | `cfg.PassOn`; empty list when nil |
| `reworks` | list(object) | see §3; empty list when nil |
| `options` | list(object) | see §4; empty list when nil |
| `prompt` | any \| null | `cfg.Prompt`; `null` string when `cty.NilVal` |
| `prompt_expr` | string | `cfg.PromptExpr` |
| `bind_sha` | any \| null | `cfg.BindSHA`; `null` string when `cty.NilVal` |
| `bind_sha_expr` | string | `cfg.BindSHAExpr` |
| `artifacts` | any \| null | `cfg.Artifacts`; `null` empty-object when `cty.NilVal` |
| `artifacts_expr` | string | `cfg.ArtifactsExpr` |
| `duration_nanoseconds` | number \| null | `cfg.Duration` in ns; `null` when nil |
| `duration_raw` | string | `cfg.DurationRaw` |
| `tool` | string | `cfg.Tool` |
| `sandbox` | any \| null | `cfg.Sandbox`; `null` empty-object when `cty.NilVal` |
| `input` | any \| null | `cfg.Input`; `null` empty-object when `cty.NilVal` |
| `input_expr` | string | `cfg.InputExpr` |
| `env_refs` | map(string) | `cfg.EnvRefs`; empty map when nil |
| `poll_interval_nanoseconds` | number \| null | `cfg.PollInterval` in ns; `null` when nil |
| `poll_interval_raw` | string | `cfg.PollIntervalRaw` |
| `source` | any \| null | `cfg.Source`; `null` empty-object when `cty.NilVal` |
| `source_expr` | string | `cfg.SourceExpr` |
| `pr_number` | number \| null | `cfg.PRNumber`; `null` number when `cty.NilVal` |
| `pr_number_expr` | string | `cfg.PRNumberExpr` |
| `checks_fail_fast` | bool | `cfg.ChecksFailFast` |
| `each` | object \| null | `blockEachValue(block)`; `null` empty-object when absent |

Rules:

- Unknown values are preserved, never coerced to null (e.g. plan-unknown `prompt`,
  `pr_number`, `input`, `sandbox`, `source`).
- `cty.NilVal` normalization mirrors the existing encoders: `cty.NullVal(cty.String)` for
  `prompt`/`bind_sha`/`pr_number`, `cty.NullVal(cty.EmptyObject)` for
  `artifacts`/`sandbox`/`input`/`source`, `cty.NullVal(cty.Number)` indirectly through
  `optionalDurationPtrVal`, and `cty.NullVal(cty.EmptyObject)` for `each`.
- Empty slices become typed empty lists (`cty.ListValEmpty(<element type>)`), never `null`.
- No `kind`, `id`, or `_expr`-stripping logic belongs here; `internal/plan/display.go` already
  knows the six trap `*_expr` keys.

## 3. `reworks` element

```hcl
{
  name            = string   # ReworkConfig.Name
  on              = list(string)
  target          = string   # normalized: "caller" or "worker.<name>[<key>]"
  target_raw      = string   # original source text, "" when omitted
  max_reworks     = number
  max_reworks_set = bool
}
```

## 4. `options` element

```hcl
{
  id               = string
  label            = string
  require_feedback = bool
}
```

## 5. Round-trip

`plan.Marshal` / `plan.Unmarshal` must preserve the whole `trap` node config byte-for-byte
(`cty.Value.RawEquals`). `internal/plan/codec.go` needs no change; it treats `Kind` as opaque.
