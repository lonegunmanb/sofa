# Data Model: `VariableSchema`

## Entities

### `VariableUIKind` (`string`)

| Constant | Value | Meaning |
|----------|-------|---------|
| `VariableKindString` | `"string"` | `cty.String` |
| `VariableKindNumber` | `"number"` | `cty.Number` |
| `VariableKindBool` | `"bool"` | `cty.Bool` |
| `VariableKindComplex` | `"complex"` | list/set/map/tuple/object and any other validated type |

### `VariableSchema`

| Field | Go type | JSON tag | Invariant |
|-------|---------|----------|-----------|
| `Name` | `string` | `name` | `Labels[1]`; unique within a scan |
| `Kind` | `VariableUIKind` | `kind` | one of the four constants |
| `TypeExpr` | `string` | `type_expr` | authored text; non-empty (`FriendlyName()` fallback). When `Sensitive`, shape-only `typeexpr.TypeString` render with no `optional(...)` defaults |
| `Description` | `string` | `description,omitempty` | empty string omitted |
| `Sensitive` | `bool` | `sensitive` | default `false` |
| `Nullable` | `bool` | `nullable` | HCL default `true` |
| `HasDefault` | `bool` | `has_default` | `true` iff a `default` attribute exists |
| `DefaultValue` | `json.RawMessage` | `default_value,omitempty` | **always `nil` when `Sensitive` or default is `null`** |

## State transitions

```
blocks ──▶ variable block ──▶ validate attrs ──▶ parse type ──▶ classify kind
                                                                    │
                                                                    ▼
                                        flags (description/sensitive/nullable)
                                                                    │
                                                                    ▼
                              default: UnmarkDeep → nullable guard → Defaults.Apply
                                       → convert.Convert → HasDefault = true
                                                                    │
                                                                    ▼
                         DefaultValue = ctyjson.Marshal(...)  if !sensitive && !null
                         DefaultValue = nil                    otherwise
```

## Validation rules

| Rule | Error |
|------|-------|
| Missing `type` | `variable %q MUST declare a concrete type` |
| Type diagnostics | `variable %q has an invalid type: ...` |
| Dynamic/capsule/absent type | wrapped `spec.ValidateType` error |
| Duplicate name | `duplicate variable %q` |
| Unknown attribute (deterministically the lexicographically first unsupported name) | `variable %q has unsupported argument %q` |
| `description` not known non-null string | `variable %q description MUST be a known string` |
| `sensitive`/`nullable` not known non-null bool | `variable %q <attr> MUST be a known boolean` |
| Sensitive default evaluation diagnostics (must never forward HCL detail text) | `variable %q default is invalid` |
| Null default with `nullable = false` | `variable %q default cannot be null when nullable = false` |
| Unconvertible default | `variable %q default is incompatible with <type>` |
