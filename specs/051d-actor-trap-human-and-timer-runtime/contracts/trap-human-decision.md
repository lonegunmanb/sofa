# Contract — trap-human decision card and answer

## Card

`DecisionCard.Kind == node.DecisionKindTrapHuman` (`"trap_human"`), `Status == PENDING`.

Populated fields:

| Field | Source |
| --- | --- |
| `CardID` | `run`-generated deterministic step card id (`trap-card-<hostHash>-<stepIndex>`). Retries reuse it. |
| `RunID`, `NodeAddr`, `Epoch` | host record (epoch unchanged). |
| `Question` | evaluated trap `prompt`. |
| `CommitSHA` | evaluated `bind_sha` when non-empty, else the host `CommitSHA`. |
| `Artifacts` | evaluated trap `artifacts`. |
| `TrapOptions` | decoded plan `option` blocks (`id`, `label`, `require_feedback`). |
| `Options` | **unchanged / empty** — existing decision kinds are untouched. |

Raising the card sets the node status to `WAITING_HUMAN` and does not bump the epoch, claim a slot, clear the lease or dispatch the worker.

## Submit (`NodeActor.SubmitDecision`)

Request fields used: `CardID`, `SelectedOption`, `AnswerText`.

Validation order:

1. Card must exist and be `PENDING` (existing `findPendingDecisionCardIndex`).
2. `SelectedOption` must match one of `card.TrapOptions[].ID`; empty or unknown is rejected with `ErrInvalidDecision`.
3. If the chosen option has `RequireFeedback == true` and `strings.TrimSpace(AnswerText) == ""`, reject with an error wrapping **both** `node.ErrInvalidInput` and `node.ErrInvalidDecision` and containing `"required"`. The card stays `PENDING`.

On success:

- Card → `ANSWERED`, `SelectedOption`/`AnswerText` recorded, `AnsweredAt` set.
- Node status → `RUNNING` (host own work already finished; chain continues).
- **No** `CurrentEpoch++`, **no** `QUEUED_SLOT`, **no** lease clear, **no** worker re-dispatch.
- Emit `NodeEventNotification{Status: RUNNING, TrapAnswer: &TrapAnswer{CardID, TrapType, TrapName, SelectedOption, AnswerText, Outcome = SelectedOption, Epoch}}`.
- Response: `Accepted=true`, `AutoResumed=false`, epoch unchanged.

Errors: `handleRespondDecision` maps `errors.Is(err, node.ErrInvalidInput)` to HTTP 400 `INVALID_INPUT`.

## RunActor resolution

`OnNodeEvent` handles `TrapAnswer` before the status/dedup switch, locating the step by persisted `TrapCardID` (idempotent when already `SUCCEEDED`).

| Outcome | Effect |
| --- | --- |
| in `pass_on` | Step `SUCCEEDED`, output `{address, kind:"trap", type:"human", name, outcome, feedback}`, advance or promote the host. |
| matches `rework[].on` | Apply the rework counter/route contract. |
| anything else | Deterministic `ErrInvalidInput` rejection; the step does not advance and the card is re-opened. |

## Merge hosts

Merge hosts have no `NodeActor`. The card lives in `persistedRunState.TrapDecisions`, is returned by `ListDecisions`, and is resolved with `RunActor.SubmitTrapDecision` (same validation, persisted state, no REST route in this slice).
