# Contract: `ConfigActor` Input Variables RPCs

All methods are members of `ConfigActor` (Dapr actor, singleton ID `global`) and are mirrored as
function fields on `ClientStub`. Every method returns an error instead of a partial result.

## `UpsertVars(ctx, *UpsertVarsReq) (*UpsertVarsResp, error)`

**Preconditions**

- `req != nil`, otherwise `config: upsert vars request is nil`.
- Scope validated by `normalizeAndValidateScope` (`ErrInvalidScope` on violation).
- Each `entry.Name` passes `ValidateKeyName` (`ErrInvalidKeyName`).
- Each `entry.Value`, after `bytes.TrimSpace`, is non-empty and `json.Valid`, otherwise
  `ErrInvalidVarValue` (message contains no value text).
- No duplicate `name` inside `entries`; duplicates with differing `sensitive` yield
  `ErrKindConflict`.
- No existing entry in the same scope with `Sensitive == true` overwritten by `sensitive == false`
  (`ErrKindConflict`).

All validation runs before any mutation, and exactly one `Save` occurs on success.

**Postconditions**

- Entries written compactly (`json.Compact`) and deep-copied; `UpdatedAt = time.Now().UTC()`.
- Response `updated` is the sorted list of written names.

## `DeleteVar(ctx, *DeleteVarReq) (*DeleteVarResp, error)`

- Scope/name validated like `UpsertVars`.
- Deletes exactly one name from exactly one tier; other tiers with the same name are untouched.
- Missing name → `{ "deleted": false }`, no error, no state write.
- Empty tiers are removed from state (`Namespaces`/`Runs` entry deleted).

## `ListVars(ctx, *ListVarsReq) (*ListVarsResp, error)`

- Returns `vars` sorted by `Name` (stable), never `nil`.
- Non-sensitive entry: `value` is the compact JSON document.
- **Sensitive entry: `Value` is `nil`**, so the marshalled object has **no `value` key** — no mask,
  no placeholder, no length, no prefix or suffix. `sensitive == true` and `is_set == true`.
- Response echoes the normalized `scope`/`namespace`/`run_id`.

## `ResolveVarsForPlan(ctx, *ResolveVarsForPlanReq) (*ResolveVarsForPlanResp, error)`

- Applies `Global`, then `Namespaces[NormalizeNamespace(req.Namespace)]`, then
  `Runs[trim(req.RunID)]` when the run ID is non-empty. Namespace and run are independent axes; a
  run lookup never requires a namespace.
- `Values[name]` = winning tier's compact JSON value; `SourceScopes[name]` = winning tier.
- `SensitiveNames` = sorted, deduplicated union of names sensitive in **any** applied tier,
  regardless of which tier wins the value. A sensitive global variable overridden by a
  non-sensitive run value still appears here.
- The `values` map is always non-nil (possibly empty).

## `DeleteRunScope(ctx, *DeleteRunScopeReq) (*DeleteRunScopeResp, error)`

- `run_id` is required after trimming, otherwise `ErrInvalidScope`.
- Deletes `config_store_v1.Runs[runID]` and `vars_store_v1.Runs[runID]` (each only if present) inside
  one critical section.
- `DeletedCount` is the sum of removed Env+Secret entries and removed input variables.
- Only stores that actually changed are saved; an absent store is never created.

## Error handling summary

| Condition | Error |
|-----------|-------|
| `nil` request | plain `error` per method |
| Invalid scope / missing run ID / qualifier on global scope | `ErrInvalidScope` |
| Invalid identifier | `ErrInvalidKeyName` |
| Blank or malformed JSON value | `ErrInvalidVarValue` |
| In-batch duplicate, downgrade attempt | `ErrKindConflict` (duplicate plain-text names wrap it) |
| State manager unavailable / I/O failure | wrapped `error`, no partial save |
