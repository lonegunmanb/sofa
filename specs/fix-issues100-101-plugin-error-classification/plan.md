# Implementation Plan: Plugin Error Classification for Output Truncation and Mid-Stream Disconnects

**Feature Directory**: `specs/fix-issues100-101-plugin-error-classification/`

## Constitution Check

- Spec-First Delivery: specification, parity table, and tasks are authored before production edits.
- Strict TDD: failing table-driven and fakecodex tests are added before production fixes.
- Surgical Sizing: changes are confined to per-plugin classification helpers and the Codex `finishTurn` adapter inside the assigned isolation boundaries.
- Parity: all four plugins implement identical recognition semantics for Issues #100/#101.

## Old-Path Parity Table

| Seam | Current behavior | Callers / impact | New behavior |
| --- | --- | --- | --- |
| `plugins/sofa-harness-codex/internal/server/errors.go:errorDetail` | `status == 0` is replaced by `defaultStatusForCategory(cat)` (INTERNAL -> 500) | Used by `invalidArgument`, `authFailure`, and all `classifyMessage` / server error construction | Explicit `0` is preserved; category-defaulted statuses are requested through a separate defaulting helper or explicit statuses, so existing callers keep their current non-zero statuses |
| `plugins/sofa-harness-codex/internal/server/errors.go:classifyMessage` | `max_tokens` and 5xx strings map to `CONTEXT_LIMIT`/`TRANSIENT`; no output-truncation branch; no `stream disconnected`/`upstream request failed` needles | All Codex provider/RPC error classification (`classifyCodexError`, `finishTurn`, turn start/resume) | Output truncation checked first -> `INTERNAL`/0; transient needles added before default INTERNAL; permanent auth/4xx checks remain ahead of transient |
| `plugins/sofa-harness-codex/internal/server/server.go:finishTurn` | Only inspects non-empty `Turn.Error.Message`; ignores `AdditionalDetail` and `CodexErrorInfo` | `runTurn` completion path for every turn result | Builds classification input from `Message`, `AdditionalDetail`, and `CodexErrorInfo` when message is empty or lacks truncation detail; preserves original text in returned `ErrorDetail` |
| `plugins/sofa-harness-codex/internal/server/server.go:turnErrorDetail` | Auxiliary `AdditionalDetail`/`CodexErrorInfo` are camelCase-normalized before export and bypass `session.scrubber`; auxiliary truncation overrides permanent primary classification and trims primary text | `finishTurn` (the only `runTurn` completion error path) | Detection uses trimmed/camelCase-normalized copies; visible aux text stays raw, is scrubbed by the session scrubber before bounding, and auxiliary truncation only refines a generic INTERNAL primary so permanent auth/validation/context classifications and original whitespace are preserved |
| `plugins/sofa-harness-copilot/internal/server/errors.go:classifyError` | `modelCallError` with `context_limit` or status `>=500` maps before message inspection; no output-truncation guard | All Copilot session/turn/RPC error classification | Guard output truncation first -> `INTERNAL`/0 regardless of upstream status/type |
| `plugins/sofa-harness-copilot/internal/server/errors.go:classifySessionErrorData` | `categoryFromSessionErrorType` maps `context_limit`/status before message inspection | SDK session error events and turn failures | Same output-truncation guard -> `INTERNAL`/0 |
| `plugins/sofa-harness-copilot/internal/server/errors.go:isTransientMessage` & `defaultStatusForCategory` | Lacks `stream disconnected`/`upstream request failed`/`connection closed`; TRANSIENT defaults to status `0` | `categoryFromStatusAndMessage` and `classifyError` default status | Adds mid-stream disconnect needles; TRANSIENT defaults to `503` |
| `plugins/sofa-harness-copilot/internal/server/errors.go:classifyError` & `classifySessionErrorData` | Unconditional config-text guard precedes structured auth/typed categories; bare text heuristics let disconnect override explicit 400/422 | All Copilot RPC/turn/session error classification | Output truncation first; authoritative structured status/typed `ErrorType`/session-not-found and permanent text signals precede config fallback; explicit textual 4xx status and config signals guard the transient heuristic; TRANSIENT keeps default 503 |
| `plugins/sofa-harness-claude/src/sofa_harness_claude/backend.py:classify_exception` | Context-limit text checked before transient; lacks upstream disconnect needles | All Claude exceptions entering `RunTurn`/session RPC error paths | Output-truncation guard first -> `INTERNAL`/0; transient needles expanded; default 503 preserved |
| `plugins/sofa-harness-agy/src/sofa_harness_agy/backend.py:classify_exception` | `token limit` maps to `CONTEXT_LIMIT`; transient branch returns raw `status_code` (could be 0); lacks upstream disconnect needles | All Agy exceptions entering `RunTurn`/session RPC error paths | Output-truncation guard first -> `INTERNAL`/0; transient needles expanded and defaulted to 503 when status is 0 |
| `plugins/sofa-harness-claude/src/sofa_harness_claude/backend.py:classify_exception` & `plugins/sofa-harness-agy/src/sofa_harness_agy/backend.py:classify_exception` | Config-text guard precedes typed exceptions and structured 401; explicit textual 400/422 does not guard disconnect; transient branch can override permanent status text | All Claude/Agy exception classification | Typed exceptions (`UnsupportedCapabilityError`/`AuthenticationError`/`SessionNotFoundError`/`KeyError`) and authoritative auth/rate/status signals precede config fallback; explicit textual 4xx status blocks transient; config returns 400 |
| All four `isOutputTruncatedMessage` / `is_output_truncated_message` helpers | Reason matching strips all whitespace (breaking prose word boundaries), accepts prefix values (`length`/`max_tokens` prefixes), and matches `max_output_tokens` from unrelated rate-limit clauses or request assignments | Every plugin provider error classifier and Codex `finishTurn` | Field boundaries preserved; exact `length`/`max_tokens` values in plain or JSON form; `max_output_tokens` requires clause-local output-truncation context and rejects `=` assignments and rate-limit context |

## Technical Approach

1. Add one deterministic `isOutputTruncatedMessage(lower)` / `is_output_truncated_message(lower)` helper per plugin with identical exclusion and positive matching rules.
2. Codex:
   - Add `errorDetailKeepStatus` (or equivalent) that does not coerce explicit `0`; keep `errorDetail` defaulting only where callers rely on default status. Use explicit `0` for truncation.
   - Add truncation early branch and transient mid-stream needles in `classifyMessage`.
   - In `finishTurn`, gather `Message`, `AdditionalDetail`, and decoded/normalized `CodexErrorInfo`; classify the combined text while preserving the original diagnostic.
3. Copilot: add early truncation guards in `classifyError` and `classifySessionErrorData`; extend `isTransientMessage`; make `TRANSIENT` default status `503`.
4. Claude/Agy: add early truncation guards and aligned disconnect needles in `classify_exception`; ensure transient default status is `503` and no `CONTEXT_LENGTH` symbol exists in Claude.
5. Tests:
   - Codex: table-driven `classifyMessage` tests in `internal/server/errors_test.go`; `finishTurn`/fakecodex `RunTurn` regression.
   - Copilot: new `*_test.go` file covering `classifyError`, `classifySessionErrorData`, and mid-stream disconnects.
   - Claude/Agy: new pytest files covering positive truncation, negative config-400 controls, and mid-stream disconnect -> `TRANSIENT`/503.

## Risks & Mitigations

- Over-broad truncation matching could swallow config 400 errors: exclusions are checked first and covered by negative table controls.
- Codex `errorDetail` defaulting change could alter existing status codes: audit every caller and preserve existing explicit statuses; add a regression test proving explicit `0` survives while defaulted callers still get their expected status.
- `CodexErrorInfo` wire shape may be a JSON string, object, or camelCase enum: decode strings/objects and normalize field text before classification, falling back to raw JSON when needed.
