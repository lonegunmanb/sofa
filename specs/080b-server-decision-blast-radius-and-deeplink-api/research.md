# Research: 080b Server Decision Blast Radius & Deep-Link API

## R1 — Why `ParentDynamicAddr` needs an implicit aggregation edge

`076a` exports `DependsOn` (canonical upstream edges) and `ParentDynamicAddr` (the expanding
`dynamic_worker` / `serialized_worker`). For an expanded shard, `DependsOn` points at the *parent
placeholder* (e.g. `dynamic_worker.slices`), not at the parent's own downstream consumers. The
plan's `merge.main` depends on the parent address, not on each shard. Without an implicit
`child -> parent` edge, BFS from `dynamic_worker.slices["0"]` reaches nothing, so a stalled shard
that is physically preventing `merge.main` from running would be scored `blocking_count = 0` and
misclassified `P2`.

Adding `dependents[child] += parent` lets the traversal continue `child -> parent -> merge.main`.
The parent placeholder is traversed but not counted when it has expanded children (`expandedParent`
set), because the placeholder is not real pending work — counting it would inflate the radius for
every shard and make the sample list useless.

## R2 — Why only one `GetNodeState` is needed for a located card

A decision card lives in exactly one actor:

1. `RunActor.TrapDecisions` for host-owned gates (`merge` hosts, closed-PR workers), or
2. a single `NodeActor.DecisionCards` list.

`RunActor.TrapDecisions` is already part of `GetRunStateResp`, so one run read resolves the trap
case. Otherwise the canonical node address is derivable from `RunState.Nodes` (the caller may send a
pre-canonicalisation alias), so exactly one `GetNodeState` is enough. `ListDecisions` would fan out
across every node in the run (up to 80+ in the motivating case) to answer the same question, so it
is forbidden on this path. This is the difference between `O(nodes)` and `O(1)`.

## R3 — Why `WidgetHTML` is stripped from list/detail JSON

`080a` stores concept-map HTML in the `BlobStore` (up to 256 KiB) and keeps only
`has_widget`/`widget_blob_key`/`widget_sha256` in actor state. A list of dozens of cards therefore
must never inline `WidgetHTML`, or every board poll re-transfers megabytes and re-introduces the
actor/state bloat the offload removed. The server still needs a fallback for actors configured
without a blob store, which is why `WidgetHTML` is retained in memory and served by `/widget` only
when no blob key exists. `has_widget` is forced true before clearing so the UI knows a preview is
available.

## R4 — Ticket scope isolation

`previewTicketClaims` binds a ticket to `(run_id, artifact_id)`. Reusing the same signer with the
resource key `"decision-widget:"+card_id` means:

- an artifact ticket for `artifact-1` verifies only against `(run, "artifact-1")`, never against
  `(run, "decision-widget:card-1")`;
- a widget ticket for `card-1` never authorises artifact content;
- cross-run and cross-card reuse fails the `RunID`/`ArtifactID` claim equality check.

No changes to `auth.go` are required.

## R5 — Priority is topology-derived, never client-supplied

`080a` deliberately does not expose a priority field to the model. The score must be a pure
function of the current DAG, so `080b` recomputes it on every read from `RunState.Nodes`. Trap kinds
are always `P0`; `soleBlockerOfMerge` and `blocking_count >= 3` capture the two remaining
"production-stopping" shapes. `security`/`architecture` categories are promoted to `P1` because a
wrong answer there is expensive even when little is topologically blocked.

## R6 — Deterministic samples and sort

`blocking_nodes` is capped at four and sorted alphabetically after BFS, so repeated polls return
the same preview regardless of map iteration. The board sort is a total order
(`priority`, `blocking_count` desc, `created_at` asc, `card_id` asc) so two clients polling at
different times see the same queue.
