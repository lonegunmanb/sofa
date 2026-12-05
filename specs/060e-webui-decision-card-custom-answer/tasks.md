# Tasks: 060e

Legend: `(RED)` failing test written and run first · `(GREEN)` minimal implementation ·
`(REFACTOR)` cleanup with tests green.

## Phase 1 — Web RED

- [x] T1.1 (RED) Create `web/src/components/DecisionCardItem.spec.ts` with the
      `request_decision` default-selection / custom-answer case and run it; capture the failure.
- [x] T1.2 (RED) Add the `trap_human` custom-option-absent + `require_feedback` case (and
      `trap_pr_closed` custom-option-absent assertion); run and capture the failure.
- [x] T1.3 (RED) Add the `ANSWERED` declared-option, `ANSWERED` pure-custom, and `INVALIDATED`
      summary cases; run and capture the failure.

## Phase 2 — Web GREEN

- [x] T2.1 (GREEN) `DecisionCardItem.vue`: `CUSTOM_OPTION_ID`, `showCustomOption`,
      `useCustomAnswer`, `customAnswerMissing`, and the trap-guarded watcher.
- [x] T2.2 (GREEN) `canSubmit` blocks a missing custom answer; render the custom radio label and
      the `custom-answer-required-*` hint.
- [x] T2.3 (GREEN) `submitChoice` emits `selected_option: undefined` + trimmed `answer_text` for
      custom answers while preserving declared-option and trap payloads.
- [x] T2.4 (GREEN) Render the `ANSWERED` / `INVALIDATED` read-only summaries with submit form
      hidden and artifact rendering preserved.

## Phase 4 — QC round 1 repairs (accepted blockers)

- [x] T4.1 (RED) Add the `sentinel collision` regression to
      `web/src/components/DecisionCardItem.spec.ts` (declared literal `__sofa_custom__` option
      vs. the custom radio) and run it: `Tests 1 failed | 11 passed (12)`; failure is
      `custom-answer-required-dec-sentinel-1` rendering immediately for the declared option
      (QC-002 RED captured).
- [x] T4.2 (RED) Add the three whitespace-invariant cases (whitespace-only rejection, padded
      custom trimming, declared-note whitespace preservation) to the spec file.
- [x] T4.3 (GREEN) QC-002 fix: track custom mode in an independent UI-only `customSelected` flag
      (`useCustomAnswer = !isTrap && customSelected`), clear the declared selection on custom
      select, and reset the flag on any declared radio `@change`; `CUSTOM_OPTION_ID` stays only
      as the custom radio's DOM `value`. A declared option literally named `__sofa_custom__`
      now submits `selected_option: '__sofa_custom__'`.
- [x] T4.4 (GREEN) QC-003 coverage proven falsifiable by mutation testing (see `research.md`):
      dropping the custom trim, trimming declared notes, or un-trimming the emptiness guard
      each fails exactly one of the new tests; all mutations reverted.
- [x] T4.5 Targeted run — `cd web && npx vitest run src/components/DecisionCardItem.spec.ts`
      — PASS (12/12).
- [x] T4.6 `cd web && npm test -- --run` — PASS (18 files, 251/251 tests).
- [x] T4.7 `cd web && npm run typecheck` — PASS (exit 0).
- [x] T4.8 `go run ./scripts/build-webui.go` — PASS.
- [x] T4.9 `go test ./... -count=1` — PASS (all packages `ok`).
- [x] T4.10 `gofmt -l .` — PASS (no output).
- [x] T4.11 `go vet ./...` — PASS (exit 0).
- [x] T4.12 `go run ./scripts/check-go-quality.go` — PASS (exit 0).

## Phase 5 — QC round 2 repairs (accepted blockers)

- [x] T5.1 (QC-004) Add `default option resolution` tests: a non-first `recommended`
      (`rework` of `[approve, rework]`) must be pre-selected; an unmatched `recommended` and an
      absent `recommended` must both fall back to the first option.
- [x] T5.2 (QC-004) Add `answered option label rendering` tests: an ANSWERED card with distinct
      id/label `trap_options` renders the declared label (`Request rework`) in `.mono`, and an
      undeclared `selected_option` falls back to the raw id (`undeclared-choice`).
- [x] T5.3 (QC-005) Add `custom answer eligibility` tests: a `pause_for_human` card with declared
      options offers `Other (Custom answer)`, blocks/hints while blank, and emits
      `selected_option: undefined` + trimmed text; a non-trap card *without* options renders no
      custom radio/label/hint (and no radios at all) while keeping free-form submission.
- [x] T5.4 Falsifiability proven by mutation (each mutation reverted, 20/20 green afterwards):
      `initialOption` always first → `pre-selects a recommended option that is not the first one`
      fails; `answeredOptionLabel` always raw id → `renders the declared label rather than the raw
      option id` fails; custom radio rendered without declared options (both the `showCustomOption`
      length guard and the options-list `v-if` relaxed) → `keeps free-form submission and omits
      Other for a non-trap card without options` fails; eligibility restricted to
      `request_decision` → `offers Other (Custom answer) on a pause_for_human card` fails.
- [x] T5.5 `cd web && npx vitest run src/components/DecisionCardItem.spec.ts` — PASS (20/20).
- [x] T5.6 `cd web && npm test -- --run` — PASS (18 files, 259/259 tests).
- [x] T5.7 `cd web && npm run typecheck` — PASS (exit 0).
- [x] T5.8 `go run ./scripts/build-webui.go` — PASS.
- [x] T5.9 `go test ./... -count=1` — PASS (all packages `ok`).
- [x] T5.10 `gofmt -l .` — PASS (no output).
- [x] T5.11 `go vet ./...` — PASS (exit 0).
- [x] T5.12 `go run ./scripts/check-go-quality.go` — PASS (exit 0).

## Phase 3 — REFACTOR & Verification

- [x] T3.1 (REFACTOR) Tidy the component template/style with all tests green.
- [x] T3.2 `cd web && npx vitest run src/components/DecisionCardItem.spec.ts` — PASS
      (8/8 tests; 12/12 after Phase 4, 20/20 after the Phase 5 QC repairs).
- [x] T3.3 `cd web && npm test -- --run` — PASS (18 files, 247/247 tests).
- [x] T3.4 `cd web && npm run typecheck` — PASS (exit 0, no diagnostics).
- [x] T3.5 `go run ./scripts/build-webui.go` — PASS (vite build + `internal/webui/dist` sync).
- [x] T3.6 `go test ./... -count=1` — PASS (all packages `ok`, 0 failures).
- [x] T3.7 `gofmt -l .` — PASS (no output; see T3.10 for the authorized baseline remediation).
- [x] T3.8 `go vet ./...` — PASS (exit 0).
- [x] T3.9 `go run ./scripts/check-go-quality.go` — PASS (exit 0; gofmt, vet, and
      `go test -count=1` all green).
- [x] T3.10 (QC-001 baseline remediation, human-authorized on the node board) The pre-existing
      unformatted `DisableGPU: true` line in `internal/cli/worker_cmd_test.go` (introduced by
      prior commit `4d7a10e`) is aligned to `DisableGPU:    true`. This is a one-line gofmt-only,
      AST-neutral change needed for the mandatory repository-wide gofmt gate
      (`scripts/check-go-quality.go` walks every `*.go` file). The host-derived decision
      "Authorize a one-line gofmt alignment inside this slice and record it as a
      reviewer-approved baseline remediation" supersedes the earlier revert, so QC-001 is
      resolved with reviewer approval rather than by leaving the gate failing.

## RED evidence

`cd web && npx vitest run src/components/DecisionCardItem.spec.ts` before the component change:

```text
Test Files  1 failed (1)
Tests  5 failed | 3 passed (8)

× appends Other (Custom answer) after the declared options and keeps the default selection
  → expected false to be true // Object.is equality
× blocks submission and hints while a custom answer is blank, then emits a pure custom payload
  → Cannot call setValue on an empty DOMWrapper.
✓ keeps the declared-option payload semantics for non-trap cards
✓ never renders the custom option or hint for trap_human and keeps require_feedback blocking
✓ never renders the custom option for trap_pr_closed
× renders the answered option and note without the submit form
× renders an explicit Custom answer badge and text for pure custom answers
× renders the invalidated reason and preserves artifact rendering
```

## GREEN evidence

```text
src/components/DecisionCardItem.spec.ts (8 tests) 41ms
Test Files  1 passed (1)
Tests  8 passed (8)
```

Full gate run (T3.2–T3.9): 247/247 web tests, clean typecheck, successful embedded web UI
build, `go test ./...` all `ok`, `gofmt -l .` clean, `go vet ./...` clean, and
`go run ./scripts/check-go-quality.go` exit 0. Re-verified after the authorized T3.10
baseline gofmt remediation.
