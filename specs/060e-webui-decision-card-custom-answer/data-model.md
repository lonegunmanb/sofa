# Data Model: 060e

No persisted schema changes. The slice consumes the existing `DecisionCard` projection
(`web/src/api/types.ts`).

## DecisionCard (read/write fields used here)

| Field | Type | Used for |
|-------|------|----------|
| `card_id` | `string` | testids, emit argument, radio `name` |
| `run_id` | `string` | payload `run_id` |
| `node_addr` | `string` | payload `node_addr` |
| `kind` | `'request_decision' \| 'pause_for_human' \| 'trap_human' \| 'trap_pr_closed'` | `isTrap` red line |
| `status` | `'PENDING' \| 'ANSWERED' \| 'INVALIDATED'` | which UI block renders |
| `options` | `string[]?` | declared option ids (label == id) |
| `trap_options` | `TrapOption[]?` | authoritative `{ id, label, require_feedback? }` |
| `recommended` | `string?` | default pre-selection |
| `selected_option` | `string?` | answered summary |
| `answer_text` | `string?` | answered summary + custom payload |
| `invalidated_reason` | `string?` | invalidated summary |
| `artifacts` | `PublishedArtifact[]?` | unchanged preview/link rendering |

## Component-local state

| Name | Type | Derivation |
|------|------|------------|
| `CUSTOM_OPTION_ID` | `'__sofa_custom__'` | sentinel radio value |
| `trapOptions` | `TrapOption[]` | existing projection (`trap_options` else `options`) |
| `selectedOption` | `ref<string>` | default `initialOption` (recommended, else first) |
| `answerText` | `ref<string>` | textarea binding |
| `isTrap` | `boolean` | `kind` is `trap_human` or `trap_pr_closed` |
| `showCustomOption` | `boolean` | `!isTrap && trapOptions.length > 0` |
| `useCustomAnswer` | `boolean` | `!isTrap && selectedOption === CUSTOM_OPTION_ID` |
| `customAnswerMissing` | `boolean` | `useCustomAnswer && !answerText.trim()` |
| `feedbackMissing` | `boolean` | existing trap `require_feedback` gate (unchanged) |
| `canSubmit` | `boolean` | `!submitting && !feedbackMissing && !customAnswerMissing && ...` |
| `answeredOptionLabel` | `string` | declared label for `card.selected_option`, else the raw id |

## Respond payloads

Declared option (unchanged, used for traps too):

```json
{ "run_id": "run-1", "node_addr": "worker.a", "selected_option": "Option B", "answer_text": "" }
```

Pure custom answer:

```ts
{
  run_id: card.run_id,
  node_addr: card.node_addr,
  selected_option: undefined,   // omitted by JSON.stringify
  answer_text: "<trimmed custom text>"
}
```

## State transitions

`PENDING` (custom selected, blank) → submit disabled + hint.
`PENDING` (custom selected, non-blank) → emit custom payload.
`PENDING` (declared selected) → emit declared payload.
`ANSWERED` → read-only summary, no form.
`INVALIDATED` → read-only reason (when present), no form.
