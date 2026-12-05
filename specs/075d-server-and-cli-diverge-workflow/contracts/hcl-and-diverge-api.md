# Contract — HCL & Diverge HTTP API

Both routes are registered on the authenticated router group (bearer token / dashboard session),
exactly like `/runs/{run_id}/nodes/{node_id}/logs`.

Prefix: `/api/v1`

---

## `GET /runs/{run_id}/nodes/{node_id}/hcl`

Returns the effective HCL block for one node plus the symbol tables the editor offers.

**Path parameters**

| Name | Notes |
|---|---|
| `run_id` | owner run; `%`-encoded by the client |
| `node_id` | canonical node address: `worker.impl`, `dynamic_worker.dyn["k"]`, `merge.integrate` |

**Responses**

| Status | Body |
|---|---|
| `200` | `NodeHCLResponse` (see `data-model.md` §2.1) |
| `404` | `{"error":"run not found"}` or `{"error":"node not found"}` |
| `409` | `{"error":"node worker.impl is not divergable"} ` — kind is not `worker`/`dynamic_worker`/`merge` |
| `422` | `{"error":"...","diagnostics":[...]}` — the stored override no longer parses against the plan |
| `503` | `{"error":"..."}` — plan archive unavailable |

**Behaviour**

1. `Backend.GetRunState` → `404` when absent; resolve the node summary → `404` when absent.
2. `Backend.GetNodeState` supplies `Checkpoints` for `has_work_head`/`work_head_sha`.
3. Plan archive is loaded through the bounded `planArchiveCache` keyed by `planCacheKey(state)`; a
   second call for the same run performs **no** blob I/O.
4. `diverge.SymbolsFromPlan(plan)` → `available_symbols`.
5. Source text is the persisted `MergedHCL` when present, else `diverge.ExportNodeHCL` over
   `plan.NodeSpec.Origin.Source` (dynamic shards pass the `NamedWorkerItem`).
6. The body never contains resolved `env`/`secret` values.

---

## `POST /runs/{run_id}/nodes/{node_id}/diverge`

Creates a self-contained new run from one node of `run_id`.

**Request body** — `DivergeRunRequest` (see `data-model.md` §2.2). Undecodable JSON is `400`;
unrecognised members are ignored so the frontend can add fields without a server deploy.

**Guard order (must not be reordered)**

| # | Guard | Status |
|---|---|---|
| 1 | run exists | `404` |
| 1 | node exists in the run | `404` |
| 1 | node exists in the compiled plan | `404` |
| 1 | node kind is `worker`/`dynamic_worker`/`merge` | `422` |
| 1 | every transitive upstream is `SUCCEEDED` | `409` naming all unfinished nodes |
| 1 | `base_mode` parses | `422` |
| 1 | `override_mode` parses (empty ⇒ `merge`) | `422` |
| 1 | `base_mode=="work_head"` implies a work head exists | `409` |
| 2 | every `overrides` key inside `{target} ∪ downstream` | `422` |
| 3 | `diverge.ApplyHCLOverride` preflight (incl. `upstream`/`terminate_tool_id`/`artifact` tamper guards) | `422` + `diagnostics` |
| 4 | no effective `sandbox.runtime == "host"` unless `DevMode`/`AllowHostSandbox` | `403` |
| 5 | `Backend.PreflightCheck` over the target namespace + global + request envs/secrets | `422` + `missing_keys` |
| — | `BranchAnchorer` configured (server precondition, **not** a request guard) | `503` |

The `BranchAnchorer` check is deliberately **last**: an unconfigured anchorer is a server-side
misconfiguration, so it must never mask a `404`/`409`/`422`/`403` that actually describes the
request. No side effect runs before it, so a valid request against such a server still fails safely
with `503`.

**Success** — `201`

```json
{"run_id":"run-record","parent_run_id":"run-1","diverged_from_node":"worker.impl",
 "base_mode":"work_head","namespace":"default","status":"PENDING"}
```

**Side effects (ordered)**

1. `newRunID = "run-" + uuid.NewString()`.
2. Copy `runs/<src>/plan.sofaplan` → `runs/<new>/plan.sofaplan` (identical bytes / `PlanSHA256`).
3. `errgroup.SetLimit(8)`: copy artifact blobs and winning-round logs
   `daemon.NodeLogBlobKey(src, addr, rec.CurrentEpoch)` → `daemon.NodeLogBlobKey(new, addr, 1)`
   for every `addr ∉ ResetSet ∧ status == SUCCEEDED`.
4. Group anchors by `repo_url`; one `AnchorBranchesAtCommits` per repository with
   `sofa/base/<new>/<addr> → rec.BaseSHA`, `sofa/work/<new>/<addr> → rec.CommitSHA`, plus the
   target baseline (`work_head_sha` or `rec.BaseSHA`).
5. `Backend.StartRun{SeededNodes, SeededArtifacts, SeededLedgerEntries, PinnedNodeBases, Lineage,
   NodeOverrides, Envs}`. Request `Secrets` are written to the **new** run scope only.
6. On any failure after step 2, copied blobs / anchors / secrets are cleaned up best-effort and the
   error is returned through `redactText`.

**Never** copied: the source run's `RunOverrides`, its `ScopeRun` secret entries, its epoch state,
its diary.

---

## Error scrubbing

Every error path funnels through `redactText(text, secrets)` where `secrets` is the union of the
request `secrets` values; a `500` never echoes a payload.
