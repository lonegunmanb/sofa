# Implementation Plan: Plugin Error Classification for #100 and #101

**Feature Directory**: `specs/fix-issues100-101-plugin-error-classification/`

## Approach

1. Add failing table-driven tests in all four plugins before production edits:
   - Codex: `internal/server/errors_test.go` (classification + `finishTurn`
     detail fields) and `internal/server/fakecodex_test.go` (same-session
     `max_output_tokens` failure followed by success).
   - Copilot: `internal/server/errors_issue100_101_test.go` exercising
     `classifyError` and `classifySessionErrorData` only (no sibling-owned
     `server.go` / `thinkingproxy` edits).
   - Claude: `tests/test_issue100_101_error_classification.py`.
   - AGY: `tests/test_issue100_101_error_classification.py`.
2. Implement the shared classification helpers and precedence:
   - Codex `errors.go`: add `isOutputTruncatedMessage` and
     `isPermanentClientErrorMessage`; return `INTERNAL`/`0` for truncation before
     context/transient; add transient disconnect classification; make
     `errorDetail` preserve explicit `0`.
   - Codex `server.go` `finishTurn`: combine `Message`, `AdditionalDetail`, and
     `CodexErrorInfo` so truncation detail in structured fields is classified.
   - Copilot `errors.go`: add `isOutputTruncatedMessage`; early-return
     `INTERNAL`/`0` in `classifyError` and `classifySessionErrorData`; add
     disconnect needles; default transient status to `503`; add permanent-client
     guard before transient message mapping.
   - Claude and AGY `backend.py`: add `is_output_truncated_message`; early-return
     `INTERNAL`/`0`; add mid-stream disconnect needles (AGY uses `or 503`);
     guard transient classification against permanent-client messages.
3. Run targeted fast tests during the edit loop, then final changed-package
   `go test -race -count=1`, `golangci-lint`, and `pytest -q`.
4. Perform the pre-submit self-diff audit and write
   `/.sofa/artifacts/summary.md` with mandatory `## Production Wiring` and
   `## Rerun & Compat Tests`.

## Old-Path Parity Table

Before editing, `rg` (and `gopls references` where the nested plugin module is
visible to the daemon) inventoried every modified seam. `gopls references`
inside the nested plugin modules returned `package not found: internal/server/errors`
because the shared daemon is rooted at `/workspace`; therefore the exact
`rg` caller inventory below is the authoritative parity record.

| Modified seam | Existing callers / blast radius | Parity contract |
| --- | --- | --- |
| `plugins/sofa-harness-codex/internal/server/errors.go:errorDetail` | `errors.go` (8 sites), `auth.go` (6 sites), `server.go` (20 sites), `errors_test.go:32`. | All existing callers pass explicit positive statuses; those stay byte-identical. Only explicit `0` changes from implicit `500` to preserved `0`; `classifyMessage`'s generic INTERNAL fallback explicitly defaults zero-code errors to `500`. |
| `plugins/sofa-harness-codex/internal/server/errors.go:classifyMessage` | `classifyCodexError` (`errors.go:67,69`), `finishTurn` (`server.go:1454`), `issue82_orphaned_tool_output_test.go:129,167`, new tests. | Preserve orphan-400 precedence and all existing auth/authz/rate/quota/context/session/transient categories. Add output-truncation `INTERNAL`/`0` before context/transient and transient disconnect `503` guarded by permanent-4xx/config and truncation checks. |
| `plugins/sofa-harness-codex/internal/server/server.go:finishTurn` | Single production caller `runTurn` (`server.go:908`) plus tests. | Preserve turn ID, `FinalContent`, `AssistantMessageId`, empty-message failed fallback; only broaden the classification input to include `AdditionalDetail` and `CodexErrorInfo`. |
| `plugins/sofa-harness-copilot/internal/server/errors.go:classifyError` | `server.go` (13 call sites) and tests (`utf8_test.go`, `server_test.go:1125,1235,1616`, new tests). | Signature and all existing category/status mappings unchanged. Add early output-truncation `INTERNAL`/`0` guard even with upstream `>=500` or `context_limit`; transient default `503` and new disconnect needles. |
| `plugins/sofa-harness-copilot/internal/server/errors.go:classifySessionErrorData` | Single production caller `server.go:1015` plus tests. | Same early truncation guard and transient mapping as `classifyError`. |
| `plugins/sofa-harness-copilot/internal/server/errors.go:categoryFromSessionErrorType`, `categoryFromStatusAndMessage`, `isTransientMessage`, `defaultStatusForCategory` | Internal to `errors.go`; reached only through the two classifiers above. | Keep existing mappings; add `TRANSIENT -> 503`, disconnect needles, with permanent-client guard before transient. |
| `plugins/sofa-harness-claude/src/sofa_harness_claude/backend.py:classify_exception` | `servicer.py:193`, `tests/test_issue98_utf8_hardening.py`, new tests. | Preserve aborted/auth/session/rate/authz/context/transient/internal ordering; output truncation returns `INTERNAL`/`0`; context uses `ERROR_CATEGORY_CONTEXT_LIMIT`; mid-stream disconnects return `TRANSIENT`/`503`. |
| `plugins/sofa-harness-agy/src/sofa_harness_agy/backend.py:classify_exception` | `servicer.py` (6 call sites), `tests/test_issue98_utf8_hardening.py`, `tests/test_servicer.py:407-426`, new tests. | Preserve existing categories; output truncation returns `INTERNAL`/`0`; mid-stream disconnects return `TRANSIENT`/`503` even when upstream status is absent. |

## Parallel Sibling Isolation Check

- `plugins/sofa-harness-copilot/internal/server/server.go` — untouched.
- `plugins/sofa-harness-copilot/internal/thinkingproxy/**` — untouched.
- `nib/**`, `pkg/**`, `internal/**`, `proto/**` — untouched.

## Constitution Check

- **I. Spec-First Delivery**: this spec, plan, and tasks list precede production edits. PASS.
- **II. Strict TDD**: failing tests are written and executed before production code. PASS.
- **III. Pure Core & Real-Dependency Boundaries**: classification helpers remain pure functions inside each plugin; Codex end-to-end test uses the existing real-subprocess `fakecodex`. PASS.
- **IV. Runtime Enforcement Over Prompt Trust**: deterministic classifier precedence, not prompt guidance. PASS.
- **V. Parity & Traceability**: identical helper semantics across all four plugins, with per-plugin table tests. PASS.
- **VI. Research-First & Surgical Sizing**: existing seams and sibling isolation verified before editing; changes confined to error classification and Codex `finishTurn`. PASS.

## Complexity Tracking

No constitutional exception is required.

## Old-Path Parity Table — QC Round 1 Rework

Re-inventoried with `rg` (nested plugin `gopls references` again reports
`package not found` from the root workspace) before the QC rework edits. The
contracts below preserve every existing caller while correcting the five
blocker classes.

| Modified seam | Existing callers / blast radius | Parity contract |
| --- | --- | --- |
| `plugins/sofa-harness-codex/internal/server/errors.go:classifyMessage` | `classifyCodexError` (`errors.go:63`), `classifyTurnError` (`errors.go:298`), tests (`issue82_*`, `issue100_101_*`). | Preserve orphaned-tool `INTERNAL`/400, truncation `INTERNAL`/0, auth/authz/rate/quota/context/session mappings. Explicit permanent HTTP codes (400/422) must suppress transient disconnect classification while retaining the supplied code; labeled 4xx text (`HTTP 409`) must suppress transient without reclassifying genuine `429`/`5xx` disconnects. |
| `plugins/sofa-harness-codex/internal/server/errors.go:isConfigValidationMessage`, `isPermanentClientErrorMessage`, `isOutputTruncatedMessage` | Internal classifier helpers and all Issue #100/#101 tests. | Generic diagnostic words (`unrecognized chunk type`) are not config validation; parameter/field contexts such as `unrecognized parameter max_output_tokens` remain config validation. Reason helpers match complete `max_tokens`/`length` values only, never prefixes such as `length_limit`. |
| `plugins/sofa-harness-codex/internal/server/errors.go:classifyTurnError`, `structuredTruncationEvidence`, `isTruncationDetail`, `structuredTruncationMarker` | Single production caller `finishTurn` (`server.go:1453`) and `issue100_101_error_classification_test.go`. | A nonempty primary `Message` is classified and returned alone unless `AdditionalDetail` or a top-level `CodexErrorInfo` tag is a recognized truncation signal. Nested/echoed request fields and request IDs never enter classification or returned message; recognized truncation evidence alone may be appended. |
| `plugins/sofa-harness-copilot/internal/server/errors.go:classifyError`, `classifySessionErrorData`, `categoryFromStatusAndMessage` | `server.go` (13 `classifyError` callers, `classifySessionErrorData` at `server.go:1015`), `utf8_test.go`, `server_test.go`, `errors_issue100_101_test.go`. | Preserve all existing category/status mappings. Permanent typed 4xx (400/422) and labeled 4xx text suppress transient mapping; config validation is checked before typed 5xx transient mapping; contextual config validation keeps `unrecognized chunk type` transient. |
| `plugins/sofa-harness-claude/src/sofa_harness_claude/backend.py:classify_exception` and helpers | `servicer.py` turn/open error paths and `test_issue100_101_error_classification.py`. | Preserve existing exception categories and statuses. Add labeled `403` authz recognition, permanent typed/labeled 4xx transient guards, contextual config validation, and exact truncation reason values. |
| `plugins/sofa-harness-agy/src/sofa_harness_agy/backend.py:classify_exception` and helpers | `servicer.py` turn/open error paths and `test_issue100_101_error_classification.py`. | Preserve existing exception categories and statuses. Add permanent typed/labeled 4xx transient guards, contextual config validation, and exact truncation reason values. |
