# Implementation Plan: 060e

## Constitution Check

| Principle | Decision |
|-----------|----------|
| I. Spec-First | `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/`, `quickstart.md`, `tasks.md` authored before production code. |
| II. Strict TDD | `DecisionCardItem.spec.ts` cases written and observed RED before the component change; tasks ordered Red → Green → Refactor. |
| III. Pure Core & Real-Dependency Boundaries | Pure Vue component logic only; no `os/exec`, container, or Dapr coupling. |
| IV. Runtime Enforcement | Custom answer is blocked client-side when blank; trap routing stays deterministic by declared `trap_options[].id`; no prompt trust. |
| V. Parity | Payload matches the backend/CLI pure custom-answer contract (`selected_option == ""`, `answer_text != ""`). |
| VI. Surgical Sizing | Exactly two production/test files plus this spec folder; no backend or other slice files. |
| Anti-Monolith | Single UI concern: one component, one custom-answer flow, one read-only summary. |

No exceptions requested; Complexity Tracking table is empty.

## Per-file change list

1. `web/src/components/DecisionCardItem.vue`
   - `const CUSTOM_OPTION_ID = '__sofa_custom__'`.
   - `showCustomOption = !isTrap && trapOptions.length > 0`.
   - `useCustomAnswer = !isTrap && selectedOption === CUSTOM_OPTION_ID`.
   - `customAnswerMissing = useCustomAnswer && !answerText.trim()`.
   - `canSubmit` returns `false` when `customAnswerMissing`.
   - `submitChoice` emits a pure custom payload (`selected_option: undefined`,
     `answer_text: answerText.trim()`) when `useCustomAnswer`; declared options keep the current
     payload (including untrimmed `answer_text`).
   - Template: append the custom radio label inside the existing `options-list`; render the
     custom-required hint; add `ANSWERED` / `INVALIDATED` read-only summary blocks while leaving
     artifact rendering untouched.
   - `watch(trapOptions)` guard so a custom selection is not reset while the card stays non-trap.

2. `web/src/components/DecisionCardItem.spec.ts` (new)
   - Case 1: `request_decision` default selection, custom switch, blank guard, custom payload.
   - Case 2: `trap_human` custom option absent + `require_feedback` still blocking; also
     `trap_pr_closed` custom option absent.
   - Case 3: `ANSWERED` declared option summary, `ANSWERED` pure custom summary,
     `INVALIDATED` reason summary, artifact buttons preserved.

## Verification gates

```
cd web && npm test -- --run
cd web && npm run typecheck
go run ./scripts/build-webui.go
go test ./... -count=1
gofmt -l .
go vet ./...
```

## Rollback

Revert the two files; the component change is additive and the spec folder is documentation-only.
