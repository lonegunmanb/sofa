# Contract — timer reminder

## Name

```go
run.TrapTimerReminderName(hostCanonical string, stepIndex int) string
// "trap-timer-" + first 16 hex chars of sha256(hostCanonical) + "-" + stepIndex
```

The name is deterministic, URL-safe and inside the Dapr reminder charset (`[A-Za-z0-9_-]`). It is exported so tests and operators can address one step.

## Persistence

`persistedRunState.TrapTimerReminders map[string]trapTimerReminderRecord`:

```go
type trapTimerReminderRecord struct {
    HostCanonical string    `json:"host_canonical"`
    StepIndex     int       `json:"step_index"`
    DeadlineAt    time.Time `json:"deadline_at"`
}
```

The deadline is also stored on `AfterStepRecord.DeadlineAt`; the map only provides reminder-name → step routing for `ReminderCall` on cold start.

## Scheduler interface (additive)

```go
type ReminderScheduler interface {
    EnsureReconcileReminder(ctx context.Context, actorType, actorID, reminderName string, dueTime, period time.Duration) error
    UnregisterReconcileReminder(ctx context.Context, actorType, actorID, reminderName string) error
    EnsureStepReminder(ctx context.Context, actorType, actorID, reminderName string, dueTime time.Duration) error
    UnregisterStepReminder(ctx context.Context, actorType, actorID, reminderName string) error
}
```

`EnsureStepReminder` registers a one-shot reminder (no period). The reconcile reminder methods are unchanged.

## Lifecycle

1. Arming: step `PENDING` → `ARMED`, `TrapType = "timer"`, `DeadlineAt = clock().Add(duration)`, mapping persisted, reminder registered with `dueTime = duration`. `persist` is set, `mutated` is not.
2. Fire / reconcile: when `now >= DeadlineAt`, the step becomes `SUCCEEDED` with output `{address, kind:"trap", type:"timer", name, completed_at}`, the reminder is unregistered, `mutated` is set, and the chain continues in the same pass.
3. Early fire: `ReminderCall` re-registers the remaining duration and returns.
4. Unknown/terminal reminder: ignored.

## Guarantees

- Zero `execute_action` calls and zero `sofa-worker` slot claims for the timer step.
- Run status stays `RUNNING` while the timer waits.
- Duplicate fires are no-ops.
- Cold-start reconcile completes overdue timers without a reminder.
