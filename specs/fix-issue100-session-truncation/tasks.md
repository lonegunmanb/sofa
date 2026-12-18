# Tasks: Host `nib/session` Bounded `max_output_tokens` Recovery

**Feature Directory**: `specs/fix-issue100-session-truncation/`

## Phase 1 — Regression Tests (Red)

- [x] **T001** [US1] Add `nib/session/issue100_max_output_tokens_test.go` matcher tests covering all
  true truncation patterns and parameter/config validation negative controls (`unsupported`,
  `invalid value`, `must be`, `unknown parameter`, `unrecognized`), plus permanent-category and
  non-`HarnessError` exclusions.
- [x] **T002** [US1] Add `RetryExecutor.isModelCallRetryable` tests proving output truncation is
  never retried even when `ErrorMessageRegex` matches `incomplete` or `500`, while non-truncation
  regex/transient errors still retry.
- [x] **T003** [US2] Add Work-session test for a single truncation nudge recovery: one session open,
  no close before completion, `1/3` warning with original error, phase-aware work prompt, and
  successful completion.
- [x] **T004** [US2] Add adversarial bound tests: four consecutive truncations surface the original
  `*runtime.HarnessError` after three `1/3`..`3/3` warnings; nine truncations separated by
  successful turns stop at the per-phase bound of eight.
- [x] **T005** [US2] Add gate-interaction tests: deferred mid-turn interjections merge into the nudge
  while `pendingTurnInterjections` remains for recovery; active pause/checkpoint/human reminders are
  appended; `DrainDeferredInterjections` is nil-safe.
- [x] **T006** [US3] Add context-handoff priority test: truncation with ready
  `TurnPreemptContextHandoff` rotates to a fresh session and sends the handoff prompt instead of a
  nudge.
- [x] **T007** [US4] Add turn-zero adversarial test: pre-turn human board message -> first-turn
  `max_output_tokens` -> nudge -> Issue #82 `No tool output found for tool call` -> fresh session
  retains original prompt and board message, replies via `sofa_post_message`, and completes without
  Gate 4 deadlock.
- [x] **T008** [US5] Add cross-phase tests for `RunQCPhase`, `RunArbitratorPhase` (including recovery
  parity after orphaned tool output), and `RunWorkNegotiationTurn` (nudge names
  `sofa_qc_respond_review` and does not instruct patches/locked workspace tools).
- [x] **T009** Run focused tests and confirm expected failure before production changes.

## Phase 2 — Production Implementation (Green)

- [x] **T010** Implement `isOutputTruncatedMessage` and `isOutputTruncatedError` in
  `nib/session/recovery.go` with validation-error exclusion, truncation patterns, and
  `HarnessError` category filtering.
- [x] **T011** Update `RetryExecutor.isModelCallRetryable` in `nib/session/watchdog.go` to return
  `false` for output truncation before regex matching.
- [x] **T012** Add nil-safe `GateController.DrainDeferredInterjections` in `nib/session/gates.go`
  without clearing `pendingTurnInterjections`.
- [x] **T013** Refactor `nib/session/runner.go` first-turn prompt construction to preserve
  `initialTaskPrompt` excluding recent diary summary.
- [x] **T014** Implement bounded truncation handling, handoff priority, phase-aware continuation
  prompt (warning emission, reminders, deferred interjections), and original error surfacing in
  `nib/session/runner.go` while keeping `funlen <= 80` / `gocognit <= 30`.
- [x] **T015** Implement turn-zero truncation + Issue #82 recovery prompt rebuild from
  `initialTaskPrompt` plus split-work note and active pause/human reminders.
- [x] **T016** Wire `sessionRecovery` into `openArbitratorPhaseSession` and `RunArbitratorPhase`
  parity with `RunQCPhase`.

## Phase 3 — Verification & Closure

- [x] **T017** Run `gofmt`, focused `go test -race ./nib/session -count=1`,
  `golangci-lint run ./nib/session/...`, `go run ./cmd/nibboundary ./nib/session/...`, and
  `TestProductionFilesNeverInvokeGit`.
- [x] **T018** Write `/.sofa/artifacts/summary.md` with exact `## Production Wiring` and
  `## Rerun & Compat Tests` sections.
