# Data Model — Slice 048a

**Feature**: `specs/048a-action-spec-registry-and-decoding/`

## 1. Registry entry

```go
// internal/action/spec/registry.go
type Entry struct {
    Type string             // HCL type label: "tool" | "git_push" | "github_pr"
    New  func() Block       // constructor for golden.RegisterBlock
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
    SandboxRef string                       // "tool" type only
    Retry      provider.RetryOverride       // from the at-most-one retry {}
    RetrySet   bool
    ConfigExpr string                       // raw config {} source for 049 re-evaluation
    ForEach    bool                         // key present
}
```

Invariants
- `Type` ∈ registry `Types()`.
- `Timeout == nil` ⇔ `TimeoutRaw == ""`.
- `ToolID == ""` for `git_push` / `github_pr`; `SandboxRef` likewise.
- `ConfigExpr == ""` ⇔ no `config {}` block present.
- `clone()` deep-copies the map/pointer fields (golden hands out shared values).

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

## 4. cty shapes published by `Value()`

### 4.1 `tool`

| attribute | type | known at plan time |
|-----------|------|--------------------|
| `kind` | `cty.String` | yes, `"tool"` |
| `name` | `cty.String` | yes, name label |
| `tool_id` | `cty.String` | yes when the attribute is a known literal |
| `result` | tool `OutputType` if resolvable, else `cty.DynamicPseudoType` | no |
| `artifact` | `cty.Map(cty.DynamicPseudoType)` | no |

### 4.2 `git_push`

| attribute | type | known |
|-----------|------|-------|
| `kind` | `cty.String` | `"git_push"` |
| `name` | `cty.String` | yes |
| `from` | `cty.String` | no |
| `into` | `cty.String` | no |
| `ref` | `cty.String` | no |
| `commit_sha` | `cty.String` | no |
| `remote_ref` | `cty.String` | no |
| `pushed` | `cty.Bool` | no |

### 4.3 `github_pr`

| attribute | type | known |
|-----------|------|-------|
| `kind` | `cty.String` | `"github_pr"` |
| `name` | `cty.String` | yes |
| `from` | `cty.String` | no |
| `into` | `cty.String` | no |
| `head_branch` | `cty.String` | no |
| `base_branch` | `cty.String` | no |
| `number` | `cty.Number` | no |
| `url` | `cty.String` | no |
| `draft` | `cty.Bool` | no |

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
| `timeout_nanoseconds` | number \| null | decoded duration |
| `timeout_raw` | string | original literal |
| `env_refs` | map(string) | — |
| `tool_id` | string | `""` for non-tool |
| `sandbox_ref` | string | `""` for non-tool |
| `retry` | object | `encodeRetryOverride` shape |
| `config_expr` | string | internal, stripped by `display.go` |
| `preconditions` | list(object) | `encodeConditions` shape |

`config_expr` is the **only** internal `*_expr` field for kind `action`; `display.go` must
remove it before rendering.

## 6. Relationships

- One `action` block → one plan node per `for_each` instance.
- `depends_on` / implicit references → DAG edges (golden-owned; no new model).
- `Value()` → `golden.SingleValues` keyed by `Type()`, so `action.tool.foo.result` resolves
  through golden's normal expression evaluation.
