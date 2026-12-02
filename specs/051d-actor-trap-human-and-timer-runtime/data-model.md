# Data Model — 051d Actor trap runtime

## Node package (`internal/actor/node`)

### `NodeStatus` additions

| Value | Meaning |
| --- | --- |
| `ARMED` (`StatusArmed`) | A timer trap step is suspended, owning no slot, waiting for its persisted deadline. |

`WAITING_HUMAN` (existing) is reused for human trap steps.

### `TrapOption`

| Field | JSON | Type | Notes |
| --- | --- | --- | --- |
| `ID` | `id` | `string` | Matches the HCL `option "<id>"` block label. |
| `Label` | `label` | `string` | Display label. |
| `RequireFeedback` | `require_feedback` | `bool` | When true, `answer_text` is mandatory. |

### `DecisionCard` addition

| Field | JSON | Type | Notes |
| --- | --- | --- | --- |
| `TrapOptions` | `trap_options,omitempty` | `[]TrapOption` | Additive; only set for `trap_human`. Existing `Options []string` is unchanged. |

`DecisionKindTrapHuman DecisionCardKind = "trap_human"`.

### `RaiseTrapDecisionReq` / `RaiseTrapDecisionResp`

Request: `CardID`, `Prompt`, `Question`, `Context`, `TrapType`, `TrapName`, `CommitSHA`, `Artifacts []artifact.PublishedArtifact`, `TrapOptions []TrapOption`.

Response: `Accepted`, `Card *DecisionCard`, `Epoch`, `Status`.

### `TrapAnswer`

| Field | JSON | Type |
| --- | --- | --- |
| `CardID` | `card_id` | `string` |
| `TrapType` | `trap_type` | `string` |
| `TrapName` | `trap_name` | `string` |
| `SelectedOption` | `selected_option` | `string` |
| `AnswerText` | `answer_text` | `string` |
| `Outcome` | `outcome` | `string` |
| `Epoch` | `epoch` | `uint64` |

`NodeEventNotification.TrapAnswer *TrapAnswer` (additive).

### `AfterStepRecord` (read-model mirror)

Additive trap fields: `TrapType`, `TrapCardID`, `DeadlineAt *time.Time`, `ReworkName`, `Outcome`.

### Errors

`ErrInvalidInput = errors.New("node: invalid input")`. Feedback validation wraps both `ErrInvalidInput` and `ErrInvalidDecision`.

## Run package (`internal/actor/run`)

### `AfterStepRecord`

| Field | JSON | Type | Notes |
| --- | --- | --- | --- |
| `TrapType` | `trap_type,omitempty` | `string` | `human` / `timer`. |
| `TrapCardID` | `trap_card_id,omitempty` | `string` | Deterministic card id for human steps. |
| `DeadlineAt` | `deadline_at,omitempty` | `*time.Time` | Timer deadline. |
| `ReworkName` | `rework_name,omitempty` | `string` | Last matched rework rule. |
| `Outcome` | `outcome,omitempty` | `string` | Human option or timer completion marker. |

### `nodeStateRecord.TrapReworkCounts`

`map[string]int` keyed `canonicalHost|trapAddress|reworkName`. Persistent: never cleared by `resetWorkerRecordForCascade`, `resetMergeRecordForCascade`, `resetDynamicParentForCascade`, rerun or cascade. It enforces `max_reworks`.

### `persistedRunState` additions

| Field | JSON | Type | Notes |
| --- | --- | --- | --- |
| `TrapDecisions` | `trap_decisions,omitempty` | `[]node.DecisionCard` | Merge-host trap cards. |
| `TrapTimerReminders` | `trap_timer_reminders,omitempty` | `map[string]trapTimerReminderRecord` | Reminder name → `{HostCanonical, StepIndex, DeadlineAt}`. |

### `reconcilePlanResult` additions

`persist bool`, `trapCards []trapCardRaise`, `stepReminders []stepReminderRegistration`, `unregisterReminders []string`.

## Trap plan config consumed at runtime

From `plan.NodeSpec.Config` (051b): `address`, `type`, `name`, `duration_nanoseconds`, `pass_on`, `reworks[]` (`name`, `on`, `target`, `max_reworks`, `max_reworks_set`), `options[]` (`id`, `label`, `require_feedback`).

From `applyeval.EvalAfterStepConfig` (051c) for human traps: `prompt`, `bind_sha`, `artifacts`.

## Trap output values

- Timer: `{address, kind: "trap", type: "timer", name, completed_at}` (`completed_at` = RFC3339).
- Human: `{address, kind: "trap", type: "human", name, outcome, feedback}`.

Both are encoded with `run.EncodeWireValue` and stored in `AfterStepRecord.Output`, so later chain steps can read them via `trap.<type>.<name>.*`.
