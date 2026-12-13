# Data Model: Non-Blocking Node Rerun

## Pending Rerun Cascade

Represents one accepted rerun whose downstream side effects have not all completed.

- Run ownership: exactly one RunActor state
- Target address
- Target reason
- Ordered merge cancellation actions
- Ordered node reset actions
- Target clear-conversation intent
- Monotonic acceptance identifier

The pending cascade is persisted in acceptance order. A later accepted rerun is appended and never overwrites an earlier uncompleted cascade.

## Pending Merge Cancellation

- Repository URL
- Target branch
- Cancellation request snapshot

The action is removed only after the controller call succeeds. No normal reconciliation occurs while it remains.

## Pending Node Reset

- Canonical node address
- Reset request snapshot
- Expected post-reset epoch

The expected epoch makes a replay idempotent. A NodeActor whose epoch is already at least the expected value acknowledges without advancing again.

## State Transitions

1. `none → pending`: valid rerun acceptance atomically persists reset/cancel actions and reopened Run state.
2. `pending → pending`: successful actions are checkpointed and removed while remaining actions survive.
3. `pending → none`: the final action completes, then reconciliation is permitted.
4. Failed actions remain pending for a later wake/reminder retry.
