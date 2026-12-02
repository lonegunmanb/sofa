# Contract — trap after-step states

## States

| Status | Owner | Slot | Meaning |
| --- | --- | --- | --- |
| `PENDING` | RunActor | none | Step resolved but not started. |
| `RUNNING` | RunActor | action dispatch only | An `action` step is executing on a worker. |
| `ARMED` | RunActor | **none** | A `timer` trap is suspended until `DeadlineAt`. |
| `WAITING_HUMAN` | RunActor | **none** | A `human` trap card is pending. |
| `SUCCEEDED` | RunActor | none | Terminal success with `Output` set. |
| `FAILED` | RunActor | none | Terminal failure with `ErrorMessage`. |

## Invariants

1. `hasActiveAfterStep(rec)` is true only for `RUNNING` / `QUEUED_SLOT`; `ARMED` and `WAITING_HUMAN` are zero-slot.
2. `hasIncompleteAfterChain(rec)` is true for any step not `SUCCEEDED`, so downstream DAG nodes stay gated.
3. `hasInFlightExecution` must not report a host whose chain is suspended on a trap, so PAUSING→PAUSED finalises with zero containers.
4. The serial scheduler walks steps in index order. It acts only when the first non-`SUCCEEDED` step is `PENDING`; an earlier `ARMED`/`WAITING_HUMAN`/`RUNNING` step stops the walk.
5. A `human` pass-on or rework transition must never bump the host epoch, claim a slot, clear the lease, or dispatch the worker.
6. A `timer` step must never call `execute_action` or occupy a process slot.
7. Host records transition to `RUNNING` while a timer waits and to `WAITING_HUMAN` while a human card is pending.

## Transitions

```
PENDING --(action)--> RUNNING --result--> SUCCEEDED | FAILED
PENDING --(timer)--> ARMED --(deadline reached)--> SUCCEEDED
PENDING --(human)--> WAITING_HUMAN --(pass_on)--> SUCCEEDED
WAITING_HUMAN --(rework)--> host chain re-resolved (caller) | cascade reset (upstream)
```

## Idempotency

- A duplicate timer reminder fire after `SUCCEEDED` is a no-op.
- A duplicate `TrapAnswer` for an already `SUCCEEDED` step is a no-op (accepted, no mutation).
- `ApplyFinalAfterStepOutcome` runs exactly once when the last step reaches `SUCCEEDED`.
