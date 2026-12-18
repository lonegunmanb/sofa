# Tasks: Plugin Error Classification for Output Truncation and Mid-Stream Disconnects

## Phase 1 — Spec-First Artifacts

- [x] T001 Author `spec.md`, `plan.md` (including `## Old-Path Parity Table`), and `tasks.md` under `specs/fix-issues100-101-plugin-error-classification/`.

## Phase 2 — Red: Failing Tests

- [x] T002 Add Codex table-driven tests for output truncation (positive + negative config-400 controls), transient mid-stream disconnects, and explicit status `0` preservation.
- [x] T003 Add Codex `finishTurn` / `fakecodex` `RunTurn` regression for `turn/completed` failing with `max_output_tokens` and the next turn succeeding on the same session.
- [x] T004 Add Copilot table-driven tests for output truncation (including upstream status >=500 and `ErrorType=context_limit`) and mid-stream disconnect -> `TRANSIENT`/503.
- [x] T005 Add Claude pytest table-driven tests for output truncation (including negative config controls), `CONTEXT_LIMIT` naming, and mid-stream disconnect -> `TRANSIENT`/503.
- [x] T006 Add Agy pytest table-driven tests for output truncation, negative config controls, and mid-stream disconnect -> `TRANSIENT`/503.
- [x] T007 Run targeted tests and confirm new tests fail for the expected pre-fix reasons.

## Phase 3 — Green: Plugin Fixes

- [x] T008 Implement Codex `isOutputTruncatedMessage`, explicit-0 `errorDetail` semantics, truncation/transient priority in `classifyMessage`, and `finishTurn` inspection of `AdditionalDetail`/`CodexErrorInfo`.
- [x] T009 Implement Copilot output-truncation guards, transient disconnect needles, and TRANSIENT default 503 in `errors.go`.
- [x] T010 Implement Claude `is_output_truncated_message`, early guard in `classify_exception`, and aligned transient needles.
- [x] T011 Implement Agy `is_output_truncated_message`, early guard in `classify_exception`, aligned transient needles, and transient 503 default.

## Phase 4 — Verification & Closure

- [x] T012 Run changed-package `go test -race -count=1` for Codex and Copilot; run `pytest -q` for Claude and Agy.
- [x] T013 Run `golangci-lint` on changed Go packages and verify formatting with `gofmt`.
- [x] T014 Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`; verify only allowed paths changed.
