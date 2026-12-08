# Implementation Plan: Mixed top-level options + structured questions (Issue #28)

## Constitution Check

| Principle | Verification |
| --- | --- |
| I. Spec-First | `spec.md` → `plan.md` → `tasks.md` precede the code changes in this directory. |
| II. Strict TDD | Four failing Vitest cases and two failing Go tests were observed red before implementation. |
| III. Pure Core & Boundaries | Vue changes stay in one SFC; Go changes are pure string formatting inside `node` and `runner`. |
| IV. Runtime Enforcement | N/A — no permission, gate, or branch-protection surface is touched. |
| V. Parity/Traceability | The REST/MCP payload shape is unchanged; both already forward `selected_option`, `answer_text` and `answers`. |
| VI. Research & Sizing | `golden` capabilities untouched; the slice is one bug across one UI component plus its rendering pipeline. |

## Architecture

### Frontend (`web/src/components/DecisionCardItem.vue`)

```
computed
  hasMixedForm          = !isTrap && questions.length > 0 && trapOptions.length > 0
  showTopLevelChoice    = trapOptions.length > 0
  showTopLevelNote      = trapOptions.length > 0 || !hasStructuredQuestions
  mixedTopLevelReady    = custom ? answerText.trim() != "" : selectedOption != ""

canSubmit
  questions && mixed -> structuredComplete && mixedTopLevelReady
  questions          -> structuredComplete
  else               -> legacy rules (feedback / custom / trap / free-form)

collectStructuredAnswers()  -> answers map or null when any question is blank
topLevelAnswerPayload()     -> { selected_option?, answer_text } (custom -> text only)
submitMixed()               -> emit { ...topLevelAnswerPayload(), answers }
submitForm()                -> mixed -> structured -> legacy
```

Template: the exclusive `v-else-if="hasStructuredQuestions"` / `v-else` pair is replaced by one
`decision-form` container that renders, in order: the top-level option radios + `Other`, the
top-level note (only when a top-level surface exists), the per-question blocks
(`decision-multi-form-<id>` test id preserved), and one submit row with both incomplete hints. A mixed
card additionally exposes `data-testid="decision-mixed-form-<id>"`.

### Backend (`internal/actor/node/actor.go`)

```
formatDecisionInterjection
  questions > 0 -> formatMultiQuestionInterjection
      block 0 (when present): top_level_question / selected_option / answer
      block n:                question_id / question / answer   (declared order)
  renderDecisionAnswer(answer) -> "sel, ... — note"

appendDecisionResponseEntryLocked
  text = answer_text                     (falls back to selected_option only for legacy cards)
  text += "; " + formatStructuredAnswerSummary(card)   when answers exist
```

`formatStructuredAnswerSummary` walks `card.Questions` so the digest is deterministic and matches the
order the operator saw; `appendDecisionResponseEntryLocked` therefore keeps working for legacy cards
byte-for-byte (`Text == "REST"`).

### Backend (`internal/worker/runner/prompt_contract.go`)

`formatBoardDecisionContext` composes `selected_option — text` (deduplicating when the two are equal)
instead of preferring `selected_option` and dropping the text.

## Testing Strategy

- Tier 1 Vitest (`web/src/components/DecisionCardItem.spec.ts`): mixed render, mixed submit,
  custom top-level + answers, ANSWERED echo. Pure multi-question fixture explicitly clears `options`
  so it keeps testing the structured-only layout.
- Tier 1 Go (`internal/actor/node/node_test.go`,
  `internal/worker/runner/prompt_contract_test.go`): mixed submission fence/diary rendering and the
  board-decision prompt composition. No external process, network, or container.
- No Tier 2 test is required: nothing crosses a Git/container/Dapr adapter boundary.

## Risks & Mitigations

| Risk | Mitigation |
| --- | --- |
| Existing structured-only tests silently become "mixed" because the fixture reused `requestCard()` | The pure fixture clears `options`/`recommended`; a dedicated mixed fixture covers the new path. |
| The diary entry text changes for structured answers, which the node board renders | Only structured answers gain text; legacy entries are byte-identical. |
| Duplicate answer rendering in the prompt | The fence uses the identity-tagged entry, and the board section deduplicates option == text. |
