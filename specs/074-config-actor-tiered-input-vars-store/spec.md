# Feature Specification: `ConfigActor` isolated tiered `Input Variables` store

**Feature Directory**: `specs/074-config-actor-tiered-input-vars-store/`

**Blueprint**: `docs/stage6/074-config-actor-tiered-input-vars-store.md`

**Status**: Implemented (Stage 6)

## 1. Scope

Add a third, physically isolated persistence bucket to `ConfigActor` for HCL `Input Variables`
(JSON values with a sensitivity flag), exposed through four Actor RPCs and cleaned up together with
the existing container Env/Secret run scope.

In scope:

- `UpsertVars` — validate and atomically write one batch into exactly one tier.
- `DeleteVar` — delete one variable from one tier.
- `ListVars` — list one tier with write-only redaction for sensitive entries.
- `ResolveVarsForPlan` — overlay `Global -> Namespace -> Run` for server-side plan compilation.
- `DeleteRunScope` — additionally destroy `vars_store_v1.Runs[runID]`.

Out of scope: HTTP/REST endpoints (slice `075`), CLI, dashboard, HCL decoding of `variable`
blocks, and the existing Env/Secret `config_store_v1` semantics.

## 2. Operator Stories

1. **Set tiered input variables** — As an operator I can upsert one or many input variables into
   `global`, `namespace` or `run` scope in a single atomic request so a partially-invalid batch can
   never leave half-written state.
2. **List tiered input variables safely** — As an operator I can list a tier and see names, scope
   metadata and update timestamps; sensitive entries expose **metadata only** (no value, no mask,
   no length, no prefix) so a credential can never leak through the API or dashboard.
3. **Delete a variable or a run scope** — As an operator I can delete one variable from one tier
   without touching same-named variables in other tiers, and I can destroy an entire run scope so
   no run-scoped variables leak after the run is gone.
4. **Compile a plan with the effective variable set** — As the control plane I can resolve the
   effective variable map for a namespace/run pair, and I am told which names must be treated as
   sensitive even when a *lower-precedence-but-non-sensitive* tier overrode the value.

## 3. Frozen Invariants

- **INV-1 Physical isolation**: variables live under `vars_store_v1`; the Env/Secret store lives
  under `config_store_v1`. Same-named keys in the two stores are fully independent and MUST NOT
  produce `ErrKindConflict` or overwrite one another.
- **INV-2 Zero-clue redaction**: when `Sensitive == true`, the serialized `VarEntryView` MUST NOT
  contain a `value` key at all (no mask, no `<sensitive>` placeholder, no byte/char length, no
  prefix/suffix). `IsSet` stays `true` so the UI renders a locked state.
- **INV-3 Sticky cross-tier sensitivity**: if a name is sensitive in *any* tier considered by
  `ResolveVarsForPlan`, it MUST appear in `SensitiveNames` even if the tier that wins the value
  override is non-sensitive (068 alignment).
- **INV-4 Atomic batch upsert**: the whole batch is validated (name syntax, JSON validity,
  in-batch duplicates, sensitivity downgrade) before any mutation; exactly one state save per
  successful call.
- **INV-5 No silent downgrade**: an existing sensitive variable cannot be overwritten by a
  non-sensitive value in the same tier (`ErrKindConflict`); the operator must `DeleteVar` first.
  Upgrade (`false -> true`) and same-sensitivity overwrite are allowed.
- **INV-6 Run-scope cleanup**: `DeleteRunScope` deletes the matching `config_store_v1.Runs[runID]`
  **and** `vars_store_v1.Runs[runID]` entries, sums them into `DeletedCount`, and saves only the
  stores that actually changed (never creates an empty state key).
- **INV-7 Tier axes are independent**: `ResolveVarsForPlan` overlays
  `Global -> Namespace(NormalizeNamespace(req.Namespace)) -> Run(trim(req.RunID))`; a run lookup
  never requires (and never nests inside) a namespace.
- **INV-8 Value fidelity**: values are valid JSON documents of any type (string, number, bool,
  array, object) stored compactly; listing returns the compact JSON bytes unchanged for
  non-sensitive entries.

## 4. Acceptance Scenarios

1. Global `repo_url` as an Env (`env-val`) and a variable (`"hcl-val"`) both survive;
   `ListMetadata` returns `env-val` and `ListVars` returns `"hcl-val"`.
2. Listing sensitive `work_api_key` and sensitive object `auth_cfg` yields JSON with no `value`
   key, no plaintext fragment and no length field, with `sensitive == true, is_set == true`.
3. Writing sensitive then non-sensitive in the same tier fails with `ErrKindConflict`; after
   `DeleteVar` the non-sensitive write succeeds; upgrade and same-sensitivity overwrite succeed.
4. Global `a`/`secret_k(sensitive)`, namespace `dev` `a`/`b`, run `r1` `b` resolve to
   `a="ns"`, `b=99`, `secret_k="g-sec"` with accurate `SourceScopes` and
   `SensitiveNames == ["secret_k"]`; `DeleteRunScope("r1")` empties the run tier.
5. Invalid identifiers, empty/whitespace values and invalid JSON are rejected with
   `ErrInvalidVarValue`/`ErrInvalidKeyName`; every valid JSON kind is accepted and compacted.
6. Deleting a global variable leaves identically named namespace/run variables intact; deleting a
   missing variable returns `{deleted:false}` with no error.
7. A run with variables but no Env entries still produces `DeletedCount > 0` on
   `DeleteRunScope`; when both exist both are deleted and counted.
8. A globally-sensitive name overridden by a non-sensitive run value stays in `SensitiveNames`
   while `Values[name]` is the run value.

## 5. Failure Cases

- `nil` request → error (`config: <op> request is nil`) for every RPC, mirroring existing actor style.
- Unknown scope, missing `run_id` for run scope, or a non-empty namespace/run on global scope →
  `ErrInvalidScope` (reuses `normalizeAndValidateScope`).
- Duplicate name inside one batch → error; duplicate with conflicting sensitivity →
  `ErrKindConflict`.
- Malformed JSON / blank value → `ErrInvalidVarValue`; the error message never echoes the value.
- State manager unavailable or state I/O failure → wrapped error, no partial save.

## 6. Quality Gates

`gofmt -l .` clean, `go vet ./...`, `go test ./... -count=1`, and
`go test ./internal/actor/config/... -count=1 -race` all pass.
