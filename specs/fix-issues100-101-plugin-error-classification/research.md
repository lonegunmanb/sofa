# Research: Plugin Error Classification for #100 and #101

## Scope Discovery

Each harness plugin owns an independent error classifier with no shared Go
module between the four plugins:

- Codex: `plugins/sofa-harness-codex/internal/server/errors.go`
  (`classifyCodexError`, `classifyMessage`, `errorDetail`) and
  `internal/server/server.go` (`finishTurn`).
- Copilot: `plugins/sofa-harness-copilot/internal/server/errors.go`
  (`classifyError`, `classifySessionErrorData`,
  `categoryFromSessionErrorType`, `categoryFromStatusAndMessage`,
  `isTransientMessage`, `defaultStatusForCategory`).
- Claude: `plugins/sofa-harness-claude/src/sofa_harness_claude/backend.py`
  (`classify_exception`, called by `servicer.py:193`).
- AGY: `plugins/sofa-harness-agy/src/sofa_harness_agy/backend.py`
  (`classify_exception`, called by `servicer.py`).

`gopls references` within the nested Go plugin modules could not resolve the
plugin-local `internal/server` packages from the shared `/workspace` daemon, so
`rg` call-site inventories in `plan.md` are the authoritative blast-radius
record.

## Findings — Issue #100 (Output Truncation)

- `max_output_tokens` / output-token-budget messages were not recognized as a
   distinct class. Several existing checks could claim them:
  - Codex/Copilot/AGY context-limit checks match `token limit`, `max_tokens`,
    or `context window` substrings.
  - Copilot `classifySessionErrorData` maps `errType == "context_limit"`
    directly to `ERROR_CATEGORY_CONTEXT_LIMIT`.
  - AGY and Claude check `UnsupportedCapabilityError` / `"unsupported"` before
    transient handling.
  - Upstream HTTP status `>= 500` or generic timeout text can route to
    `ERROR_CATEGORY_TRANSIENT`.
- Codex `errorDetail` previously replaced `status == 0` with
  `defaultStatusForCategory(category)`, making it impossible to emit
  `INTERNAL` with `HttpStatusCode = 0`. All existing callers pass explicit
  positive statuses, so preserving explicit `0` is backward compatible once
  `classifyMessage` restores the `500` fallback for generic internal errors.
- Codex `finishTurn` previously classified only
  `completed.Turn.Error.Message`. Structured Codex errors can carry the
  truncation detail in `additionalDetails` or `codexErrorInfo` (snake_case or
  camelCase) while `message` is empty or generic.

## Findings — Issue #101 (Mid-Stream Disconnect)

- The canonical failure `"stream disconnected before completion: Upstream request failed"`
  was not consistently mapped to transient:
  - Codex lacked `stream disconnected`, `upstream request failed`,
    `connection closed`, `broken pipe`, `bad gateway`, and explicit
    `service unavailable`.
  - Copilot lacked `stream disconnected`, `upstream request failed`, and
    `connection closed`; `defaultStatusForCategory(TRANSIENT)` returned `0`
    instead of `503`.
  - Claude lacked the mid-stream disconnect needles entirely.
  - AGY lacked `stream disconnected`, `upstream request failed`,
    `connection closed`, and `broken pipe`.
- Permanent 4xx/auth/config messages and output truncation must win over
  transient classification; ordering and explicit guards enforce this in both
  Go and Python classifiers.

## Design Decisions

- Use identical output-truncation predicate semantics in all four plugins:
  reject config-validation markers first (`unsupported`, `invalid value`,
  `must be`, `unknown parameter`, `unrecognized`, plus snake_case variants),
  then match `max_output_tokens`/`max output tokens`/`maxoutputtokens` with
  truncation context, `output token(s) limit`, `finish_reason_max_tokens`,
  `stop_reason_max_tokens`, or whitespace/quote-insensitive
  `reason:max_tokens` / `reason:length`.
- Check output truncation before any permanent or transient mapping and always
  return `ERROR_CATEGORY_INTERNAL` with status `0`, preserving the original
  message (UTF-8 sanitized; Codex bounded at 2000 chars).
- Classify the mid-stream disconnect vocabulary as
  `ERROR_CATEGORY_TRANSIENT` (`503` when no upstream status is present), while
  keeping auth, authorization, rate limit, session-not-found, permanent 4xx
  text, config validation, and output truncation ahead of it.
- Keep the Copilot sibling boundary intact: only
  `internal/server/errors.go` and new
  `internal/server/errors_issue100_101_test.go` are modified.

## Verification Results

- `cd plugins/sofa-harness-codex && go test -race -count=1 ./internal/server` — pass.
- `cd plugins/sofa-harness-copilot && go test -race -count=1 ./internal/server` — pass.
- `pytest -q plugins/sofa-harness-claude/tests` — 199 passed.
- `pytest -q plugins/sofa-harness-agy/tests` — 96 passed.
