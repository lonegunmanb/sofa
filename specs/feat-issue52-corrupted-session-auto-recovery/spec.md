# Fix Issue #52 — Bounded fresh-session recovery for corrupted conversation history

## Problem

A resumed AgentHarness session can retain conversation history that the model provider rejects
with HTTP 400, for example missing/invalid thinking blocks or broken `tool_use` / `tool_result`
pairing. These failures are not transport retries: every later turn on the poisoned session fails
the same way. The session engine currently propagates the 400 and the epoch fails even though the
workspace is intact and a clean session could continue from checkpoint diaries.

## Scope

- Recovery policy lives in `internal/session`; harness plugins remain thin and never create a new
  session on their own.
- Only explicit provider-history corruption messages are recoverable. Other 400s (for example an
  invalid model or unknown parameter) fail immediately.
- A brand-new session's first turn never resets: if the provider rejects it, fail immediately.
- Each epoch invocation may perform at most two automatic fresh-session resets.

## Required Behavior

1. Recover when a `HarnessError` has HTTP status `400` (or is an uncategorized/internal error with
   no status) and its `Message` contains, case-insensitively, one of:
   - `reasoning_text`
   - `expected thinking or redacted_thinking`
   - `invalid signature in thinking block`
   - `thinking block` together with `must be passed back` or `must start with`
   - `unexpected tool_use_id found in tool_result`
   - `assistant message with 'tool_calls' must be followed by tool messages`
   - `tool_use ids were found without tool_result`
2. Recovery is allowed only on a resumed session or after at least one completed turn. The first
   turn of a brand-new, non-resumed session fails without a reset.
3. Each reset closes the poisoned session before opening a clean one, emits one
   `EventSessionWarning` named `session_warning`, clears both `SessionID` and `ResumeSessionID` on
   the fresh open config, and reports the new ID through `OnSessionOpened`.
4. The fresh session's system prompt carries the latest checkpoint diary summary (falling back to
   the phase diary summary when no new checkpoint was committed) plus a concise handoff note that
   workspace edits from earlier turns remain on disk and must be inspected before continuing.
5. After two resets, a third corruption error is returned unchanged and the phase fails cleanly;
   there is no unbounded retry loop.

## Acceptance Criteria

- Tier 1 tests in `internal/session/` prove reset-and-continue for every allowlist pattern, for a
  resumed first turn and for a later turn of a fresh session.
- Non-allowlisted 400s and an allowlisted first turn of a brand-new session fail without opening a
  replacement session.
- Exceeding the two-reset budget returns the error after exactly three total opens.
- `go run ./scripts/check-go-quality.go` passes.

## Non-Goals

- No harness-plugin behavior changes.
- No new persisted actor fields, REST/MCP/CLI surface, or UI changes.
- No blanket retry of HTTP 400 responses.
