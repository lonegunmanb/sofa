# Issue 133 — Default `merge.max_reworks` to the number of upstream branches being merged

## Problem
When `max_reworks` is omitted on a `merge` block, the schema currently hard-codes `2`,
even when the merge integrates 3 or more upstream sources. Users must repeat the source
count manually to allow each upstream to be reworked.

## Requirements
1. Omitted `max_reworks` defaults to `len(branches)` (the number of upstream sources being merged):
   - Static source lists known at plan time resolve to their element count (2, 3, 5, ...).
   - Dynamic / apply-time source expressions (e.g. referencing `dynamic_worker`, `concat(...)`,
     or unknown values) retain the omitted marker (`MaxReworksSet == false`) so apply-time
     materialization derives the default from `len(resolvedBranches)`.
2. Explicit `max_reworks` (including `0` and `1`) is always honoured and never overwritten.
3. Backward compatibility: archived plans omitting `max_reworks`/`max_reworks_set` derive the
   default from the merge node's planned/resolved source count in `lookupMergeMaxReworks`,
   falling back to `2` only when no count is available.
4. Keep `internal/merge/spec`, `internal/planner`, `internal/applyeval`, `internal/diverge`,
   `internal/actor/run` and `docs/hcl-contract.md` consistent.

## Acceptance
- Static 2/3/5-source merges without `max_reworks` materialize with 2/3/5.
- Dynamic source merges compute the default once sources resolve at apply time.
- Explicit `0`/`1` overrides survive decode, plan export, apply materialization and diverge.
- `RunActor` merge rework enforcement uses the effective resolved branch count.
