# Feature Specification: Render and submit mixed top-level options + structured questions (Issue #28)

**Feature Directory**: `specs/fix-issue28-decision-card-mixed-options/`

**Created**: 2026-12-08

**Status**: Implemented by this slice

**Issue**: GitHub Issue #28 — "bug(webui): DecisionCardItem hides top-level options when card also
has structured questions"

## Problem

`DecisionRequest` validates top-level `options` and structured `questions` independently, so a host
or Agent may declare both on one card. `DecisionCardItem.vue` renders the surfaces with an exclusive
`v-else-if="hasStructuredQuestions"` / `v-else` pair, so as soon as `questions` is non-empty the
top-level `options` selector and the `Other (Custom answer)` escape hatch disappear. The operator can
no longer answer the top-level question the agent actually asked, and the submission carries only
`answers`.

The backend accepted such a request in `NodeActor.SubmitDecision`, but the rendering path dropped it:

1. `formatMultiQuestionInterjection` only rendered the structured blocks, so the top-level
   `selected_option` / `answer_text` never reached the wake-up fence.
2. `appendDecisionResponseEntryLocked` wrote `answer_text` (or the selected option) and ignored the
   `answers` map, so the authoritative diary entry for a structured card was empty.

## Scope

In scope:

- `web/src/components/DecisionCardItem.vue` — render both surfaces and submit both payloads.
- `web/src/components/DecisionCardItem.spec.ts` — Vitest regressions.
- `internal/actor/node/actor.go` — interjection + diary rendering of a mixed decision.
- `internal/worker/runner/prompt_contract.go` — the board-decision prompt section must not drop the
  answer text when a `selected_option` exists.
- `internal/actor/node/node_test.go`, `internal/worker/runner/prompt_contract_test.go` — Go regressions.
- This spec directory.

Out of scope: no HCL schema change, no new REST/MCP field (the payload already carries
`selected_option`, `answer_text` and `answers`), no `internal/actor/*` state machine change, no
suspended Stage 7 Track A (`082`–`093`) IM type.

## User Scenarios & Testing

### User Story 1 — both surfaces are visible (Priority: P0)

As an operator opening a card that declares `options` and `questions`, I see the top-level question
with its option radios plus `Other (Custom answer)`, and every structured sub-question below it.

**Acceptance**

1. A mixed card renders `trap-option-*` radios for the declared options, the custom option, and
   every `question-option-*` control.
2. A structured-only card (no `options`) keeps its previous layout and does not gain a top-level note
   field.
3. A legacy card (options, no questions) keeps its previous layout and quick-adopt button.

### User Story 2 — one submission carries both answers (Priority: P0)

As an operator, when I choose a top-level option (or a custom top-level answer) and answer every
structured question, one click submits both.

**Acceptance**

1. Submit stays disabled until every structured question is answered AND the top-level answer is
   routable (declared option selected, or non-blank custom text).
2. The emitted `RespondDecisionPayload` contains `selected_option` + `answer_text` and the `answers`
   map keyed by question id.
3. A custom top-level answer emits only `answer_text` (trimmed) plus `answers`, never the sentinel as
   `selected_option`.
4. An `ANSWERED` mixed card echoes the top-level option/note and every structured answer.

### User Story 3 — the worker sees the whole decision (Priority: P0)

As the woken worker reading my prompt/diary, I see the top-level answer and every structured answer
in one fenced block, and the authoritative `decision_response` entry is not empty.

**Acceptance**

1. `SubmitDecision` accepts `selected_option` + `answer_text` together with `answers` and persists
   all three on the answered card.
2. The wake-up fence renders `top_level_question` / `selected_option` / `answer` before the
   `question_id:` blocks, still exactly one `human_decision_response` fence.
3. The `decision_response` diary entry contains the free-form answer and a declared-order digest of
   every structured answer.
4. The board-decision prompt section renders `<selected_option> — <answer text>` instead of
   discarding the text.

## Functional Requirements

- **FR-001**: `hasMixedForm` is true only for a non-trap card with at least one declared top-level
  option and at least one structured question; it must never enable the custom sentinel on a trap.
- **FR-002**: `canSubmit` for any card with questions requires `structuredComplete`; for a mixed card
  it additionally requires `mixedTopLevelReady`.
- **FR-003**: Submission order is mixed → structured → legacy, with exactly one emit per click.
- **FR-004**: The fenced wake-up message keeps the single-fence contract and the declared question
  order; unanswered questions still render `(blank)`.
- **FR-005**: Every new render path is pure string formatting inside the existing packages; no new
  dependency, no new persisted field.

## Success Criteria

- Four new Vitest cases and two new Go test functions pass while every pre-existing test keeps
  passing.
- `npm run typecheck`, `npx vitest run`, `npm run build` and `go run ./scripts/check-go-quality.go`
  pass.
