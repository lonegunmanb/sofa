# Contract: fork handoff and redaction

**Feature**: `075-server-vars-and-run-fork-endpoints`

## POST /api/v1/runs/{run_id}/fork

Request body:

```json
{
  "namespace": "default",
  "persist_scope": "namespace",
  "vars": { "parallelism": 4 },
  "new_custom": [{ "name": "extra", "value": "\"x\"", "sensitive": false }]
}
```

| Field | Type | Rules |
|-------|------|-------|
| `namespace` | string | optional; default = source run namespace |
| `persist_scope` | string | `""`, `none`, `namespace`, `global`; anything else → 400 |
| `vars` | map[string]json.RawMessage | raw HCL literal (string must be JSON-quoted) |
| `new_custom` | `config.VarInput[]` | `name`, `value`, `sensitive` |

Response `201`: `{"run_id":"run-…","namespace":"…","status":"…","plan_sha256":"…"}`.

### Status codes

| Status | Condition |
|--------|-----------|
| 201 | new run created and started |
| 400 | invalid body, invalid var name/value, `ErrInvalidScope`, or `persist_scope` unsupported |
| 401 | unauthenticated |
| 404 | source run unknown |
| 409 | `ErrKindConflict` while persisting |
| 422 | HCL diagnostic, `Init`/`RunPlan`/`SaveArchive` failure, host sandbox outside dev mode, missing preflight env/secret |
| 500 | archive/blob/`StartRun` failure after retries |

### Step contract

1. Load run state (404) and the archive (cache or miss path from `run-vars.md`).
2. `persist_scope` `namespace|global`: classify sensitivity from
   `schema.Sensitive ∪ SensitiveNames ∪ new_custom[].Sensitive`, call `Backend.UpsertVars`.
   Run scope is **never** persisted.
3. Merge base: `ResolveVarsForPlan{Namespace: targetNS}` with **empty** `RunID` (old run-scoped
   secrets must not be inherited); then restore original snapshot values that are still absent and
   not overridden; then overlay request `vars`; then `new_custom`.
4. Write `fork.auto.sofavars.json` (`0600`) into a private temp variable directory. golden globs
   `*.auto.sofavars.json` from `VarConfigDir`.
5. `hclconfig.LoadDirectoryContext` → `planner.NewSofaConfig{Directory: loaded.ConfigDir,
   ModulesDirectory: guarded, BundlePath: "config", VarConfigDir: &varDir,
   IgnoreUnknownVariables: true}` → `Init` → `RunPlan` → `ExportPlan{PluginLock,
   RequirePluginLock: lock != nil && len(lock.Plugins) > 0}` → `plan.SaveArchive`.
6. `modules_directory` is set to `loaded.ModulesDir` only when it contains at least one
   sub-directory entry; otherwise `""`.
7. Host sandbox gate reuses `planHasHostSandbox(newPlanned)`; outside `s.cfg.DevMode` → `422`
   `sandbox runtime "host" is only allowed in single-node "sofa server --dev" mode`.
8. `config.ExtractPlanEnvRefs(newPlanned)` → `Backend.PreflightCheck{Namespace: targetNS,
   RunID: newRunID, RequiredKeys}`; missing → `422`, evaluated in the **new** run scope.
9. Upload to `runs/<newRunID>/plan/plan.sofaplan`; `Backend.StartRun` with `s.cfg.RunDefaults`;
   `201`. On `StartRun` failure the uploaded blob is deleted.
10. Old run-scoped env/secrets are never copied.

### Error redaction

Known sensitive string leaves from the merged map (`schema.Sensitive`, `SensitiveNames`,
`new_custom[].Sensitive`, and deeply-marked snapshot values) are scrubbed out of any compile error
text via `redact.New(...)` before the `422` body is written.

## Redaction handoff (slice 068 linkage)

### Node → daemon value seam

```
RunActor.prepareWorkerDispatchLocked
    loaded.Plan.Context()["var"]  --walk objects/maps/lists/sets/tuples, UnmarkDeep(), AsString()-->
    node.StartOrResumeReq.SensitiveVarValues []string
        NodeActor.mergeDispatchSpec -> DispatchSpec.SensitiveVarValues
            buildDaemonStartNodeRequest -> daemon.StartNodeRequest.SecretValues
                buildRequestRedactor(... req.SecretValues) -> redact.New(values)
                    log pipeline emit + persisted metadata scrubber
```

### Contract clauses

1. `SensitiveVarValues` is a **value** list, never merged into `ResolvedEnv` (that would export HCL
   variable values into the container environment).
2. Only deeply marked (`golden.SensitiveMark`) string leaves are collected; deep marks are removed
   with `UnmarkDeep()` before `AsString()` so marked containers cannot panic.
3. `redact.New` drops values shorter than 4 bytes; this is inherited behaviour and accepted.
4. `cloneDispatchSpec` MUST deep-copy the slice so actor state snapshots cannot alias.
5. `mergeDispatchSpec` takes the incoming list when non-empty.
6. The persisted `.jsonl` transcript and node metadata are scrubbed with the same redactor.
7. Merge-worker dispatch (`internal/actor/merge`) is out of this slice's writable set and keeps
   `SecretKeys`-only redaction; recorded as a known limitation in `research.md` (D6).
