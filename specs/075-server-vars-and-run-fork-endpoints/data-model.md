# Data Model: server vars and run fork

**Feature Directory**: `specs/075-server-vars-and-run-fork-endpoints/`

## LambdaVarsView

Public JSON of `GET /api/v1/vars` and `PUT /api/v1/vars`.

| Field | Type | Notes |
|-------|------|-------|
| `scope` | `string` | `global`, `namespace`, `run` |
| `namespace` | `string` | `default` when omitted |
| `run_id` | `string` | empty unless `scope=run` |
| `vars` | `VarEntryView[]` | ordered name ascending |

`PUT` responds `{ "updated": ["a", "b"] }`; `DELETE` responds `{ "deleted": true }`.

## RunVariableItemView

| Field | Type | Null semantics |
|-------|------|----------------|
| `name` | `string` | required |
| `kind` | `string` | `""` for index-only custom vars |
| `type_expr` | `string` | `""` for index-only custom vars |
| `description` | `string` | `""` when absent |
| `sensitive` | `bool` | always present |
| `nullable` | `bool` | always present |
| `has_default` | `bool` | always present |
| `is_custom` | `bool` | stored but undeclared |
| `is_set` | `bool` | stored, in-snapshot, or non-null default |
| `source_scope` | `string` | `plan_snapshot` \| `run` \| `namespace` \| `global` \| `hcl_default` \| `unset` |
| `value` | `json.RawMessage` | `null` **always** when `sensitive` |

`kind` values come from `planner.VariableUIKind` (`string`, `number`, `bool`, `list`, `object`, ...).

## RunVariablesResponse

| Field | Type |
|-------|------|
| `run_id` | `string` |
| `namespace` | `string` |
| `plan_sha256` | `string` (may be empty) |
| `vars` | `RunVariableItemView[]` |

## ForkRunRequest

| Field | Type | Validation |
|-------|------|------------|
| `namespace` | `string` | optional; normalized by `config.NormalizeNamespace` |
| `persist_scope` | `string` | `""`\|`none`\|`namespace`\|`global` |
| `vars` | `map[string]json.RawMessage` | raw HCL literal per variable name |
| `new_custom` | `config.VarInput[]` | `name`, `value`, `sensitive` |

`persist_scope` values `run` or any other string → `400`.

## ForkRunResponse

| Field | Type |
|-------|------|
| `run_id` | `string` |
| `namespace` | `string` |
| `status` | `string` |
| `plan_sha256` | `string` |

## planVarsEntry (in-memory, immutable)

| Field | Type | Notes |
|-------|------|-------|
| `schemas` | `[]planner.VariableSchema` | scanned spine |
| `snapshot` | `map[string]json.RawMessage` | `Plan.Context()["var"]`, unmarked, JSON |
| `marked` | `map[string]bool` | snapshot names whose value was deeply sensitive |
| `planSHA256` | `string` | cache provenance for tests |

Cache invariants: keyed by `PlanSHA256` when non-empty, else `PlanBlobKey`; `<=128` entries; FIFO
eviction; only immutable data retained; no `*os.File`, no extracted directory.

## Storage tiers (unchanged, owned by `ConfigActor`)

| Tier | Scope | Actor key |
|------|-------|-----------|
| Global | `scope=global` | `vars_store_v1` field `global` |
| Namespace | `scope=namespace` | field `namespaces.<ns>` |
| Run | `scope=run` | field `runs.<run_id>` |

Fork may write only `namespace` / `global`; run scope is never persisted by fork.
