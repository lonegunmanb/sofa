# Tasks: Mixed top-level options + structured questions (Issue #28)

All tasks are complete. TDD ordering is preserved: every implementation phase is preceded by a
failing test phase.

## Phase 1 — Red: frontend regression tests

- [x] T001 Add `mixedChoiceCard()` fixture and a `DecisionCardItem mixed top-level options and
      structured questions` describe block with four cases (renders both surfaces; requires both and
      emits `selected_option` + `answer_text` + `answers`; custom top-level answer with `answers`;
      `ANSWERED` echo of both) in `web/src/components/DecisionCardItem.spec.ts`.
- [x] T002 Run `npx vitest run src/components/DecisionCardItem.spec.ts` and confirm the new cases
      fail for the expected reason (top-level option radios absent).

## Phase 2 — Green: frontend implementation

- [x] T003 Add `hasMixedForm`, `showTopLevelChoice`, `showTopLevelNote`, `mixedTopLevelReady` computed
      properties and gate `canSubmit` on `mixedTopLevelReady` for mixed cards in
      `web/src/components/DecisionCardItem.vue`.
- [x] T004 Extract `collectStructuredAnswers()`, add `topLevelAnswerPayload()` and `submitMixed()`,
      and dispatch mixed → structured → legacy from `submitForm()`.
- [x] T005 Replace the exclusive `v-else-if`/`v-else` branches with one form that renders options,
      the top-level note, all structured questions, and a single submit row; expose
      `decision-mixed-form-<id>` for mixed cards while keeping `decision-form-<id>` and
      `decision-multi-form-<id>`.
- [x] T006 Clear `options`/`recommended` on the pure `multiQuestionCard()` fixture so it keeps
      asserting the structured-only layout.
- [x] T007 Re-run the component spec to 37 passing cases.

## Phase 3 — Red: backend regression tests

- [x] T008 Add `TestSubmitDecisionAcceptsMixedTopLevelAndStructuredAnswers` in
      `internal/actor/node/node_test.go` asserting the answered card persists
      `selected_option`/`answer_text`/`answers`, the single `human_decision_response` fence renders
      the top-level block before the question blocks, and the `decision_response` diary entry carries
      the free-form answer plus the declared-order digest.
- [x] T009 Add `TestFormatBoardDecisionContextKeepsTopLevelAnswerTextAndDigest` in
      `internal/worker/runner/prompt_contract_test.go`.
- [x] T010 Run both new tests and confirm they fail for the expected reason (top-level block, diary
      digest and prompt text missing).

## Phase 4 — Green: backend implementation

- [x] T011 Add `renderDecisionAnswer`, `formatTopLevelDecisionAnswer` and
      `formatStructuredAnswerSummary`, and render the top-level block first in
      `formatMultiQuestionInterjection` (`internal/actor/node/actor.go`).
- [x] T012 Append the structured digest to the `decision_response` entry in
      `appendDecisionResponseEntryLocked` and stop falling back to `selected_option` when `answers`
      exist, keeping legacy entries byte-identical.
- [x] T013 Compose `selected_option — text` in `formatBoardDecisionContext`
      (`internal/worker/runner/prompt_contract.go`) and `gofmt` both packages.

## Phase 5 — Refactor & verification

- [x] T014 Run `go test ./internal/actor/node/ -run TestSubmitDecision -count=1` and
      `go test ./internal/worker/runner/ -count=1`.
- [x] T015 Run `npm run typecheck` in `web/`.
- [x] T016 Run `npx vitest run` in `web/`.
- [x] T017 Run `npm run build` in `web/`.
- [x] T018 Run `go run ./scripts/check-go-quality.go` (gofmt + `go vet ./...` + `go test ./... -count=1`).
- [x] T019 Write `/.sofa/artifacts/summary.md`.
