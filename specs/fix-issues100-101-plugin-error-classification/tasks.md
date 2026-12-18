# Tasks: Plugin Error Classification for #100 and #101

## Red (Failing Tests First)

- [x] T001 Codex: add table-driven tests in `plugins/sofa-harness-codex/internal/server/issue100_101_error_classification_test.go` for Issue #100 positives (`max_output_tokens` + truncation context, `output token limit`, `output tokens limit`, `reason/stop_reason/finish_reason: max_tokens/length`, quoted JSON variants, `finish_reason_max_tokens`, `stop_reason_max_tokens`), negative config-400 controls (`unsupported`, `invalid value`, `must be`, `unknown parameter`, `unrecognized`), Issue #101 disconnects (`stream disconnected before completion: Upstream request failed`, `connection closed`, `broken pipe`, `bad gateway`, `service unavailable`), and negative controls (permanent 4xx/auth/config paired with disconnect; truncation paired with disconnect). Also add `finishTurn` tests proving `AdditionalDetail` / `CodexErrorInfo` are inspected when `Message` is empty or lacks truncation detail, and `errorDetail` preserves explicit `0`.
- [x] T002 Codex: add a `fakecodex` mode and `RunTurn` test simulating `turn/completed` failing with `max_output_tokens` and the subsequent turn succeeding on the same session.
- [x] T003 Copilot: add `plugins/sofa-harness-copilot/internal/server/errors_issue100_101_test.go` table-driven tests for `classifyError` and `classifySessionErrorData` covering Issue #100 positives (including upstream `statusCode >= 500` and `errType == "context_limit"` returning `INTERNAL`/`0`), Issue #100 config-400 negatives, Issue #101 disconnect -> `TRANSIENT`/`503`, and permanent-4xx/truncation precedence negatives. Do not edit `server.go` or `thinkingproxy`.
- [x] T004 Claude: add `plugins/sofa-harness-claude/tests/test_issue100_101_error_classification.py` table-driven tests for Issue #100 positives + config-400 negatives, Issue #101 -> `TRANSIENT`/`503`, and verify context errors use `ERROR_CATEGORY_CONTEXT_LIMIT` (no `CONTEXT_LENGTH`).
- [x] T005 AGY: add `plugins/sofa-harness-agy/tests/test_issue100_101_error_classification.py` table-driven tests for Issue #100 positives + config-400 negatives, Issue #101 -> `TRANSIENT`/`503` (including no upstream status), and permanent-4xx/truncation precedence negatives.
- [x] T006 Run the new tests (Go targeted tests and `pytest -q` on the new Python files) and confirm they fail for the expected missing-classification reasons.

## Green (Minimal Production Implementation)

- [x] T007 Codex `internal/server/errors.go`: add `isOutputTruncatedMessage` and `isPermanentClientErrorMessage`; make `errorDetail` preserve explicit `0`; check output truncation before `CONTEXT_LIMIT`/`TRANSIENT` returning `INTERNAL`/`0`; classify mid-stream disconnects as `TRANSIENT`/`503` guarded by permanent-client and truncation checks; keep generic INTERNAL fallback at `500` when code is `0`.
- [x] T008 Codex `internal/server/server.go`: in `finishTurn`, combine `Message`, `AdditionalDetail`, and `CodexErrorInfo` for classification and preserve original message text.
- [x] T009 Codex `internal/server/fakecodex_test.go`: implement the scripted `max_output_tokens` failure-then-success mode used by T002.
- [x] T010 Copilot `internal/server/errors.go`: add `isOutputTruncatedMessage`; early-return `INTERNAL`/`0` from `classifyError` and `classifySessionErrorData`; add disconnect needles and `TRANSIENT -> 503` default; add permanent-client guard before transient mapping.
- [x] T011 Claude `src/sofa_harness_claude/backend.py`: add `is_output_truncated_message`; early-return `INTERNAL`/`0` in `classify_exception`; add mid-stream disconnect needles and permanent-client guard before transient.
- [x] T012 AGY `src/sofa_harness_agy/backend.py`: add `is_output_truncated_message`; early-return `INTERNAL`/`0` in `classify_exception`; add mid-stream disconnect needles with `status_code or 503` and permanent-client guard before transient.

## Refactor & Verification

- [x] T013 Run targeted changed-package tests: Codex `go test ./internal/server -race -count=1`, Copilot `go test ./internal/server -race -count=1` (targeted issue tests first, then whole package), Claude `pytest -q plugins/sofa-harness-claude/tests`, AGY `pytest -q plugins/sofa-harness-agy/tests`.
- [x] T014 Run `golangci-lint` (root `.golangci.yml`) on changed Go plugin modules (`plugins/sofa-harness-codex`, `plugins/sofa-harness-copilot`) and `gofmt` check on changed Go files.
- [x] T015 Self-diff audit: confirm only allowed isolation paths changed; verify no `git` commands were run; check `funlen <= 80`, `gocognit <= 30`, error wrapping, and no unused helpers.
- [x] T016 Write `/.sofa/artifacts/summary.md` with `## Production Wiring` (exact production caller `file:line`) and `## Rerun & Compat Tests` (exact `TestXxx` / pytest names), and mark all tasks complete.

## QC Round 1 Rework (Blockers QC-001 through QC-005)

- [x] T017 Add failing adversarial rows to all four plugin test matrices for permanent typed 400/422 disconnects, labeled `HTTP 409`, Claude labeled `HTTP 403`, Copilot config-under-503, and `unrecognized chunk type` versus `unrecognized parameter max_output_tokens`.
- [x] T018 Add failing exact-reason rows (`context length exceeded: {"finish_reason":"length_limit"}`) to all four plugin matrices while retaining complete `length`/`max_tokens` positives.
- [x] T019 Add failing Codex `finishTurn` rows for top-level `maxOutputTokens` tag and dedicated `max_output_tokens` detail winning over disconnect text, plus auxiliary request-setting/request-ID rows proving primary-message-only classification.
- [x] T020 Fix Codex classification/turn-error parsing: contextual config validation, labeled/permanent status guards, exact reason matching, top-level structured truncation detection, and auxiliary metadata isolation.
- [x] T021 Fix Copilot classification: contextual config validation, exact reason matching, permanent status/labeled-text transient guards, and config guard before typed-5xx transient mapping.
- [x] T022 Fix Claude classification: contextual config validation, exact reason matching, labeled 403 authz, permanent status/labeled-text transient guards.
- [x] T023 Fix AGY classification: contextual config validation, exact reason matching, permanent status/labeled-text transient guards.
- [x] T024 Run targeted changed-package tests, `-race`, `golangci-lint`, and pytest; self-diff audit; update `/.sofa/artifacts/summary.md` mandatory sections.

## Mandatory Negative / Adversarial Test Matrix

| Case | Expected |
| --- | --- |
| `max_output_tokens` + `invalid value` / `must be` / `unsupported` / `unknown parameter` / `unrecognized` | NOT output truncation; keeps config/400 or unsupported classification |
| Output truncation + upstream HTTP 500 or Copilot `errType=context_limit` | `INTERNAL` / `0` in all plugins |
| Output truncation + `stream disconnected` | `INTERNAL` / `0` (truncation wins over transient) |
| `stream disconnected` + `400 Bad Request` / `invalid value` / `unsupported` | NOT `TRANSIENT` |
| `stream disconnected` + `401 Unauthorized` | `AUTHENTICATION` / `401` (permanent wins) |
| `"stream disconnected before completion: Upstream request failed"` | `TRANSIENT` / `503` |
| Plain `"context length exceeded"` | `CONTEXT_LIMIT` / `400` (Claude uses `ERROR_CATEGORY_CONTEXT_LIMIT`) |
| Codex `turn/completed` with empty/lacking message + `additionalDetails` / `codexErrorInfo` truncation | `INTERNAL` / `0`, next turn succeeds on same session |
| `stream disconnected before completion: Upstream request failed` + typed 400/422 or labeled `HTTP 409` | Non-`TRANSIENT`, unchanged message, supplied 400/422 preserved |
| Claude `stream disconnected: HTTP 403` | `AUTHORIZATION` / `403`, unchanged message |
| Copilot `stream disconnected ... invalid value for max_output_tokens` + typed 503 | Non-`TRANSIENT`, unchanged message |
| `stream disconnected ... unrecognized chunk type` vs `unrecognized parameter max_output_tokens` | `TRANSIENT` / `503` vs non-`TRANSIENT` |
| `context length exceeded: {"finish_reason":"length_limit"}` | `CONTEXT_LIMIT` (prefix `length` is not a match) |
| Codex top-level `maxOutputTokens` tag or dedicated `max_output_tokens` detail + disconnect | `INTERNAL` / `0` with truncation marker |
| Codex echoed `request.max_output_tokens` or `requestId` containing `401` | Primary message/category unchanged; auxiliary text excluded |
