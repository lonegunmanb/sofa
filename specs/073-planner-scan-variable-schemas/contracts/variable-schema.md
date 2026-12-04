# Contract: `planner.ScanVariableSchemas`

## Go function contract

```go
package planner

// ScanVariableSchemas inspects every top-level `variable "<name>"` block declared by the
// `*.sofa.hcl` files in configDir and returns a declaration-ordered schema list for the
// Web UI `Input Variables` panel.
func ScanVariableSchemas(ctx context.Context, configDir string) ([]VariableSchema, error)
```

**Preconditions**

- `configDir` is an existing directory containing at least one `*.sofa.hcl` file.

**Postconditions**

- On success, returns `[]VariableSchema` in source declaration order (filename order, then in-file
  order). Returns an empty non-nil slice when no `variable` block exists.
- Every returned `Name` is unique.
- `Kind` is derived from the validated `cty.Type`: `Equals(cty.String)` → `string`,
  `Equals(cty.Number)` → `number`, `Equals(cty.Bool)` → `bool`, otherwise `complex`.
- `TypeExpr` is the trimmed authored expression (e.g. `string`, `list(string)`,
  `object({ count = optional(number, 2), tag = string })`), falling back to
  `cty.Type.FriendlyName()`. For `Sensitive == true` variables it is instead the
  shape-only render `typeexpr.TypeString(varType)` (e.g. `object({count=number,token=string})`),
  because authored text may embed `optional(<type>, <literal>)` defaults.
- `DefaultValue` is non-nil **iff** a `default` attribute exists, the variable is not sensitive, and
  the converted default is not null.

**Errors**

- Loader errors (missing directory, no `*.sofa.hcl` files, unreadable files, cancelled context) are
  returned unchanged.
- Parse/validation diagnostics are returned as `hcl.Diagnostics`.
- Declaration errors are `error` values listed in `data-model.md`.

**Security invariant (non-negotiable)**

When `Sensitive == true`, `DefaultValue` MUST be `nil` regardless of the authored default. No
length, prefix, suffix, hash, or type hint about the default may be exposed. If evaluating a
sensitive default fails, the returned error MUST be the variable-scoped `variable %q default is
invalid` with **no HCL diagnostic text** (HCL diagnostics embed expression-derived detail such as
computed duplicate object keys). Non-sensitive variables keep full diagnostics. The same sanitized shape-only
`TypeExpr` is used in the `default is incompatible with %s` error, so a sensitive type's
`optional(..., <literal>)` member default can never appear in an error message either.

## JSON contract

```json
{
  "name": "work_api_url",
  "kind": "string",
  "type_expr": "string",
  "description": "API root endpoint URL for the worker model provider (without /chat/completions or /responses).",
  "sensitive": false,
  "nullable": true,
  "has_default": true,
  "default_value": "https://api.openai.com/v1"
}
```

Sensitive variable (note: `default_value` key is absent, `has_default` still `true`):

```json
{
  "name": "work_api_key",
  "kind": "string",
  "type_expr": "string",
  "description": "Direct API key for the worker model provider (mutually exclusive with work_api_key_ref).",
  "sensitive": true,
  "nullable": true,
  "has_default": true
}
```

Complex variable default (optional defaults applied, keys sorted by cty object marshalling):

```json
{
  "name": "settings",
  "kind": "complex",
  "type_expr": "object({ count = optional(number, 2), tag = string })",
  "sensitive": false,
  "nullable": true,
  "has_default": true,
  "default_value": {"count":2,"tag":"v1"}
}
```

| Field | Type | Required | Notes |
|-------|------|----------|-------|
| `name` | string | yes | HCL label |
| `kind` | string enum | yes | `string`/`number`/`bool`/`complex` |
| `type_expr` | string | yes | authored expression |
| `description` | string | no | omitted when empty |
| `sensitive` | bool | yes | |
| `nullable` | bool | yes | defaults to `true` |
| `has_default` | bool | yes | |
| `default_value` | JSON value | no | omitted when redacted or null |

Unknown attributes are rejected deterministically: the unsupported names are sorted and the
lexicographically first is reported, so repeated scans always produce the same error.
