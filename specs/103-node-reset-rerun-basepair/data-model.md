# Data Model: Node Dispatch Base Pair

**Feature**: `103-node-reset-rerun-basepair`

## Persisted state — `persistedNodeState` (`node_actor_v1`)

Only the `Dispatch` member is relevant to this slice; all other fields keep their existing
semantics.

| Field | JSON | Type | Notes |
| :--- | :--- | :--- | :--- |
| `CurrentEpoch` | `current_epoch` | `uint64` | Incremented by `ResetForRerun` (unchanged). |
| `Status` | `status` | `NodeStatus` | Set to `PENDING` (unchanged). |
| `Dispatch` | `dispatch` | `*DispatchSpec` | Container of the base pair. |

## `DispatchSpec` base pair

| Field | JSON | Type | Invariant |
| :--- | :--- | :--- | :--- |
| `BasedSource` | `based_source,omitempty` | `string` | Resolved upstream ref (branch/tag) or commit SHA. |
| `BaseSHA` | `base_sha,omitempty` | `string` | Pinned commit SHA of `BasedSource`. |

**Invariant (blueprint §2)**: a reset with `ClearBaseSHA: true` clears `BaseSHA` and `BasedSource`
together, in one state write. Optional explicit `req.BaseSHA` / `req.BasedSource` overrides are
then applied independently *after* that clear, within the same write. Consequently a post-reset
state may legitimately carry only one non-empty member when the caller explicitly requested only
that member; it is never produced by the clear alone. A non-empty `BaseSHA` with a `BasedSource`
that does not contain that commit is an invalid state and is exactly the production failure this
bugfix lineage removes.

Derived rule for `ClearBaseSHA: true`: after the clear both fields are empty; afterwards any
explicit `req.BaseSHA` / `req.BasedSource` re-pins that side. Explicit values are trimmed; blank
values never overwrite.

## `ResetForRerunReq` (request-shaped input, no schema change)

| Field | JSON | Used by this slice |
| :--- | :--- | :--- |
| `BaseSHA` | `base_sha,omitempty` | Applied after the conditional clear. |
| `BasedSource` | `based_source,omitempty` | Applied after the conditional clear. |
| `ClearBaseSHA` | `clear_base_sha,omitempty` | Clears both pair members. |
| `ClearInterjections` | `clear_interjections,omitempty` | Unchanged behaviour. |
| `Reason` | `reason,omitempty` | Unchanged (audit/interjection context). |

## State transitions (base pair only, ordered `(BasedSource, BaseSHA)`)

```
(mergeBranch, shaMerge) --ClearBaseSHA:true, no override---------> ("", "")
(mergeBranch, shaMerge) --ClearBaseSHA:true + (src, sha)----------> (src, sha)
(mergeBranch, shaMerge) --ClearBaseSHA:true + sha only-----------> ("", sha)
(mergeBranch, shaMerge) --ClearBaseSHA:true + src only-----------> (src, "")
(mergeBranch, shaMerge) --ClearBaseSHA:false, no explicit--------> (mergeBranch, shaMerge)
(mergeBranch, shaMerge) --ClearBaseSHA:false + (src, sha)---------> (src, sha)
(mergeBranch, shaMerge) --ClearBaseSHA:false + sha only----------> (mergeBranch, sha)
(mergeBranch, shaMerge) --ClearBaseSHA:false + src only----------> (src, shaMerge)
```

Whitespace-padded explicit values are trimmed before application; whitespace-only values are
treated as absent, so the member keeps its post-clear value (empty when clearing, the existing
value otherwise).

All other `ResetForRerun` side effects (epoch bump, lease release, abort of `StatusRunning`
workers, checkpoint/QC/publication/approval/outcome clearing, card invalidation,
`ClearInterjections`) are orthogonal to the pair and remain unchanged.
