# Research: server vars and run fork

**Feature Directory**: `specs/075-server-vars-and-run-fork-endpoints/`

**Blueprint**: `docs/stage6/075-server-vars-and-run-fork-endpoints.md`

All deltas below were verified against the checked-out source; none is silently diverged.

## D1. `specpkg.HasSensitiveMark` does not exist

The blueprint uses `specpkg.HasSensitiveMark(value)`. The canonical helper is
`internal/spec.IsSensitive(value)` (`internal/spec/cty.go`), which returns
`value.HasMarkDeep(golden.SensitiveMark)`. `internal/spec` is imported as `specpkg` in
`internal/planner/vars_schema.go`; the server uses the same alias.

## D2. `sofacfg.LoadDirectoryContext` import alias

`internal/config` would collide with `internal/actor/config` (already imported as `config` in
`internal/server/handlers.go`). The recompile path therefore imports

```go
hclconfig "github.com/lonegunmanb/sofa/internal/config"
```

and calls `hclconfig.LoadDirectoryContext(ctx, loaded.ConfigDir)`, which returns
`config.Loaded{Blocks}` so `planner.NewSofaConfig(...).Init(hclLoaded.Blocks)` receives the same
`[]*golden.HclBlock` the CLI planner uses.

## D3. Plan blob key

The real key is `runs/<run_id>/plan/plan.sofaplan` (see `handleCreateRun` and
`server_integration_test.go`), **not** `runs/<run_id>/plan.sofaplan` as printed in the blueprint's
Step 4. `blob.ValidateKey` is applied to the fork key too.

## D4. `Backend.ResolveVarsForPlan` already merges all tiers

`ConfigActor.ResolveVarsForPlan` applies `Global -> Namespace -> Run` in one call and returns
`Values`, `SensitiveNames` (sticky across tiers) and `SourceScopes`. The server MUST NOT read
`vars_store_v1` itself and MUST NOT merge tiers a second time.

## D5. Sensitive plan variables need a value seam, not a key seam

`ResolvedEnv` maps env-ref **names** to values and `SecretKeys` names which of those are secrets.
HCL `variable` values are not in `ResolvedEnv` and MUST NOT be (putting them there would inject them
into the container environment). Slice `068`'s `buildRequestRedactor` only accepts values, so this
slice adds the minimal `SecretValues []string` seam:

- `node.DispatchSpec.SensitiveVarValues` / `node.StartOrResumeReq.SensitiveVarValues`
- `daemon.StartNodeRequest.SecretValues`
- `buildRequestRedactor(secretKeys, resolvedEnv, auth, providers, secretValues)` appends them to the
  same `redact.New` value list

`mergeDispatchSpec` and `cloneDispatchSpec` copy the new slice; `buildDaemonStartNodeRequest`
forwards it.

**Collection semantics (verified, differs from a naive `HasMarkDeep` walk).** `spec.IsSensitive` /
`Value.HasMarkDeep` reports `true` for an *unmarked ancestor* of a marked leaf, so recursing with
`IsSensitive(value)` as the inherited flag collects unmarked siblings too (a top-level
`cty.ObjectVal` containing one marked leaf makes the whole object "sensitive"). The collector
therefore inherits only a **direct** mark (`value.HasMark(golden.SensitiveMark)`), unmarks just the
current level (`Unmark`, not `UnmarkDeep`, so children keep their own marks), and skips null,
unknown and empty-string leaves.

## D6. Merge dispatch is out of scope for the value seam

`internal/actor/merge` builds `daemon.RunMergeCandidateRequest` from a `CandidateTicket` that carries
no loaded `*plan.Plan`, and `internal/actor/merge` is not in this slice's writable set. The merge
request therefore keeps its existing `SecretKeys` behaviour; only node dispatch gains `SecretValues`.
This is recorded as an explicit limitation, not an omission.

## D7. Host-sandbox status code

The blueprint's Step 3 says "403 / 400" for the host sandbox gate. `handleCreateRun` (post-`061`)
returns `422 Unprocessable Entity` with the message
`sandbox runtime "host" is only allowed in single-node "sofa server dev" mode`. The slice task
instruction requires the same behaviour as `handleCreateRun`, so fork returns **422** with that exact
message.

## D8. Cache needs the mark-sensitivity of the snapshot

`Plan.Context()` values are `cty.Value`s that can carry `golden.SensitiveMark`. JSON marshalling drops
marks, so a pure `map[string]json.RawMessage` cache cannot answer `spec.IsSensitive`. The cache entry
therefore also stores the set of snapshot names whose value was deeply marked sensitive. This is an
additive, read-only field; the cached payload stays immutable and bounded.

## D9. Custom (index) variables

A variable stored in `ConfigActor` but not declared in `*.sofa.hcl` has no schema, therefore no
`kind`/`type_expr`/`has_default`. The view emits these entries after the schema spine, sorted by name,
with empty `kind` and `type_expr`, and `is_custom = true`. Values are still subject to zero-clue
redaction.

## D10. Fork snapshot sensitivity detection

Sensitivity during fork persistence/merge is classified from three sources: the scanned
`VariableSchema.Sensitive`, `ResolveVarsForPlan.SensitiveNames`, and `new_custom[].Sensitive`. This
matches the GET zero-clue OR-rule so the two endpoints agree.

## D11. `modules_directory` guard

`planner.NewSofaConfig.ModulesDirectory` must only be set when `loaded.ModulesDir` contains at least
one sub-directory entry. A workflow that places relative modules under `config/modules/...` produces
an empty `ModulesDir` in the archive; passing a non-empty value would make the planner resolve an
empty module cache directory. Verified against `docs/stage6/075` Step 3 and `internal/plan/archive.go`.

## D12. Error redaction

HCL diagnostics can embed expression fragments. The fork handler derives the known sensitive string
leaves from the merged variable map (schema-sensitive names + `SensitiveNames` + `new_custom`) and
passes them through `redact.New(...).Scrub(...)` before writing the `422` error text.

## D13. `source_scope` precedence is stored-tier first

The blueprint only pins the *value* precedence for display. For `source_scope` the implementation
reports the stored tier first (`run` -> `namespace` -> `global`, taken from
`ResolveVarsForPlan.SourceScopes`), then `plan_snapshot` when only the compiled `var` object carries
the variable, then `hcl_default` when the schema declares a default, and finally `unset`. A stored
override therefore must win over a compiled `variable` default; otherwise the endpoint would report a
value the run does not actually execute with. This is also why the integration test expects the
namespace value `eu-west-1` rather than the compiled default `us-east-1`.

## D14. Plan fixtures need a `sandbox` block (test-only note)

`planner` rejects a worker without a sandbox: `worker.<name> requires a sandbox, but the root module
declares no sandbox block`. Every HCL fixture in `vars_fork_test.go` therefore declares
`sandbox "sb" { runtime = "podman" image = "alpine:latest" }` (or `runtime = "host"` for the
host-sandbox gate test) and binds it on each worker.

## D15. Empty `for_each` module expansion panics inside `planner` (pre-existing, not fixed here)

`planner.normalizeForEachModuleVariables` assigns `modMap = existing.AsValueMap()` and `cty`'s
`AsValueMap` returns `nil` for a zero-attribute object. When *every* `for_each` module expands to
empty, the first `EvalContext` stores `cty.EmptyObjectVal` under `module` and the second call panics
with `assignment to entry in nil map`. `internal/planner` is outside this slice's writable set, so
the fork fixture uses `for_each = toset(var.enable_opt ? ["1"] : ["0"])`, which always expands to
exactly one instance and still exercises "the fork materializes a module the origin plan did not
have". The panic is reported here for a dedicated `planner` slice.

## D16. Redaction coverage of the new seam

`buildRequestRedactor` feeds three consumers from one `*redact.Redactor`: the streaming log pipeline,
the archived `.jsonl` and the node outcome report. Extending it with `SecretValues` therefore covers
all three at once. `internal/worker/daemon/daemon_test.go::TestWorkerDaemon_RedactsSensitivePlanVarValues`
asserts the stream, the archive and the report, and
`internal/actor/node/node_test.go::TestNodeActor_ForwardsSensitiveVarValuesOutOfEnv` asserts the value
reaches `StartNodeRequest.SecretValues` while never appearing in `ResolvedEnv`.

## D17. `new_custom` sensitivity classification and scalar JSON decoding (QC round 1)

The fork error-redaction contract requires every sensitive input to be scrubbed from a `422`
diagnostic, and `new_custom[]` is a first-class input channel. Two defects were found and fixed:

1. `forkVarSensitivity` classified only the HCL schema, the compiled snapshot marks, the stored
   `SensitiveNames` and `body.Vars`. A `new_custom` entry with `sensitive: true` was therefore never
   classified, and `forkSensitiveValues` skips any merged value whose name is absent from that map —
   so the plaintext could reach the compile diagnostic. The classifier now takes
   `newCustom []config.VarInput` and marks every `input.Sensitive` name. It runs before
   `Backend.UpsertVars` persistence and before `forkSensitiveValues`, so both the persisted entry
   (`Sensitive: true`) and the 422 scrubber agree.
2. `parseJSONValue` called `ctyjson.Unmarshal(raw, cty.DynamicPseudoType)`, but `ctyjson` only
   accepts JSON *objects* for `DynamicPseudoType` (`missing expected {`). Every scalar variable value
   — the common case — therefore failed to decode, `forkSensitiveValues` collected nothing, and the
   redactor was a no-op. The helper now infers the concrete type with `ctyjson.ImpliedType` before
   decoding, so strings, numbers and bools round-trip correctly.

`internal/server/vars_fork_test.go::TestForkRunRedactsSensitiveNewCustomValuesFromCompileDiagnostics`
is the regression guard: a sensitive `new_custom` value is routed through `file()` (which echoes its
path argument verbatim) to provoke a compile diagnostic, and the test asserts the `422` body never
contains the plaintext while the non-sensitive sibling value remains readable for debugging.
