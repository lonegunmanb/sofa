# Feature Specification: Plugin Error Classification for Output Truncation (#100) and Mid-Stream Disconnects (#101)

**Feature Branch**: `fix-issues100-101-plugin-error-classification`

**Created**: 2026-12-18

**Status**: Draft

**Input**: Implement GitHub Issue #100 (Part A: plugin-side `max_output_tokens` output-truncation classification) AND GitHub Issue #101 (transient mid-stream disconnect classification) across all 4 harness plugins: `sofa-harness-codex`, `sofa-harness-copilot`, `sofa-harness-claude`, and `sofa-harness-agy`.

## Background

Providers do not use one uniform error vocabulary. When a model hits its output
token budget, upstreams emit messages such as `max_output_tokens exceeded`,
`Output token limit reached`, or `stop_reason: max_tokens`. Several plugins
currently map those strings to permanent `ERROR_CATEGORY_CONTEXT_LIMIT` (400),
`ERROR_CATEGORY_UNSUPPORTED_CAPABILITY`, or blind-retry `ERROR_CATEGORY_TRANSIENT`
categories. The host treats `CONTEXT_LIMIT` and `UNSUPPORTED_CAPABILITY` as
permanent failures, and `TRANSIENT` as automatically retryable, so output
truncation can either kill a run permanently or loop without surfacing the real
cause.

Separately, a transient mid-stream transport failure such as
`stream disconnected before completion: Upstream request failed` must be
classified as retryable `ERROR_CATEGORY_TRANSIENT` (HTTP 503). A permanent 4xx
client/auth/config error or an output-truncation message must never be
misclassified as transient.

## Scope & Parallel Sibling Isolation

Only these paths may be modified:

- `plugins/sofa-harness-codex/**`
- `plugins/sofa-harness-copilot/internal/server/errors.go` and
  `plugins/sofa-harness-copilot/internal/server/*_test.go` (sibling owns
  `server.go` and `internal/thinkingproxy/**`)
- `plugins/sofa-harness-claude/**`
- `plugins/sofa-harness-agy/**`
- `specs/fix-issues100-101-plugin-error-classification/**`

`nib/**`, `pkg/**`, `internal/**`, and `proto/**` are explicitly untouched.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Output truncation surfaces under INTERNAL instead of permanent categories (Priority: P1)

As a sofa operator whose model hits its output token limit, I need every
harness plugin to classify the failure as `ERROR_CATEGORY_INTERNAL` with HTTP
status `0` while preserving the provider's original message, so the host does
not treat it as a permanent context-limit failure or blindly retry it forever.

**Why this priority**: It prevents broken runs and infinite retries caused by
misclassified provider errors across all plugins.

**Independent Test**: Feed each plugin's classifier positive truncation
messages (including structured Codex `additionalDetails` / `codexErrorInfo`
fields) and verify `INTERNAL` / `0` with the original message preserved, while
config-validation messages mentioning `max_output_tokens` keep their non-
truncation classification.

**Acceptance Scenarios**:

1. **Given** a provider message containing `max_output_tokens` plus a
   truncation context (`limit`, `exceeded`, `truncated`, `reached`, ...),
   **When** classified, **Then** the result is `ERROR_CATEGORY_INTERNAL` with
   `HttpStatusCode = 0` and the original message is preserved.
2. **Given** a message containing `output token limit` or
   `output tokens limit`, **When** classified, **Then** the result is
   `ERROR_CATEGORY_INTERNAL` with status `0`.
3. **Given** a message containing `reason: max_tokens`,
   `stop_reason: length`, `finish_reason: max_tokens`,
   `finish_reason_max_tokens`, or `stop_reason_max_tokens` (including JSON
   quoting), **When** classified, **Then** the result is
   `ERROR_CATEGORY_INTERNAL` with status `0`.
4. **Given** a parameter/config validation message containing `unsupported`,
   `invalid value`, `must be`, `unknown parameter`, or `unrecognized` along
   with `max_output_tokens`, **When** classified, **Then** the message is not
   treated as output truncation.
5. **Given** an output-truncation error carrying an upstream HTTP status
   `>= 500` or `errType == "context_limit"` (Copilot) or an upstream status
   (Claude/AGY), **When** classified, **Then** the category is `INTERNAL` and
   `HttpStatusCode` is `0`.
6. **Given** a Codex `turn/completed` error where `message` is empty or lacks
   the truncation detail, **When** `additionalDetails` or `codexErrorInfo`
   carries the truncation detail, **Then** the turn result is `INTERNAL` with
   status `0`, and a subsequent turn on the same session can succeed.

### User Story 2 - Transient mid-stream disconnects are retried (Priority: P1)

As a sofa operator, I need mid-stream transport failures such as
`stream disconnected before completion: Upstream request failed` to classify as
`ERROR_CATEGORY_TRANSIENT` (HTTP 503) across all four plugins so the host's
`RetryPolicy` retries them automatically.

**Why this priority**: Transient network/provider disconnects should recover
without operator intervention.

**Independent Test**: Feed each plugin's classifier
`stream disconnected before completion: Upstream request failed` and equivalent
disconnect strings, plus permanent-4xx and output-truncation controls; verify
only genuine disconnects become `TRANSIENT` / `503`.

**Acceptance Scenarios**:

1. **Given** `stream disconnected before completion: Upstream request failed`,
   **When** classified by Codex, Copilot, Claude, or AGY, **Then** the category
   is `ERROR_CATEGORY_TRANSIENT` and the status is `503`.
2. **Given** `stream disconnected`, `upstream request failed`,
   `connection closed`, `broken pipe`, `bad gateway`, or
   `service unavailable`, **When** classified, **Then** the category is
   `ERROR_CATEGORY_TRANSIENT` and the status is `503`.
3. **Given** a disconnect message paired with a permanent 4xx client/auth/config
   error (for example `400 Bad Request`, `invalid value`, `unsupported`,
   `unauthorized`) or with output truncation, **When** classified, **Then** it
   is NOT classified as `TRANSIENT`.
4. **Given** a normal context-window error (`context length exceeded`) or
   authentication error, **When** classified, **Then** existing categories
   (`CONTEXT_LIMIT` / `AUTHENTICATION`) are preserved.
5. **Given** Claude's classifier, **When** checking context-limit handling,
   **Then** it uses `ERROR_CATEGORY_CONTEXT_LIMIT` and never a nonexistent
   `CONTEXT_LENGTH` constant.

## Functional Requirements *(mandatory)*

- **FR-001**: Every plugin MUST implement the same `isOutputTruncatedMessage`
  logic (Go: `isOutputTruncatedMessage`, Python:
  `is_output_truncated_message`) operating on lowercased text.
- **FR-002**: The helper MUST reject messages containing `unsupported`,
  `invalid value`, `must be`, `unknown parameter`, or `unrecognized`.
- **FR-003**: The helper MUST accept `max_output_tokens` (and equivalent
  `max output tokens` spelling) paired with truncation context (`truncat`,
  `limit`, `exceed`, `reached`, `hit`, `cut off`, `overflow`, `too long`,
  `stopped`, `incomplete`, `finish_reason`, `stop_reason`), `output token limit`,
  `output tokens limit`, `reason`/`stop_reason`/`finish_reason` followed by
  `max_tokens` or `length` (optionally quoted/spaced), `finish_reason_max_tokens`,
  and `stop_reason_max_tokens`.
- **FR-004**: Output truncation MUST classify as
  `ERROR_CATEGORY_INTERNAL` with `HttpStatusCode`/`http_status_code` `0` in all
  four plugins, preserving the original error message.
- **FR-005**: Codex `errorDetail` MUST preserve an explicitly requested `0`
  status; `classifyMessage`'s generic INTERNAL fallback still defaults to `500`
  when no provider code is present.
- **FR-006**: Codex `classifyMessage` MUST check output truncation before
  `CONTEXT_LIMIT` and `TRANSIENT`, and MUST inspect `additionalDetails` and
  `codexErrorInfo` in `finishTurn` when `message` is empty or lacks the detail.
- **FR-007**: Copilot `classifyError` and `classifySessionErrorData` MUST
  return `INTERNAL` / `0` for output truncation even when upstream status is
  `>= 500` or `errType == "context_limit"`.
- **FR-008**: Claude and AGY `classify_exception` MUST return `INTERNAL` / `0`
  for output truncation before `CONTEXT_LIMIT` and transient checks.
- **FR-009**: `stream disconnected`, `upstream request failed`,
  `connection closed`, `broken pipe`, `bad gateway`, and `service unavailable`
  MUST classify as `ERROR_CATEGORY_TRANSIENT` with status `503` (when no
  explicit upstream status is preserved) unless the message also carries a
  permanent 4xx client/auth/config error or output truncation.
- **FR-010**: Existing orphaned-tool-output, auth, authorization, rate-limit,
  quota, context-limit, session-not-found, and generic internal classifications
  MUST remain unchanged.

## Success Criteria *(mandatory)*

- **SC-001**: All four plugins have table-driven tests covering Issue #100
  positives, Issue #100 config-400 negatives, Issue #101 positives, and
  Issue #101 permanent-4xx negatives; all pass.
- **SC-002**: Codex has a `fakecodex` end-to-end `RunTurn` test proving a
  `turn/completed` output-truncation failure returns `INTERNAL` / `0` and the
  next turn on the same session succeeds.
- **SC-003**: Changed Go plugin packages pass `go test -race -count=1` and
  `golangci-lint` (root config); changed Python plugin suites pass `pytest -q`.
- **SC-004**: No files outside the allowed isolation paths are modified.

## Assumptions

- The host (`nib/session`) already retries `ERROR_CATEGORY_TRANSIENT` and treats
  `CONTEXT_LIMIT`, `UNSUPPORTED_CAPABILITY`, and `AUTHENTICATION` as permanent;
  no host changes are required or allowed in this slice.
- Output-truncation errors are non-retryable in this slice; the plugin only
  classifies them as `INTERNAL` with status `0` and preserves detail for the
  operator.
