# Summary: Issues #100/#101 Plugin Error Classification

Implemented consistent output-truncation classification (Issue #100, Part A) and transient mid-stream disconnect classification (Issue #101) across all four harness plugins, with no changes outside the assigned sibling-isolation paths (`plugins/sofa-harness-codex/**`, `plugins/sofa-harness-copilot/internal/server/errors.go` + `*_test.go`, `plugins/sofa-harness-claude/**`, `plugins/sofa-harness-agy/**`, and this spec directory).

## Behavior

- **Issue #100 (output truncation):** Each plugin now recognizes `max_output_tokens` plus truncation context, `output token(s) limit`, `finish_reason`/`stop_reason`/`reason` set to `max_tokens` or `length` (including `finish_reason_max_tokens` / `stop_reason_max_tokens`), and always classifies these as `ERROR_CATEGORY_INTERNAL` with HTTP status `0`, preserving the original provider message.
- **Boundary-safe matching:** Reason fields require exact boundary-delimited `length` or `max_tokens` values in plain or JSON forms; `max_output_tokens` requires clause-local output-truncation context and rejects `=` assignments and unrelated rate-limit wording. Parameter/config validation phrases (`unsupported`, `invalid value`, `must be`, `unknown parameter`, `unrecognized`) are explicitly excluded and remain non-truncation 400/unsupported outcomes.
- **Issue #101 (mid-stream disconnect):** `stream disconnected`, `upstream request failed`, `connection closed`, `broken pipe`, `bad gateway`, and `service unavailable` classify as `ERROR_CATEGORY_TRANSIENT` with default HTTP `503`, unless guarded by an explicit permanent 4xx status, structured permanent status, or configuration-validation error. Bare token counts such as `429` and `1401` are not treated as HTTP statuses.
- **Structured precedence:** Structured auth/rate/4xx status and legacy typed exceptions remain authoritative over config-text fallbacks in Codex, Copilot, Claude, and Agy.
- **Codex specific:** `errorDetail` preserves an explicitly requested `0` status (defaulting moved to `errorDetailWithDefaultStatus`); `finishTurn`/`turnErrorDetail` classify auxiliary `AdditionalDetail` and `CodexErrorInfo` from normalized detection copies while exporting raw visible text through the session scrubber before bounding. Auxiliary truncation only refines a generic INTERNAL/500 primary and never overrides permanent validation/auth/context results or trims primary whitespace.
- **Copilot specific:** `classifyError` and `classifySessionErrorData` guard output truncation before `ErrorType=context_limit` or `statusCode >= 500`, preserve structured permanent status/typed errors, then apply config guards before transient disconnects; `TRANSIENT` defaults to `503`.
- **Claude/Agy specific:** `classify_exception` guards output truncation before context-limit/unsupported/transient branches, keeps typed exceptions and structured auth/rate/4xx status ahead of config fallbacks, and parses explicit textual HTTP statuses without bare digit heuristics. Claude continues to use `ERROR_CATEGORY_CONTEXT_LIMIT` (never `CONTEXT_LENGTH`).

## Production Wiring

- Codex `errorDetail` (explicit-0 preservation): `plugins/sofa-harness-codex/internal/server/errors.go:17`
- Codex `errorDetailWithDefaultStatus` (category defaulting): `plugins/sofa-harness-codex/internal/server/errors.go:28`
- Codex `classifyCodexError` -> `classifyMessage`: `plugins/sofa-harness-codex/internal/server/errors.go:73`
- Codex `classifyMessage` (truncation + permanent-status/config/transient precedence): `plugins/sofa-harness-codex/internal/server/errors.go:85`
- Codex `classifyPermanentMessage`: `plugins/sofa-harness-codex/internal/server/errors.go:123`
- Codex `explicitHTTPStatus` / `isPermanentText4xx`: `plugins/sofa-harness-codex/internal/server/errors.go:198`, `:164`
- Codex `isOutputTruncatedMessage` / `containsReasonValue` / `containsOutputTokenTruncation`: `plugins/sofa-harness-codex/internal/server/errors.go:213`, `:240`, `:281`
- Codex `isPermanentClientConfigMessage` / `isTransientMessage`: `plugins/sofa-harness-codex/internal/server/errors.go:378`, `:391`
- Codex `classifyCodexError` production callers: `plugins/sofa-harness-codex/internal/server/server.go:365`, `:377`, `:401`, `:428`, `:458`, `:519`, `:865`
- Codex `finishTurn` caller (`runTurn` turn completion): `plugins/sofa-harness-codex/internal/server/server.go:908` -> `finishTurn` at `:1447` -> `turnErrorDetail` at `:1468` -> scrub-and-bound `finishErrorDetail` at `:1496`
- Copilot `classifyError`: `plugins/sofa-harness-copilot/internal/server/errors.go:25`
- Copilot `classifySessionErrorData`: `plugins/sofa-harness-copilot/internal/server/errors.go:43`
- Copilot `classifyNormalized`: `plugins/sofa-harness-copilot/internal/server/errors.go:66`
- Copilot `permanentTextDetail` / `configValidationDetail`: `plugins/sofa-harness-copilot/internal/server/errors.go:163`, `:183`
- Copilot `isTransientMessage` / `defaultStatusForCategory` (`TRANSIENT` -> `503`): `plugins/sofa-harness-copilot/internal/server/errors.go:255`, `:293`
- Copilot `isOutputTruncatedMessage` / `explicitHTTPStatus` / `containsReasonValue` / `containsOutputTokenTruncation`: `plugins/sofa-harness-copilot/internal/server/errors.go:314`, `:349`, `:362`, `:403`
- Copilot production callers: `plugins/sofa-harness-copilot/internal/server/server.go:785`, `:798`, `:833`, `:837`, `:1009`, `:1015` (`classifySessionErrorData`), `:1017`, `:1067`, `:1116`, `:1124`, `:1128`, `:1134`, `:1144`, `:1188`, `:1201`
- Claude `is_output_truncated_message` / `classify_exception`: `plugins/sofa-harness-claude/src/sofa_harness_claude/backend.py:248`, `:327`; production caller `plugins/sofa-harness-claude/src/sofa_harness_claude/servicer.py:193`
- Claude boundary/status helpers `_is_config_validation_message` / `_explicit_http_status` / `_contains_reason_value` / `_contains_output_token_truncation`: `plugins/sofa-harness-claude/src/sofa_harness_claude/backend.py:127`, `:153`, `:176`, `:232`
- Agy `is_output_truncated_message` / `classify_exception`: `plugins/sofa-harness-agy/src/sofa_harness_agy/backend.py:325`, `:415`; production callers `plugins/sofa-harness-agy/src/sofa_harness_agy/servicer.py:255`, `:404`, `:408`, `:428`, `:430`, `:489`, `:510`, `:521`
- Agy boundary/status helpers `_is_config_validation_message` / `_explicit_http_status` / `_contains_reason_value` / `_contains_output_token_truncation`: `plugins/sofa-harness-agy/src/sofa_harness_agy/backend.py:204`, `:230`, `:253`, `:309`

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
  - `TestIssue100TruncationReasonBoundariesAndOutputContext` — prose/JSON reason boundaries, suffix rejection, rate/assignment rejection, and numeric token-count rows (QC-002/QC-003).
  - `TestIssue100NumericPrecedenceUsesExplicitStatusSignals` — `429`/`1401` token counts stay `INTERNAL`/0 while explicit auth/rate controls stay `AUTHENTICATION`/401 and `RATE_LIMIT`/429 (QC-003).
  - `TestIssue101ClassifyTransientMidStreamDisconnects` — disconnect forms -> `TRANSIENT`/503; permanent 4xx/auth controls stay permanent.
  - `TestIssue101PermanentStatusGuardsDisconnectRetry` — textual 400/422 and structured 422 block disconnect retry and preserve exact messages (QC-004).
  - `TestIssue100StructuredAuthBeatsConfigHeuristic` — structured 401 overrides config wording at both entry points (QC-005).
  - `TestErrorDetailPreservesExplicitZeroStatus` — explicit `0` is not coerced to `500`.
  - `TestFinishTurnInspectsAdditionalDetailAndCodexErrorInfo` — `AdditionalDetail` and `CodexErrorInfo` (camelCase) drive truncation classification when `Message` is empty/insufficient.
  - `TestFinishTurnAuxiliaryTruncationGating` — validation/auth/context primaries are not overridden by auxiliary fields, whitespace is preserved, and camelCase auxiliary truncation refines only generic failures (QC-006).
  - `TestFinishTurnAuxiliaryDiagnosticsAreScrubbed` — both `AdditionalDetail` and structured `CodexErrorInfo` secrets become `[REDACTED]` before export (QC-001).
  - `TestRunTurnOutputTruncationThenSameSessionSuccess` — `fakecodex` `turn/completed` failing with `max_output_tokens` returns `INTERNAL`/0 and the next turn succeeds on the same session.
- Copilot (`plugins/sofa-harness-copilot/internal/server/issue100_101_test.go`):
  - `TestIssue100CopilotOutputTruncationClassification` — output truncation wins over `statusCode >= 500` and `ErrorType == "context_limit"`, returning `INTERNAL`/0; config validation stays non-truncation 400.
  - `TestIssue100CopilotTruncationReasonBoundariesAndOutputContext` — prose/JSON boundary positives and suffix/rate/assignment negatives across both entry points (QC-002).
  - `TestIssue101CopilotTransientMidStreamDisconnects` — `stream disconnected before completion: Upstream request failed` and equivalents -> `TRANSIENT`/503; permanent 4xx/auth controls stay permanent.
  - `TestIssue101CopilotPermanentStatusAndConfigGuardDisconnectRetry` — textual 400/422 and structured 503 config failures stay non-transient with exact messages (QC-004).
  - `TestIssue100CopilotStructuredAuthBeatsConfigHeuristic` — structured 401 wins over config wording at both entry points (QC-005).
- Claude (`plugins/sofa-harness-claude/tests/test_issues100_101_error_classification.py`):
  - `test_issue100_output_truncation_is_internal_zero`
  - `test_issue100_parameter_validation_is_not_truncation`
  - `test_issue100_config_validation_without_status_is_not_truncation`
  - `test_issue100_context_limit_uses_context_limit_category`
  - `test_issue101_mid_stream_disconnect_is_transient_503`
  - `test_issue101_permanent_4xx_is_not_transient`
  - `test_issue100_prose_reason_boundaries_are_truncation`
  - `test_issue100_truncation_negative_boundaries`
  - `test_issue101_permanent_text_status_guards_disconnect`
  - `test_issue100_structured_auth_beats_config_heuristic`
  - `test_issue100_typed_exceptions_keep_category_priority`
- Agy (`plugins/sofa-harness-agy/tests/test_issues100_101_error_classification.py`):
  - `test_issue100_output_truncation_is_internal_zero`
  - `test_issue100_parameter_validation_is_not_truncation`
  - `test_issue100_config_validation_without_status_is_not_truncation`
  - `test_issue100_context_limit_uses_context_limit_category`
  - `test_issue101_mid_stream_disconnect_is_transient_503`
  - `test_issue101_permanent_4xx_is_not_transient`
  - `test_issue100_prose_reason_boundaries_are_truncation`
  - `test_issue100_truncation_negative_boundaries`
  - `test_issue101_permanent_text_status_guards_disconnect`
  - `test_issue100_structured_auth_beats_config_heuristic`
  - `test_issue100_key_error_keeps_session_not_found_priority`

### Verification Results

- Codex `go test -race -count=1 ./internal/server`: PASS (`59.925s`); `golangci-lint run --config ../../.golangci.yml ./internal/server`: 0 issues.
- Copilot `go test -race -count=1 ./internal/server`: PASS (`1.081s`); `golangci-lint run --config ../../.golangci.yml ./internal/server`: 0 issues.
- Claude `pytest -q`: PASS (`201 passed`).
- Agy `pytest -q`: PASS (`97 passed`).
- Formatting: `gofmt -l` on changed Go files produced no output; `git diff --check` is clean.
- Scope audit: only the allowed plugin and spec paths were modified; `nib/**`, `pkg/**`, `internal/**`, `proto/**`, and `plugins/sofa-harness-copilot/internal/server/server.go` are untouched.
