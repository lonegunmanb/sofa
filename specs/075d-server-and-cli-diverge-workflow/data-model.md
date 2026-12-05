# Data Model — 075d

## 1. Actor-persisted state

### 1.1 `PersistedNodeOverride` (new, `internal/actor/run/types.go`)

```go
// PersistedNodeOverride is the operator-supplied HCL edit for one planned node of a diverged run.
type PersistedNodeOverride struct {
    OverlayHCL string               `json:"overlay_hcl"`
    Mode       diverge.OverrideMode `json:"mode"`
    MergedHCL  string               `json:"merged_hcl,omitempty"` // audited effective source
}
```

- `OverlayHCL` — the operator input exactly as submitted (audit trail, replayable against the
  immutable plan archive).
- `Mode` — `merge` (default) or `replace`, per `diverge.OverrideMode`.
- `MergedHCL` — the effective source produced by `diverge.ApplyHCLOverride` at the last dispatch;
  written for audit only and never re-parsed as authoritative input.

### 1.2 `persistedRunState` (extended)

| Field | Type | Notes |
|---|---|---|
| `NodeOverrides` | `map[string]PersistedNodeOverride` `json:"node_overrides,omitempty"` | keyed by canonical node address (`worker.impl`, `dynamic_worker.dyn["k"]`, `merge.integrate`) |

Deep-copied by the existing state clone/round-trip helpers (the map and each value are copied, no
shared slices).

### 1.3 `StartRunReq` (extended)

```go
NodeOverrides map[string]PersistedNodeOverride `json:"node_overrides,omitempty"`
```

Validation on `StartRun`:

1. every key is a canonical address of a node present in the plan (`ErrRunConflict` otherwise,
   naming the offending key);
2. every key must be inside the diverged reset subgraph — a key that matches a node listed in
   `SeededNodes` (or is a reused/`SUCCEEDED` node of the parent) is rejected
   (`ErrRunConflict`, "override for reused node ...").
3. `Mode` must be `merge` or `replace`.

### 1.4 Control-plane projections (additive)

| Type | Field | Source |
|---|---|---|
| `NodeRunSummary` | `BaseSHA string \`json:"base_sha,omitempty"\`` | `rec.BaseSHA` |
| `GetRunStateResp` | `NodeOverrides map[string]PersistedNodeOverride \`json:"node_overrides,omitempty"\`` | `st.NodeOverrides` |

Both are additive JSON fields: the Dapr actor DTO and the web client tolerate unknown fields.

## 2. Server DTOs (`internal/server/diverge_handlers.go`)

### 2.1 `NodeHCLResponse` — `GET /api/v1/runs/{run_id}/nodes/{node_id}/hcl`

```json
{
  "run_id": "run-1",
  "node_addr": "worker.impl",
  "kind": "worker",
  "hcl": "worker \"impl\" {\n  ...\n}\n",
  "has_work_head": true,
  "work_head_sha": "2222...",
  "base_sha": "1111...",
  "available_symbols": {
    "sandboxes": ["go_env"],
    "harnesses": ["copilot"],
    "model_providers": ["copilot_default"],
    "tools": [],
    "mcp_tools": [],
    "mcp_resources": [],
    "self_attrs": ["id", "address", "commit_sha", "diary"]
  }
}
```

- `kind` ∈ `worker` | `dynamic_worker` | `merge`.
- `hcl` is the *effective* source: the persisted `MergedHCL` when present, otherwise
  `diverge.ExportNodeHCL` over `plan.NodeSpec.Origin.Source` (dynamic shards supply the
  `workerspec.NamedWorkerItem`).
- `has_work_head` is `true` only when a committed head exists that differs from the node baseline,
  or when at least one checkpoint record exists.

### 2.2 `DivergeRunRequest` — `POST /api/v1/runs/{run_id}/nodes/{node_id}/diverge`

```json
{
  "namespace": "default",
  "base_mode": "work_head",
  "override_mode": "merge",
  "inline_hcl": "model = \"gpt-5\"",
  "override_file": "node.sofa.hcl",
  "overrides": { "worker.impl": "prompt = \"retry\"" },
  "envs": { "LOG_LEVEL": "debug" },
  "secrets": { "GITHUB_TOKEN": "..." }
}
```

| Field | Required | Validation |
|---|---|---|
| `namespace` | no (defaults to the source run's namespace) | must match the request namespace |
| `base_mode` | no (default `base`) | `base` \| `work_head` |
| `override_mode` | no (default `merge`) | `merge` \| `replace`; anything else is `422` |
| `inline_hcl` | no | applied to the target node |
| `override_file` | no | **the HCL body itself**, not a path: the CLI reads the file locally and ships its content, so the server never touches an operator path. Occupies the same slot as `inline_hcl` for the target node. |
| `overrides` | no | keyed by canonical address; every key must be inside the reset subgraph |
| `envs` | no | new-run scope |
| `secrets` | no | new-run run-scope only, never persisted in the response |

### 2.3 `DivergeRunResponse` — `201`

```json
{
  "run_id": "run-2",
  "parent_run_id": "run-1",
  "diverged_from_node": "worker.impl",
  "base_mode": "work_head",
  "namespace": "default",
  "status": "PENDING"
}
```

### 2.4 Error DTOs

| Status | Shape |
|---|---|
| `403` | `{"error": "<hostSandboxRejection>"}` |
| `404` | `{"error": "run not found"}` / `{"error": "node not found"}` |
| `409` | `{"error": "upstream node worker.plan is FAILED"}` |
| `422` (HCL) | `{"error": "invalid override for worker.impl", "diagnostics": [{"node_addr":"worker.impl","summary":"Unsupported argument","detail":"...","line":3,"column":1}]}` |
| `422` (env) | `{"error": "missing required environment keys", "missing_keys": ["GITHUB_TOKEN"]}` |
| `503` | `{"error": "branch anchoring is not configured"}` |

`diagnostics[].line`/`column` are 1-based and already relative to the submitted body (the
`WrapInlineBodyIfNeeded` line offset is subtracted by `internal/diverge`).

## 3. Reset-subgraph model

```
Upstream(n)  = transitive closure of NodeRunSummary.DependsOn (reverse edges ignored)
Downstream(n)= transitive closure of the forward edges rooted at n
ResetSet(n)  = {n} ∪ Downstream(n)
Reused       = { x | x ∉ ResetSet(n) ∧ status(x) == SUCCEEDED }
```

Only nodes with a `NodeRunSummary` participate; plan-local resource blocks never appear.

## 4. New-run seeding payload

| Field | Content |
|---|---|
| `SeededNodes` | `Reused` addresses |
| `SeededArtifacts` | artifact blobs of `Reused` nodes copied to `runs/<new>/...` |
| `SeededLedgerEntries` | `git.BranchEntry` for each anchored `sofa/base`/`sofa/work` ref under the new run id |
| `PinnedNodeBases` | `{target: {BaseSHA: work_head_sha | node BaseSHA}}` |
| `Lineage` | `{ParentRunID, DivergedFromNode, BaseMode}` |
| `NodeOverrides` | reset-set nodes only |

## 5. Persistence and cleanup

- `runs/<new>/plan/plan.sofaplan` is byte-identical to the source archive (`PlanSHA256` preserved),
  so `planCacheKey` still hits downstream caches.
- Artifact blobs and winning-round logs are copied under `runs/<new>/...` so deleting the source run
  cannot break the child (AC-6).
- Secrets supplied in the request live only in the new run scope and are removed if `StartRun`
  fails, so a rejected request leaves no residue.
