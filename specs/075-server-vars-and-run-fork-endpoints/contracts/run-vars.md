# Contract: `RunVariableItemView` and immutable archive cache

**Feature**: `075-server-vars-and-run-fork-endpoints`

## GET /api/v1/runs/{run_id}/vars

`Backend.GetRunState` is called first; `run.ErrRunNotFound` → `404`.

### RunVariableItemView

```go
type RunVariableItemView struct {
    Name        string          `json:"name"`
    Kind        string          `json:"kind"`
    TypeExpr    string          `json:"type_expr"`
    Description string          `json:"description"`
    Sensitive   bool            `json:"sensitive"`
    Nullable    bool            `json:"nullable"`
    HasDefault  bool            `json:"has_default"`
    IsCustom    bool            `json:"is_custom"`
    IsSet       bool            `json:"is_set"`
    SourceScope string          `json:"source_scope"`
    Value       json.RawMessage `json:"value"`
}
```

Response: `{"run_id":…,"namespace":…,"plan_sha256":…,"vars":[…]}`.

### Zero-hint masking (INV-3)

```
sensitive = schema.Sensitive || spec.IsSensitive(snapshotValue) || name ∈ SensitiveNames
if sensitive:
    Value        = nil            // JSON `null`, always
    no length/prefix/mask/default is emitted
    IsSet        = stored || snapshot-non-null || SensitiveNames-contains
```

### `source_scope` precedence

| Order | Condition | Value |
|-------|-----------|-------|
| 1 | non-empty plan snapshot value | `plan_snapshot` |
| 2 | present in `ResolveVarsForPlan.Values` | `run` / `namespace` / `global` (from `SourceScopes`) |
| 3 | `HasDefault` | `hcl_default` |
| 4 | otherwise | `unset` |

### `is_custom`

A variable present in the resolved store but absent from the scanned schema spine is emitted after
the spine, sorted by name, with `is_custom=true`, `kind=""`, `type_expr=""`, `has_default=false`.

### Non-sensitive `value` precedence

1. `ctyjson.Marshal(snapshotValue.UnmarkDeep())`
2. stored raw JSON (`ResolveVarsForPlan.Values[name]`)
3. `schema.DefaultValue`
4. `null`

## Immutable archive cache contract

- **Key**: `PlanSHA256` when non-empty; otherwise `PlanBlobKey`.
- **Contents**: `[]planner.VariableSchema`, `map[string]json.RawMessage` compiled `var` snapshot,
  the set of deeply-marked snapshot names, and the key. All immutable after insert.
- **Bound**: `planVarsCacheLimit = 128` entries; FIFO eviction in insertion order.
- **Concurrency**: `planVarsMu` guards only the map and order slice. Blob download,
  archive extraction, schema scanning and compilation happen while the lock is released
  (check → unlock → load → lock → store). Duplicate concurrent misses are therefore benign; the
  last writer wins and both payloads are identical because the archive is immutable per key.
- **No retained handles**: the extract directory is removed with `defer os.RemoveAll(dir)`; only
  plain Go values are cached.
- **Miss path**: `s.cfg.BlobStore.Get(ctx, planBlobKey, planSHA256)` → temp file → `plan.LoadArchive`
  → `planner.ScanVariableSchemas(ctx, loaded.ConfigDir)` → snapshot `Plan.Context()["var"]`.
- **BlobStore failure** → `500` `{"error":"…"}`; missing plan hash mismatch is surfaced by `Get`.

### Evidence hooks for tests

The cache is guarded by a `blob.Store` counter wrapper in `vars_fork_test.go`: three sequential
`GET`s for the same run must produce exactly one `Get(planBlobKey)`; inserting 129 distinct keys must
leave `len(planVarsEntries) == 128`.
