# Contract — Trap decision card DOM & payload (053b)

Frozen from `node.DecisionCard` (`internal/actor/node/types.go`) and
`POST /api/v1/decisions/{card_id}/respond` (`internal/server/handlers.go`).

## Card kinds

| kind | Required payload | Rendered controls |
| :--- | :--- | :--- |
| `trap_human` | `selected_option` (a `trap_options[].id`), `answer_text` (required when the selected option declares `require_feedback`) | one radio per `trap_options` entry (`id` + `label`), feedback textarea, submit |
| `trap_pr_closed` | `selected_option` = `continue_rework` or `abort_run`, optional `answer_text` note | PR context + link, explicit rework and abort buttons |
| `request_decision` / `pause_for_human` | `selected_option` and/or `answer_text` | legacy generic choice list |

`human_approval` no longer exists (removed by 053a); the dashboard must not render or send
`approved`, `returned_upstream`, or `return_fallback`.

## Respond payload

```json
{ "run_id": "...", "node_addr": "...", "selected_option": "...", "answer_text": "..." }
```

## Stable test hooks

| Hook | Meaning |
| :--- | :--- |
| `data-decision-id="{card_id}"` | card root |
| `data-testid="trap-option-{card_id}-{option_id}"` | option radio input |
| `data-testid="trap-option-label-{card_id}-{option_id}"` | option label text |
| `data-testid="feedback-{card_id}"` | feedback textarea |
| `data-testid="feedback-required-{card_id}"` | inline required hint (only when gated) |
| `data-testid="submit-decision-{card_id}"` | submit button |
| `data-testid="pr-closed-card-{card_id}"` | closed-PR banner |
| `data-testid="pr-closed-link-{card_id}"` | extracted PR link |
| `data-testid="pr-action-{card_id}-{option_id}"` | explicit closed-PR action |
| `data-testid="after-steps-panel"` | inspector after-chain panel |
| `data-testid="after-step-row-{index}"` | one after-chain step row (status badge + trap kind) |
| `data-testid="after-step-summary-{index}"` | polling/wait summary text |

## After-step view

`summary.after_steps` (`run.AfterStepRecord`) is authoritative and carries `trap_type`,
`trap_card_id`, `deadline_at`, `poll_interval`, `poll_in_flight`, `last_observed`, `outcome`,
and `error_message`. `after_steps` (`server.AfterStepView`) is the sanitized REST fallback with
`status`, `output`, `output_masked`, `error_message`. Steps render in ascending `index` order.

### Timer wait rendering

An armed timer step renders the absolute localized deadline from `deadline_at` **and** the
remaining wait derived from it, e.g. `Deadline 12/3/2026, 12:10:00 PM (in 10m)`. The remaining
form is compact (`35s`, `4m 12s`, `1h 5m`) and becomes `expired 3m ago` once `deadline_at` is in
the past, so an operator never has to translate a clock timestamp into a wait duration.
