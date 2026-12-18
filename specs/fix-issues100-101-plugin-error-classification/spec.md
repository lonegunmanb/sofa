# Feature Specification: Plugin Error Classification for Output Truncation and Mid-Stream Disconnects (Issues #100/#101)

**Feature Directory**: `specs/fix-issues100-101-plugin-error-classification/`

**Issues**: GitHub Issue #100 (Part A: plugin-side `max_output_tokens` output-truncation classification) and GitHub Issue #101 (transient mid-stream disconnect classification) across all four harness plugins.

## Problem

Provider responses can stop because the model hit its output-token ceiling (`max_output_tokens` / `finish_reason: length` / `stop_reason: max_tokens`) or fail mid-stream (`stream disconnected before completion: Upstream request failed`). Today the plugins misclassify these:

1. Output truncation is absorbed by generic context-window rules (`ERROR_CATEGORY_CONTEXT_LIMIT`), unsupported-capability heuristics, or 5xx/transient heuristics, causing permanent accounting/fallback mistakes or blind retries instead of preserving the original diagnostic as `ERROR_CATEGORY_INTERNAL` with `HttpStatusCode = 0`.
2. Mid-stream disconnects that should be retried automatically are either left as opaque `INTERNAL` errors or lose their default `503` status, preventing `RetryPolicy` from retrying them.

## Requirements

### Part A — Issue #100 Output-Truncation Classification

- **FR-1 (Consistent helper)**: All four plugins implement the same recognition rules via `isOutputTruncatedMessage(lower)` (Go) / `is_output_truncated_message(lower)` (Python):
  - Exclude parameter/config validation errors containing `unsupported`, `invalid value`, `must be`, `unknown parameter`, or `unrecognized`.
  - Recognize `max_output_tokens` plus truncation context, `output token(s) limit`, `reason`/`stop_reason`/`finish_reason` set to `max_tokens` or `length` (plain or JSON forms), `finish_reason_max_tokens`, and `stop_reason_max_tokens`.
- **FR-2 (Classification priority)**: Output-truncation errors MUST classify as `ERROR_CATEGORY_INTERNAL` with `HttpStatusCode = 0`, preserving the original error message, and MUST NOT fall into `ERROR_CATEGORY_CONTEXT_LIMIT`, `ERROR_CATEGORY_UNSUPPORTED_CAPABILITY`, or `ERROR_CATEGORY_TRANSIENT`.
- **FR-3 (Codex)**: `classifyMessage` checks output truncation before context-limit and transient branches. `errorDetail` must preserve an explicitly requested `0` HTTP status for `INTERNAL` instead of defaulting to `500`. `finishTurn` inspects `AdditionalDetail` and `CodexErrorInfo` when `Turn.Error.Message` is empty or lacks truncation detail. A `fakecodex` `RunTurn` test proves a `turn/completed` failure with `max_output_tokens` is reported as `INTERNAL`/0 and the next turn succeeds on the same session.
- **FR-4 (Copilot)**: `classifyError` and `classifySessionErrorData` guard output truncation first, returning `ERROR_CATEGORY_INTERNAL` with `HttpStatusCode = 0` even when the upstream status is `>= 500` or `ErrorType == "context_limit"`.
- **FR-5 (Claude & Agy)**: `classify_exception` returns `ERROR_CATEGORY_INTERNAL` with `http_status_code = 0` for output truncation before `CONTEXT_LIMIT`/`UNSUPPORTED_CAPABILITY`/`TRANSIENT` branches. Claude uses `ERROR_CATEGORY_CONTEXT_LIMIT` (never `CONTEXT_LENGTH`).

### Part B — Issue #101 Transient Mid-Stream Disconnect Classification

- **FR-6 (Transient patterns)**: Mid-stream disconnects including `stream disconnected`, `upstream request failed`, `connection closed`, `broken pipe`, `bad gateway`, and `service unavailable` classify as `ERROR_CATEGORY_TRANSIENT` with default HTTP `503` (unless the error is output truncation or a permanent 4xx client/auth/config error).
- **FR-7 (All four plugins)**: Codex `classifyMessage`, Copilot `classifyError`/`classifySessionErrorData`, Claude `classify_exception`, and Agy `classify_exception` align on `"stream disconnected before completion: Upstream request failed"` -> `ERROR_CATEGORY_TRANSIENT`/`503`.
- **FR-8 (Negative controls)**: Parameter/config validation errors (e.g. `unsupported parameter`, `invalid value`, `must be`, `unknown parameter`, `unrecognized`) remain non-truncation and non-transient; permanent 4xx/auth errors remain permanent.

## Scope / Parallel Sibling Isolation

Allowed write paths only:

- `plugins/sofa-harness-codex/**`
- `plugins/sofa-harness-copilot/internal/server/errors.go` and `plugins/sofa-harness-copilot/internal/server/*_test.go`
- `plugins/sofa-harness-claude/**`
- `plugins/sofa-harness-agy/**`
- `specs/fix-issues100-101-plugin-error-classification/**`

Out of scope: `nib/**`, `pkg/**`, `internal/**`, `proto/**`, and `plugins/sofa-harness-copilot/internal/server/server.go` or `internal/thinkingproxy/**`.

## Success Criteria

- Table-driven tests in all four plugins cover positive Issue #100 messages and negative config/4xx controls.
- Table-driven tests in all four plugins cover Issue #101 mid-stream disconnect messages -> `TRANSIENT`/503.
- Codex `RunTurn` fakecodex regression proves truncation error classification and same-session next-turn success.
- Changed Go packages pass `go test -race -count=1`; Python plugin tests pass `pytest -q`; `golangci-lint` passes on changed Go packages.
