# Data Model — Slice 048a

**Feature**: `specs/048a-action-spec-registry-and-decoding/`

## 1. Registry entry

```go
// internal/action/spec/registry.go
type Entry struct {
    Type string             // HCL type label: "tool" | "git_push" | "github_pr"
    New  func() golden.Block // constructor for golden.RegisterBlock
}
```

Ordered list, registration order = `tool`, `git_push`, `github_pr`.

## 2. `ActionConfig` (planned snapshot, shared)

```go
type ActionConfig struct {
    Type       string                       // "tool" | "git_push" | "github_pr"
    Name       string                       // name label
    Timeout    *time.Duration               // decoded, positive
    TimeoutRaw string                       // original literal e.g. "30s"
    EnvRefs    map[string]string            // env-var name rewriting
    ToolID     string                       // "tool" type only
    Sandbox    cty.Value                    // referenced sandbox block, null object when unset
    Retry      provider.RetryOverride       // from the at-most-one retry {}
    HasRetry   bool                         // retry {} present
    ConfigExpr string                       // raw config {} source for 049 re-evaluation
    HasConfig  bool                         // config {} present
}
```

Invariants
- `Type` ∈ registry `Types()`.
- `Timeout == nil` ⇔ `TimeoutRaw == ""`.
- `ToolID == ""` and `Sandbox` is null (`cty.NullVal(cty.EmptyObject)`) for `git_push` /
  `github_pr`; for `tool` `Sandbox` holds the referenced sandbox block value (object with
  `address`/`kind`/… ) when the attribute is present.
- `ConfigExpr == ""` ⇔ `HasConfig == false`.
- `Clone()` deep-copies the map/pointer/cty fields (golden hands out shared values).

## 3. `caller` placeholder type

```go
var callerObjectType = cty.Object(map[string]cty.Type{
    "kind":        cty.String,
    "name":        cty.String,
    "url":         cty.String,
    "work_branch": cty.String,
    "commit_sha":  cty.String,
    "result":      cty.DynamicPseudoType,
    "artifact":    cty.Map(cty.DynamicPseudoType),
})
```

Seeded as `cty.UnknownVal(callerObjectType)` into a child EvalContext.

## 4. cty shapes published by `Values()` (golden `Valuable`)

Golden keys `Values()` by `Type()` then `Name()` and merges `BaseValues()` (`id`), so every
action publishes one object per address. `address` is the golden-rendered block address
(`action.<type>.<name>`, or `action.<type>.<name>[<key>]` under `for_each`). `Values()`
returns `nil` before the block is planned.

### 4.1 attributes common to every action type

| attribute | type | known at plan time |
|-----------|------|--------------------|
| `address` | `cty.String` | yes, `<kind>.<type>.<name>` |
| `kind` | `cty.String` | yes, `"action"` |
| `type` | `cty.String` | yes, the `<type>` label |
| `name` | `cty.String` | yes, the `<name>` label |
| `id` | `cty.String` | added by golden `BaseValues()` |

### 4.2 `tool`

| attribute | type | known at plan time |
|-----------|------|--------------------|
| `result` | tool `OutputType` if resolvable, else `cty.DynamicPseudoType` | no |

### 4.3 `git_push`

| attribute | type | known at plan time |
|-----------|------|--------------------|
| `url` | `cty.String` | no |
| `ref` | `cty.String` | no |
| `commit_sha` | `cty.String` | no |

`from` / `into` / `force_with_lease` live in `config {}` as runtime inputs and are not
published.

### 4.4 `github_pr`

| attribute | type | known at plan time |
|-----------|------|--------------------|
| `pr_number` | `cty.Number` | no |
| `pr_url` | `cty.String` | no |
| `head_branch` | `cty.String` | no |
| `base_branch` | `cty.String` | no |
| `head_sha` | `cty.String` | no |
## 5. Plan node (`internal/plan`)

```go
type Node struct {
    Kind    string                 // "action"
    Address string                 // "action.<type>.<name>" or "...[<key>]"
    Config  map[string]cty.Value   // encodeActionConfig output
    // ... existing fields
}
```

`Config` keys emitted by `encodeActionConfig`:

| key | cty type | notes |
|-----|----------|-------|
| `type` | string | action type label |
| `name` | string | action name label |
| `timeout_nanoseconds` | number \| null | decoded duration |
| `timeout_raw` | string | original literal |
| `env_refs` | map(string) | — |
| `tool_id` | string | `""` for non-tool |
| `sandbox` | object \| null | referenced sandbox block value |
| `has_retry` | bool | `retry {}` present |
| `retry` | object | `encodeRetryOverride` shape |
| `has_config` | bool | `config {}` present |
| `config_expr` | string | internal, stripped by `display.go` |
| `each` | object \| null | `for_each` key map |

`config_expr` is the **only** internal `*_expr` field for kind `action`; `display.go` must
remove it before rendering.

## 6. Relationships

- One `action` block → one plan node per `for_each` instance.
- `depends_on` / implicit references → DAG edges (golden-owned; no new model).
- `Values()` → golden `Valuable` keyed by `Type()` then `Name()`, so `action.tool.foo.result` resolves
  through golden's normal expression evaluation.
