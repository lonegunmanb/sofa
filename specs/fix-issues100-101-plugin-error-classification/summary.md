# Summary: Issues #100/#101 Plugin Error Classification

Implemented consistent output-truncation classification (Issue #100, Part A) and transient mid-stream disconnect classification (Issue #101) across all four harness plugins, with no changes outside the assigned sibling-isolation paths (`plugins/sofa-harness-codex/**`, `plugins/sofa-harness-copilot/internal/server/errors.go` + `*_test.go`, `plugins/sofa-harness-claude/**`, `plugins/sofa-harness-agy/**`, and this spec directory).

## Behavior

- **Issue #100 (output truncation):** Each plugin now recognizes `max_output_tokens` plus truncation context, `output token(s) limit`, `finish_reason`/`stop_reason`/`reason` set to `max_tokens` or `length` (including `finish_reason_max_tokens` / `stop_reason_max_tokens`), and always classifies these as `ERROR_CATEGORY_INTERNAL` with HTTP status `0`, preserving the original provider message.
- **Negative controls:** Parameter/config validation phrases (`unsupported`, `invalid value`, `must be`, `unknown parameter`, `unrecognized`) are explicitly excluded from truncation matching and remain non-truncation 400/unsupported outcomes.
- **Issue #101 (mid-stream disconnect):** `stream disconnected`, `upstream request failed`, `connection closed`, `broken pipe`, `bad gateway`, and `service unavailable` classify as `ERROR_CATEGORY_TRANSIENT` with default HTTP `503`, unless paired with output truncation or a permanent auth/4xx config failure. Explicit upstream status codes are preserved.
- **Codex specific:** `errorDetail` now preserves an explicitly requested `0` status (defaulting moved to `errorDetailWithDefaultStatus`); `finishTurn`/`turnErrorDetail` inspect `AdditionalDetail` and `CodexErrorInfo` (normalizing camelCase to snake_case) when `Message` is empty or lacks truncation detail.
- **Copilot specific:** `classifyError` and `classifySessionErrorData` guard output truncation before `ErrorType=context_limit` or `statusCode >= 500` classification; `TRANSIENT` defaults to `503`.
- **Claude/Agy specific:** `classify_exception` guards output truncation before context-limit/unsupported/transient branches; transient defaults to `503`. Claude continues to use `ERROR_CATEGORY_CONTEXT_LIMIT` (never `CONTEXT_LENGTH`).

## Production Wiring

- Codex `errorDetail` (explicit-0 preservation): `plugins/sofa-harness-codex/internal/server/errors.go:15`
- Codex `errorDetailWithDefaultStatus` (category defaulting): `plugins/sofa-harness-codex/internal/server/errors.go:22`
- Codex `classifyCodexError` -> `classifyMessage`: `plugins/sofa-harness-codex/internal/server/errors.go:71`
- Codex `classifyMessage` (truncation + transient priority): `plugins/sofa-harness-codex/internal/server/errors.go:83`
- Codex `isOutputTruncatedMessage`: `plugins/sofa-harness-codex/internal/server/errors.go:153`
- Codex `isTransientMessage`: `plugins/sofa-harness-codex/internal/server/errors.go:241`
- Codex `classifyCodexError` production callers: `plugins/sofa-harness-codex/internal/server/server.go:365`, `:377`, `:401`, `:428`, `:458`, `:519`, `:865`
- Codex `finishTurn` caller (`runTurn` turn completion): `plugins/sofa-harness-codex/internal/server/server.go:908` -> `finishTurn` at `:1447` -> `turnErrorDetail` at `:1467`
- Copilot `classifyError`: `plugins/sofa-harness-copilot/internal/server/errors.go:23`
- Copilot `classifySessionErrorData`: `plugins/sofa-harness-copilot/internal/server/errors.go:99`
- Copilot `isTransientMessage`: `plugins/sofa-harness-copilot/internal/server/errors.go:204`
- Copilot `defaultStatusForCategory` (`TRANSIENT` -> `503`): `plugins/sofa-harness-copilot/internal/server/errors.go:239`
- Copilot `isOutputTruncatedMessage`: `plugins/sofa-harness-copilot/internal/server/errors.go:260`
- Copilot production callers: `plugins/sofa-harness-copilot/internal/server/server.go:785`, `:798`, `:1009`, `:1015` (`classifySessionErrorData`), `:1017`, `:1067`, `:1116`, `:1124`, `:1128`, `:1134`, `:1144`, `:1188`, `:1201`
- Claude `is_output_truncated_message`: `plugins/sofa-harness-claude/src/sofa_harness_claude/backend.py:168`
- Claude `classify_exception`: `plugins/sofa-harness-claude/src/sofa_harness_claude/backend.py:234`; production caller `plugins/sofa-harness-claude/src/sofa_harness_claude/servicer.py:193`
- Agy `is_output_truncated_message`: `plugins/sofa-harness-agy/src/sofa_harness_agy/backend.py:246`
- Agy `classify_exception`: `plugins/sofa-harness-agy/src/sofa_harness_agy/backend.py:312`; production callers `plugins/sofa-harness-agy/src/sofa_harness_agy/servicer.py:255`, `:404`, `:408`, `:428`, `:430`, `:489`, `:510`, `:521`

## Rerun & Compat Tests

### Commands

- Codex: `cd plugins/sofa-harness-codex && go test -race -count=1 ./internal/server`
- Codex lint: `cd plugins/sofa-harness-codex && golangci-lint run --config ../../.golangci.yml ./...`
- Copilot: `cd plugins/sofa-harness-copilot && go test -race -count=1 ./internal/server`
- Copilot lint: `cd plugins/sofa-harness-copilot && golangci-lint run --config ../../.golangci.yml ./...`
- Claude: `cd plugins/sofa-harness-claude && pytest -q`
- Agy: `cd plugins/sofa-harness-agy && pytest -q`

### Exact Tests Added

- Codex (`plugins/sofa-harness-codex/internal/server/issue100_101_test.go`):
  - `TestIssue100ClassifyOutputTruncation` — positive truncation forms -> `INTERNAL`/0 with original message preserved; negative config/validation controls -> non-truncation 400.
  - `TestIssue101ClassifyTransientMidStreamDisconnects` — `stream disconnected before completion: Upstream request failed` and equivalents -> `TRANSIENT`/503; permanent 4xx/auth controls stay permanent.
  - `TestErrorDetailPreservesExplicitZeroStatus` — explicit `0` is not coerced to `500`.
  - `TestFinishTurnInspectsAdditionalDetailAndCodexErrorInfo` — `AdditionalDetail` and `CodexErrorInfo` (camelCase) drive truncation classification when `Message` is empty/insufficient.
  - `TestRunTurnOutputTruncationThenSameSessionSuccess` — `fakecodex` `turn/completed` failing with `max_output_tokens` returns `INTERNAL`/0 and the next turn succeeds on the same session.
- Copilot (`plugins/sofa-harness-copilot/internal/server/issue100_101_test.go`):
  - `TestIssue100CopilotOutputTruncationClassification` — output truncation wins over `statusCode >= 500` and `ErrorType == "context_limit"`, returning `INTERNAL`/0; config validation stays non-truncation 400.
  - `TestIssue101CopilotTransientMidStreamDisconnects` — `stream disconnected before completion: Upstream request failed` and equivalents -> `TRANSIENT`/503; permanent 4xx/auth controls stay permanent.
- Claude (`plugins/sofa-harness-claude/tests/test_issues100_101_error_classification.py`):
  - `test_issue100_output_truncation_is_internal_zero`
  - `test_issue100_parameter_validation_is_not_truncation`
  - `test_issue100_config_validation_without_status_is_not_truncation`
  - `test_issue100_context_limit_uses_context_limit_category`
  - `test_issue101_mid_stream_disconnect_is_transient_503`
  - `test_issue101_permanent_4xx_is_not_transient`
- Agy (`plugins/sofa-harness-agy/tests/test_issues100_101_error_classification.py`):
  - `test_issue100_output_truncation_is_internal_zero`
  - `test_issue100_parameter_validation_is_not_truncation`
  - `test_issue100_config_validation_without_status_is_not_truncation`
  - `test_issue100_context_limit_uses_context_limit_category`
  - `test_issue101_mid_stream_disconnect_is_transient_503`
  - `test_issue101_permanent_4xx_is_not_transient`

### Verification Results

- Codex `go test -race -count=1 ./internal/server`: PASS; `golangci-lint`: 0 issues.
- Copilot `go test -race -count=1 ./internal/server`: PASS; `golangci-lint`: 0 issues.
- Claude `pytest -q`: PASS (190 passed).
- Agy `pytest -q`: PASS (88 passed).
- Scope audit: only the allowed plugin and spec paths were modified; `nib/**`, `pkg/**`, `internal/**`, `proto/**`, and `plugins/sofa-harness-copilot/internal/server/server.go` are untouched.
