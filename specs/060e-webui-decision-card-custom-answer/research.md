# Research: 060e

## Investigation notes

- **Backend already supports pure custom answers.** `NodeActor.SubmitDecision`
  (`internal/actor/node/actor.go`) handles `DecisionKindRequestDecision` /
  `DecisionKindPauseForHuman` with `SelectedOption == ""` and `AnswerText != ""` and formats the
  recovery context as `Human response (<question>): <answer_text>`.
- **CLI already supports it** via `sofa decisions respond <id> --comment "..."` without
  `--choice`.
- **The only blocker is the web component.** `DecisionCardItem.vue` derives `initialOption` from
  `recommended` (else the first option), binds it to a radio group, and `submitChoice` always
  sends `selected_option: selected || undefined`. There is no way to deselect the pre-selected
  option, so free-form alternatives silently carry a declared option ID.
- `trapOptions` is a compatibility projection: `trap_options` wins, otherwise
  `options: string[]` is mapped to `{ id, label: id }`. Therefore `trapOptions.length > 0`
  already covers both "declared options" and "declared trap options".
- `isTrap` is derived from `kind === 'trap_human' || kind === 'trap_pr_closed'`. Trap routing in
  the host `after` chain depends on the declared `trap_options[].id`, so the custom sentinel must
  never be reachable for traps.
- Existing tests (`trap-decision-cards.spec.ts`, `waiting-human-contract.spec.ts`,
  `node-inspector-artifacts.spec.ts`, `decisions-and-secrets.spec.ts`, `board-conversation.spec.ts`)
  mount `DecisionCardItem` and assert exact trap payloads. `board-conversation.spec.ts` uses a
  `request_decision` card with `options: ['approve', 'rework']` and clicks submit without
  selecting; it expects the default (recommended/first) option to be sent. The new custom radio
  must not disturb that default or any trap payload.
- The card template already renders the submit form only under `card.status === 'PENDING'`, so
  `ANSWERED`/`INVALIDATED` cards naturally have no form; only the read-only summary blocks are
  missing. Artifact buttons/panels live outside the status gate and must stay put.
- `respondDecision` in the view/drawer forwards the payload verbatim to
  `POST /api/v1/decisions/{id}/respond`; a JSON `undefined` key is omitted by `JSON.stringify`,
  which is exactly the backend's `SelectedOption == ""` custom-answer branch.

## Hypotheses

1. ~~A sentinel radio value (`__sofa_custom__`) is sufficient...~~ **DISPROVED (QC-002).** When
   both radios share the same `vModel` and the declared option id equals the sentinel, the two
   selections are indistinguishable in state. Blueprint §3.1 explicitly requires the same-name
   case to remain distinguishable ("即使极端情况下 Agent 传入了字面量同名选项也可区分，或使用独立布尔/模式态");
   the implemented fix is the blueprint's own alternative: an independent UI-only flag
   (`customSelected`), with `useCustomAnswer = !isTrap && customSelected`. `CUSTOM_OPTION_ID` is
   kept only as the custom radio's DOM `value` for blueprint fidelity, never as the identity
   used to decide custom mode.
2. Guarding the `trapOptions` watcher against a custom selection prevents prop refreshes from
   resetting an in-progress custom answer while still correcting a stale declared selection.
3. Rendering the summary purely from persisted `selected_option` / `answer_text` /
   `invalidated_reason` needs no extra API call.

## RED evidence

Command (run before any component change):

```bash
cd web && npx vitest run src/components/DecisionCardItem.spec.ts
```

Result: `Test Files 1 failed (1)` · `Tests 5 failed | 3 passed (8)`.

```text
× appends Other (Custom answer) after the declared options and keeps the default selection
  → expected false to be true // Object.is equality
× blocks submission and hints while a custom answer is blank, then emits a pure custom payload
  → Cannot call setValue on an empty DOMWrapper.
✓ keeps the declared-option payload semantics for non-trap cards
✓ never renders the custom option or hint for trap_human and keeps require_feedback blocking
✓ never renders the custom option for trap_pr_closed
× renders the answered option and note without the submit form
  → expected false to be true // Object.is equality
× renders an explicit Custom answer badge and text for pure custom answers
  → expected false to be true // Object.is equality
× renders the invalidated reason and preserves artifact rendering
  → expected false to be true // Object.is equality
```

Interpretation: the custom radio and both read-only summaries do not exist yet; declared-option
and trap payloads already pass and therefore act as regression guards for the GREEN step.

## QC round 1 — RED evidence for the accepted blockers

### QC-002 (DECISION-SENTINEL-COLLISION)

Added `DecisionCardItem sentinel collision` regression: a card with
`options: ['__sofa_custom__', 'Option B']`, `recommended: '__sofa_custom__'`, then selects the
declared radio, submits, selects the custom radio (expecting the hint/disabled submit), enters
padded text, and finally switches back. Run before the fix:

```text
cd web && npx vitest run src/components/DecisionCardItem.spec.ts
Test Files  1 failed (1)
Tests  1 failed | 11 passed (12)

× distinguishes a declared option literally named __sofa_custom__ from custom mode
  → expected true to be false // Object.is equality
    expect(wrapper.find('[data-testid="custom-answer-required-dec-sentinel-1"]').exists()).toBe(false)
```

This is exactly the reported defect: the declared `__sofa_custom__` option is immediately
misclassified as "Other (Custom answer)", so the custom-required hint renders on load and the
declared choice could not be submitted with `selected_option: '__sofa_custom__'`.

### QC-003 (DECISION-WHITESPACE-COVERAGE)

Added `DecisionCardItem answer text whitespace invariants`:

1. whitespace-only (`'   \n\t  '`) custom answer → hint present, submit disabled, no `respond`.
2. padded custom answer (`'  Use plan C  '`) → emitted `answer_text === 'Use plan C'`.
3. padded note with a declared option (`'  keep spaces  '`) → emitted verbatim.

These assert the intended behavior (they pass against the current implementation, which already
trims only custom answers). Falsifiability was proven by mutation testing:

| Mutation | Failing test |
|---|---|
| drop `.trim()` in the custom payload branch | `trims a padded custom answer before emitting it` (+ sentinel regression) |
| trim the declared-option note too | `preserves surrounding whitespace on a declared-option note` |
| drop `.trim()` in `customAnswerMissing` | `rejects a whitespace-only custom answer and emits nothing` |

All mutations were reverted immediately; the tree is back to the intended implementation with
12/12 green.

## QC round 2 — coverage gaps (QC-004, QC-005)

Both findings were genuine: the tests asserted behavior that the *fixtures* made indistinguishable
from a degenerate implementation.

### QC-004 (DECISION-DEFAULT-AND-LABEL-COVERAGE)

- Every pre-existing fixture recommended index 0 (`requestCard()` = `['Option A','Option B']` +
  `recommended: 'Option A'`; the sentinel case recommended `'__sofa_custom__'`, also index 0), so
  `initialOption` could be replaced by `options[0].id` with all 12 tests green.
- The ANSWERED fixture is a `request_decision` card, whose `options: string[]` degrade to
  `{ id, label: id }`, so `answeredOptionLabel`'s `?.label ?? selected` distinction was never
  exercised.

Added: non-first `recommended` pre-selection; unmatched `recommended` → first; absent
`recommended` → first; ANSWERED with distinct id/label `trap_options` asserting `.mono` text is
`Request rework`; ANSWERED with undeclared `selected_option` asserting raw-id fallback
`undeclared-choice`.

### QC-005 (DECISION-CUSTOM-ELIGIBILITY-COVERAGE)

US1 names `request_decision` *and* `pause_for_human`, and `contracts/ui.md` gates the custom radio
on a non-empty option list. Neither branch was mounted.

Added: a `pause_for_human` card with `options: ['Option A','Option B']` (custom radio present →
blank blocks/hints → `Run the audit first` emits `selected_option: undefined` + trimmed text); a
non-trap card with no `options`/`trap_options` (no custom radio, no custom label, no custom hint,
no radios at all, and free-form `Use plan C` submission still emits
`selected_option: undefined`).

### Mutation table (all reverted; 20/20 green)

| Mutation | Failing test |
|---|---|
| `initialOption` always returns `options[0].id` | `pre-selects a recommended option that is not the first one` |
| `answeredOptionLabel` always returns the raw id | `renders the declared label rather than the raw option id` |
| eligibility restricted to `kind === 'request_decision'` | `offers Other (Custom answer) on a pause_for_human card with declared options` |
| custom radio rendered when no options are declared (length guard + options-list `v-if` relaxed) | `keeps free-form submission and omits Other for a non-trap card without options` |

Note: relaxing only `showCustomOption` (keeping the structural `v-if="trapOptions.length"` on the
options list) does not fail, because the two guards are intentionally redundant; the optionless
assertion is falsifiable only when both are relaxed — which is what the table records.
