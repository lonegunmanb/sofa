# Contract: Rerun Recovery

## Acceptance

For a valid asynchronous/distributed rerun:

1. The Run state and complete pending cascade are durable.
2. The response reports acceptance and the reopened Run status.
3. The accepting call performs no Merge, Node, or Reconcile invocation after state persistence.
4. A recovery wake/reminder is requested.

## Recovery

Each recovery invocation:

1. Processes persisted pending rerun actions in acceptance order.
2. Removes only completed actions.
3. Retries failed actions on a later invocation.
4. Does not run normal graph planning or dispatch while pending actions remain.
5. Replays graph reconciliation once all actions are complete.

## Node Reset Fencing

`ResetForRerun` accepts an optional expected epoch. When the NodeActor is already at or beyond that epoch, it returns the current epoch and pending status without resetting again. Calls that omit the expected epoch retain the prior unconditional reset behavior.
