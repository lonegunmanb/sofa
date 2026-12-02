# Research: Merge Actor to Run Actor Handoff Recovery

## Decision: Keep transition semantics in `internal/protocol`

**Rationale**: The prerequisite slice already provides exhaustive outbox and merge transition tables plus independent step-context creation. Re-encoding transitions in actors would violate the single-source-of-truth requirement.

**Alternatives considered**: Branching directly on ticket statuses inside each actor. Rejected because duplicate, stale, and retry behavior would drift between the two actors.

## Decision: Use a merge-local acknowledgement DTO

**Rationale**: `run` imports `merge`, so `merge` cannot import `run.OnMergeCandidateResultResp` without an import cycle. A small merge-owned acknowledgement result can carry the same wire semantics and be classified into `protocol.AckVerdict`.

**Alternatives considered**: Return only `error`. Rejected because it cannot distinguish accepted, duplicate, and stale/deleted acknowledgements.

## Decision: Persist notices before delivery

**Rationale**: Existing fire-and-forget notification loses the only copy on transport failure. Appending the notice in the same state save as the terminal ticket guarantees replay.

**Alternatives considered**: Reconstruct notices from history on reminder wake. Rejected because the exact failure/rework payload and delivery ordering must remain stable.

## Decision: Detach production delivery with an actor reminder

**Rationale**: Worker reports must return after local persistence. A ten-millisecond reminder starts a new serialized actor turn for acknowledgement delivery; the five-second period supplies retries.

**Alternatives considered**: A goroutine outside the actor turn. Rejected because it violates Dapr actor serialization and loses durable retry.

## Decision: Track candidates separately from the legacy string mirror

**Rationale**: A structured track binds request identity, source epoch, target source epoch, and rework inputs to the protocol state. `EnqueuedSources` remains a compatibility projection.

**Alternatives considered**: Keep only strings. Rejected because it cannot prove idempotent epoch advancement or distinguish duplicate deliveries.

## Decision: Query the merge actor for the authoritative tip on non-shared completions

**Rationale**: Notification order is not commit order. The merge actor owns `LatestTargetSHA`; the Run actor must not infer recency from an opaque SHA or a delayed notice.

**Alternatives considered**: Always trust the notice SHA. Rejected because delayed notices regress the tip. Ignore all non-empty newer notices. Rejected because valid forward progress would be lost.

## Decision: Finalize merge completion before the generic PAUSING transition

**Rationale**: Planned pause waits for in-flight work. A completed merge with no remaining in-flight candidates must be allowed to settle the Run instead of transitioning to `PAUSED`.

**Alternatives considered**: Let the normal Reconcile loop continue dispatching during `PAUSING`. Rejected because planned pause must not start new work.
