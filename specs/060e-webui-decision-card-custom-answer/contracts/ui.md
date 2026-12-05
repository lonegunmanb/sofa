# UI Contract: `DecisionCardItem` respond payload + read-only summary

Component: `web/src/components/DecisionCardItem.vue`
Emit (unchanged): `respond(cardId: string, payload: RespondDecisionPayload)`

## Testids

| Element | testid | Condition |
|---------|--------|-----------|
| Custom radio input | `decision-option-custom-${card.card_id}` | `!isTrap && trapOptions.length > 0`; DOM `value="__sofa_custom__"` but bound via `:checked="customSelected"`, never via `selectedOption` |
| Custom radio label | `decision-option-custom-label-${card.card_id}` | same, text `Other (Custom answer)` |
| Custom-required hint | `custom-answer-required-${card.card_id}` | `useCustomAnswer && !answerText.trim()` |
| Submit button | `submit-decision-${card.card_id}` | `PENDING` (existing) |
| Feedback textarea | `feedback-${card.card_id}` | `PENDING` (existing) |
| Answered summary | `decision-answered-summary-${card.card_id}` | `status === 'ANSWERED'` |
| Invalidated summary | `decision-invalidated-summary-${card.card_id}` | `status === 'INVALIDATED' && invalidated_reason` |

Existing trap testids (`trap-option-*`, `feedback-required-*`, `pr-action-*`) are unchanged.

## Payload rules

0. Custom mode identity: `useCustomAnswer = !isTrap && customSelected`, where `customSelected`
   is a UI-only flag set by the custom radio's `change` handler and reset by any declared
   radio's `change` handler. Sentinels are NOT compared against declared ids, so a declared
   option whose id is literally `__sofa_custom__` remains a normal declared choice and is
   emitted verbatim.
1. Custom selected: `useCustomAnswer === true` →
   `{ run_id, node_addr, selected_option: undefined, answer_text: answerText.trim() }`.
   `canSubmit === false` while `answerText.trim() === ''`.
2. Declared option selected (including every trap card): existing semantics —
   `{ run_id, node_addr, selected_option: <id>, answer_text }` with the untrimmed textarea value.
3. Trap cards: never emit the sentinel; `require_feedback` still blocks blank feedback with
   `feedback-required-${card.card_id}`.

## Summary rendering

- `ANSWERED` + non-empty `selected_option`: option label (or raw id when the id is not declared)
  and, when present, `answer_text`.
- `ANSWERED` + empty `selected_option` + non-empty `answer_text`: `Custom answer` badge and the
  text.
- `INVALIDATED` + non-empty `invalidated_reason`: the reason text.
- Artifact preview/link controls remain rendered in every status.
