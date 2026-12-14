# Orphaned Tool Output Recovery Contract

1. The Codex plugin maps provider messages containing `No tool output found for tool call` or
   `No tool output found for function call` to `ERROR_CATEGORY_INTERNAL` with HTTP status `400`,
   preserving the original message.
2. The Codex plugin keeps existing permanent error classifications (authentication, authorization,
   quota, context-limit, session-not-found) and never converts them into recoverable corruption.
3. `nib/session` recognizes the orphaned-tool-call message only with an acceptable corruption status
   (`400`, or `0` with internal/unspecified category) and performs the existing bounded reset flow.
4. A reset closes the poisoned session, opens a fresh session without `SessionID` or
   `ResumeSessionID`, preserves workspace configuration and the base system prompt, appends the
   latest checkpoint diary summary, pending mid-turn interjections, and the corrupted-session
   handoff note, and retries the same pending prompt.
5. Automatic resets are capped at two per epoch; the original harness error surfaces when exhausted.
6. While another non-host tool call is reserved, `PreToolUse` never returns drained interjection text
   as hook `AdditionalContext`; events are still emitted and the text is deferred to a safe boundary.
7. After `turn/interrupt` on stream cancellation, the Codex plugin waits up to two seconds for the
   matching `turn/completed` and ignores stale completions from other turn IDs.
