# Research: Non-Blocking Node Rerun

## Rerun path

- Decision: Move only async/distributed RerunNode side effects to the durable follow-up Reconcile path.
- Rationale: RerunNode currently calls OperatorIndex, MergeController.CancelByRun, NodeController.ResetForRerun, and Reconcile after saving state. Any of these can block the Dapr actor turn or trigger re-entry, while the existing async wake pattern already provides a separate actor invocation.
- Alternatives considered: launching a goroutine from RerunNode was rejected because it is not durable across restart and can outlive the request context; wrapping only selected RPCs in shorter deadlines was rejected because it still holds the actor turn and cannot resolve re-entry.

## Durable recovery

- Decision: Persist each accepted cascade as ordered pending cancellation and reset actions before waking Reconcile.
- Rationale: A restart can occur after acceptance and before every downstream actor reset. A persisted queue lets the recovery turn resume exactly where it stopped.
- Alternatives considered: reconstructing all resets from the reset Run records would lose target-only intent and cannot distinguish actions already completed.

## Reset idempotency

- Decision: Add an optional monotonic rerun sequence fence to ResetForRerun.
- Rationale: A crash can occur after a NodeActor commits a reset but before RunActor checkpoints the response. Replaying the same sequence without a fence would increment the node epoch twice, while an older delayed sequence must not reset a node after a newer acceptance.
- Alternatives considered: an expected post-reset epoch fence was rejected because it can falsely no-op when the RunActor's mirrored epoch is behind the authoritative NodeActor.

## Cold-activation planning

- Decision: Preserve the existing plan archive load during the acceptance turn for this surgical fix, and ensure all dependent actor RPCs move to the follow-up turn.
- Rationale: The archive supplies module and dynamic graph topology not fully represented by the lightweight persisted node records. The observed indefinite hang is caused by cross-actor side effects, not by local state/archive access.
- Alternatives considered: reconstructing the cascade solely from DependsOn was rejected because it risks diverging from existing dynamic/module cascade semantics.

## Direct-mode parity

- Decision: Keep direct in-process actors synchronous when no asynchronous relay/client mode is configured.
- Rationale: Existing tests and standalone callers rely on RerunNode returning after reconciliation. Production Dapr actors always configure ClientProvider/RelayPublisher, so the deadlock fix applies to the affected runtime without changing local embedding semantics.
