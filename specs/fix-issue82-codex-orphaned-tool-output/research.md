# Research: Recover Orphaned Codex Tool Calls After Mid-Turn Interjection

## Root cause

Codex records a model-emitted function call into conversation history before executing the tool, and runs `PreToolUse` hooks whose `additionalContext` is recorded as a developer/contextual message immediately. In sofa, `GateController.PreToolUse` drains the live interjection queue and returns `[Human Interjection]`/`[Board Interjection]` as hook `AdditionalContext`. When a live interjection is drained while another non-host tool call is already in flight, that context message can be interleaved into the provider history around an unresolved function call. If the turn is interrupted or the tool output is not paired, the OpenAI Responses API rejects the next request with `No tool output found for tool call ...`.

## Decision: defer hook `AdditionalContext` while another non-host tool is in flight

`GateController` already tracks every allowed non-host reservation in `inFlightNonHost`/`anonByTool`. During `PreToolUse`, if another non-host call is still reserved (excluding the current call id), the controller records and emits the interjection as usual but returns no `AdditionalContext` from that hook and stores the items as deferred. Deferred items are merged into the next turn prompt (safe user boundary) or into the fresh session's recovery context.

**Rationale**: The normal single-tool path keeps byte-exact legacy behavior and existing tests, while the unsafe parallel/inner-hook window no longer mutates provider history mid-call.

**Alternatives considered**: Dropping the interjection entirely would lose operator guidance. Injecting it into the tool result of a different tool would misattribute provenance and is impossible for non-host tools.

## Decision: classify orphaned tool output as recoverable HTTP 400 `INTERNAL`

`nib/session.isCorruptedSessionHistoryError` only accepts `*runtime.HarnessError` with HTTP 400 (or uncategorized internal/unspecified). The Codex plugin classified `No tool output found for tool call` as a generic `INTERNAL` 500 because it had no matching branch. Classifying it as `ERROR_CATEGORY_INTERNAL` with HTTP 400 before the broad numeric transient/auth checks makes the host's existing allowlist recovery applicable while preserving permanent auth/quota/context/config classifications.

**Rationale**: The message is a provider-side invalid-request error about malformed conversation history, not a service outage or credential failure.

**Alternatives considered**: Broadening recovery to any HTTP 400 would reset sessions on deterministic model/config errors. Keeping 500 would prevent `isCorruptedSessionHistoryError` from recognizing it.

## Decision: host-owned bounded fresh-session recovery

`nib/session` already closes the poisoned session via `CloseSession`, opens a fresh session with cleared `SessionID`/`ResumeSessionID`, injects the latest checkpoint diary summary plus a corrupted-session handoff note, notifies `OnSessionOpened`, and retries the same pending prompt with `maxAutomaticSessionResetsPerEpoch = 2`. Extending it to allow the specific orphaned-tool-call error (even on turn zero) and to include pending turn interjections preserves workspace, checkpoint context, and pending messages without inventing a second thread lifecycle inside the Codex plugin.

**Rationale**: The host knows the checkpoint diary, interjection queue, and recovery budget; rotating a thread silently inside the plugin would lose that context and complicate session IDs and reconnect records.

**Alternatives considered**: Plugin-internal thread rotation was rejected because the host holds the session ID, resume records, and checkpoint context.

## Decision: settle interrupted Codex turns

When the Codex plugin sends `turn/interrupt` on stream cancellation, it now waits briefly for the matching `turn/completed` before returning, and `turn/completed` notifications whose turn ID does not match the active Codex turn are ignored. This prevents a late completion from settling a newer turn and reduces the chance that the next turn starts while the previous turn's tool call is still unwinding.

**Rationale**: `turn/start` is per-thread; an unterminated interrupted turn can race with the next turn and contribute to orphaned function calls.

**Alternatives considered**: Waiting unboundedly was rejected; a short 2-second settle timeout keeps cancellation responsive.
