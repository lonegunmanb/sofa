# Contract: `NodeActor.ResetForRerun` Base Pair

**Feature**: `103-node-reset-rerun-basepair`
**Method**: `NodeActor.ResetForRerun(ctx, *ResetForRerunReq) (*ResetForRerunResp, error)`
**State key**: `node_actor_v1`
**Precondition**: `Dispatch` is non-nil with the pair `(mergeBranch, shaMerge)` pinned by a prior
`AdvanceForRework` (merge-conflict rework).

## Post-state table

Columns are ordered `(BasedSource, BaseSHA)` wherever a pair is shown. The request's explicit
values are applied independently *after* the `ClearBaseSHA` clear, within the same committed write.

| # | `ClearBaseSHA` | `req.BasedSource` | `req.BaseSHA` | `Dispatch.BasedSource` | `Dispatch.BaseSHA` |
| :-: | :--- | :--- | :--- | :--- | :--- |
| 1 | `true` | `""` | `""` | `""` | `""` |
| 2 | `true` | `srcNew` | `shaNew` | `srcNew` | `shaNew` |
| 3 | `true` | `""` | `shaNew` | `""` (stale `mergeBranch` dropped) | `shaNew` |
| 4 | `true` | `srcNew` | `""` | `srcNew` | `""` (stale `shaMerge` dropped) |
| 5 | `false` | `""` | `""` | `mergeBranch` (unchanged) | `shaMerge` (unchanged) |
| 6 | `false` | `srcNew` | `shaNew` | `srcNew` | `shaNew` |
| 7 | `false` | `""` | `shaNew` | `mergeBranch` (unchanged) | `shaNew` |
| 8 | `false` | `srcNew` | `""` | `srcNew` | `shaMerge` (unchanged) |

Rows 1–8 are asserted by `TestNodeActor_ResetForRerunClearBaseSHAClearsBasedSource` and
`TestNodeActor_ResetForRerunBasePairPrecedence`, including whitespace-padded and whitespace-only
input variants. Row 1 (the bare clear with no explicit values) is the blueprint §4 item 4 test
requirement. Rows 2–8 are additional feature-contract coverage for override precedence
(rows 2–4) and no-clear preservation (rows 5–8), specified by this feature's contract rather than
by the blueprint.

## Guarantees

- **G-1 (atomic clear, single write)**: With `ClearBaseSHA == true` and no explicit values, both pair
  members are empty in the committed document after exactly one `ResetForRerun` state save. A
  persisted state of `(mergeBranch, "")` or `("", shaMerge)` after a bare clear is impossible.
- **G-2 (re-pin precedence)**: Explicit values are trimmed and applied *after* the clear; non-blank
  values override their own member only, and whitespace-only values are treated as absent. After a
  clear, an absent override leaves that member empty — with no exception, so rows 3–4 hold. Without
  a clear, an absent override preserves the existing member. Overrides are applied independently
  and never combine a stale cleared member with an unrelated new one.
- **G-3 (no-clear preservation)**: With `ClearBaseSHA == false` and no explicit non-blank values, the
  pair is byte-for-byte preserved. Explicit non-blank values still apply independently.
- **G-4 (unchanged side effects)**: `CurrentEpoch` increments by exactly 1; `Status` becomes
  `PENDING`; a worker in `RUNNING` is aborted; the lease is released; checkpoints, QC ledger
  snapshot, pending publication, approval, and outcome are cleared; pending DecisionCards are
  invalidated; `ClearInterjections` still clears `PendingInterjections`.
- **G-5 (best-effort externals)**: Abort/slot-release/reminder failures do not fail the RPC and do
  not roll back the persisted pair (existing behaviour).

## Observability

The assertion surface is the *committed* `node_actor_v1` JSON document (`dispatch.based_source`,
`dispatch.base_sha`), read without consulting staged state, plus an exact `+1` state-save delta
across the reset and the `ResetForRerunResp` `(Epoch, Status)` fields.
