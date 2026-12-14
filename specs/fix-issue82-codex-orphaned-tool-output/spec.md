# Feature Specification: Recover Orphaned Codex Tool Calls After Mid-Turn Interjection

**Feature Branch**: `fix-issue82-codex-orphaned-tool-output`

**Created**: 2026-12-14

**Status**: Draft

**Input**: User description: "Fix GitHub Issue #82 (`bug(codex/session): mid-tool interjection leaves orphaned tool call (No tool output found) and crashes node`)."

## Background

During `run-244427a0-c72c-48b0-a245-dfe742a1df3f` a live `human_interjection` arrived while a Codex tool call (`call_00_sMYpX45p2RgeiLpuxv4t1049`) was in flight. The tool completed 60ms later, but the very next turn on the same Codex thread failed with:

`{"error":{"message":"No tool output found for tool call call_00_sMYpX45p2RgeiLpuxv4t1049.","type":"invalid_request_error","code":"invalid_request_error"}}`

The Codex plugin classified the error as `ERROR_CATEGORY_INTERNAL` (HTTP 500) and `nib/session` did not treat it as repairable corrupted history, so the worker node and run transitioned to `FAILED`.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Mid-tool interjections never poison in-flight Codex history (Priority: P1)

As an operator sending a live interjection while a non-host Codex tool call is in flight, I need the interjection to be recorded and delivered without interleaving an unsafe hook context message into the provider history, so the active tool call is not orphaned.

**Why this priority**: Prevention removes the trigger for the Responses API rejection in the first place.

**Independent Test**: Reserve one allowed non-host tool call, drain a live interjection from a second pre-tool hook while the first call is still in flight, and verify the hook returns no `AdditionalContext`, the interjection event is still emitted exactly once, and the text is preserved for safe delivery at the next turn boundary or recovery prompt.

**Acceptance Scenarios**:

1. **Given** a non-host tool call already reserved in the current turn, **When** another pre-tool hook drains one or more human interjections, **Then** the hook still allows/denies normally but returns no interjection `AdditionalContext` that would be interleaved into in-flight provider history.
2. **Given** a deferred interjection from the completed turn, **When** the next turn prompt is built, **Then** the interjection text is merged into that prompt exactly once and still follows the existing human/MCP fencing rules.
3. **Given** no other non-host tool call is in flight, **When** a pre-tool hook drains an interjection, **Then** the existing byte-exact `AdditionalContext` behavior is preserved.
4. **Given** a host-managed tool wrapper drains an interjection, **When** the host tool completes, **Then** the interjection remains part of the tool result text and is also recoverable if the turn later fails.

---

### User Story 2 - Orphaned tool-output errors recover through a fresh session (Priority: P1)

As a worker running a Codex session, I need the `No tool output found for tool call` rejection to be recognized as repairable corrupted thread history, so sofa closes the poisoned session, opens a fresh one with the preserved workspace, checkpoint diary, pending prompt, and pending interjections, and retries within a bounded limit.

**Why this priority**: Automatic recovery prevents a single interrupted tool call from crashing the worker node and failing the run.

**Independent Test**: Reproduce an interrupted in-flight Codex tool call followed by a `No tool output found for tool call ...` provider error, and verify the poisoned session is closed, a fresh session is opened with cleared session/resume IDs and preserved context, the same pending prompt is retried, and the phase succeeds.

**Acceptance Scenarios**:

1. **Given** a provider error whose message contains `No tool output found for tool call ...`, **When** the Codex plugin classifies it, **Then** the result is `ERROR_CATEGORY_INTERNAL` with HTTP status `400` and the original message preserved.
2. **Given** a resumed session or a session that already completed a turn, **When** the next turn returns the orphaned-tool-call error, **Then** `nib/session` closes the poisoned session, emits an `EventSessionWarning` `(n/2)`, opens a fresh session with `SessionID` and `ResumeSessionID` cleared, and retries the pending prompt.
3. **Given** a brand-new session whose first turn returns a specific orphaned-tool-call error, **When** recovery runs, **Then** it may open a fresh session because the error specifically proves malformed provider history, while non-orphaned turn-zero corruption still does not reset.
4. **Given** mid-turn interjections were drained during the failed turn, **When** the fresh session opens, **Then** its system prompt preserves the base system prompt, latest checkpoint diary summary, handoff note, and the pending interjection text.
5. **Given** the replacement session succeeds, **When** `OnSessionOpened` is observed, **Then** the new session ID is reported and workspace/cwd configuration is unchanged.

---

### User Story 3 - Permanent failures stay permanent and recovery is bounded (Priority: P1)

As an operator, I need authentication, authorization, quota, context-limit, and configuration failures to remain permanent and I need persistent history corruption to stop cleanly after the retry bound, so recovery never hides real failures or loops forever.

**Why this priority**: Unbounded or over-broad recovery would mask credential outages and burn turns indefinitely.

**Independent Test**: Return auth/config errors and verify zero resets; return the orphaned-tool-call error on every attempt and verify exactly two resets (three session opens), two warnings, clean closure of every session, and the original harness error surfaced after the bound.

**Acceptance Scenarios**:

1. **Given** a 401/authentication failure or non-allowlisted configuration error, **When** it occurs in a Codex turn, **Then** it is classified with its permanent category/status and `nib/session` performs no fresh-session reset.
2. **Given** repeated `No tool output found for tool call` errors across fresh sessions, **When** the third attempt also fails, **Then** recovery stops, returns the original `*runtime.HarnessError`, and does not open a fourth session.
3. **Given** an orphaned-tool-call message whose tool-call ID contains digit sequences such as `401` or `500`, **When** the Codex plugin classifies it, **Then** it is still classified as recoverable corrupted history, not auth, rate-limit, or transient.
4. **Given** a turn is interrupted with an in-flight tool call, **When** the plugin receives `turn/interrupt` and a late `turn/completed` for the interrupted turn, **Then** the interrupted turn is settled before the next turn is processed and stale completions cannot terminate a newer turn.

---

### Edge Cases

- A tool call completes normally 60ms after an interjection arrives; the interjection must still be delivered without corrupting history.
- Multiple interjections (human and MCP-authored) may be drained in one batch while a tool is in flight; each must preserve provenance, fencing, ordering, and `WaitForConfirmation` metadata.
- A tool call is denied while an interjection is deferred; the denial still applies and the deferred interjection remains pending for the next safe boundary.
- Recovery opens a fresh session, which immediately fails with another orphaned-tool-call error; the pending interjections from the first failed turn must still appear in the next fresh session.
- The provider error may arrive wrapped in a JSON error envelope or as a plain message, in any letter case.
- An RPC error carrying `No tool output found for tool call` with a non-HTTP JSON-RPC code must still be reported as HTTP 400 recoverable corruption.
- A `turn/completed` notification with no turn ID remains accepted for compatibility; one with a different turn ID must not complete the active turn.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: Codex error classification MUST recognize `No tool output found for tool call` (and the equivalent `function call` wording) as a recoverable corrupted-history error reported with `ERROR_CATEGORY_INTERNAL` and HTTP status `400`, preserving the original message.
- **FR-002**: Error classification MUST preserve existing permanent classifications for authentication, authorization, quota, context-limit, session-not-found, and configuration failures.
- **FR-003**: `nib/session` MUST treat the orphaned-tool-call message (with HTTP 400 or uncategorized internal/unspecified status) as recoverable corrupted session history.
- **FR-004**: `nib/session` automatic recovery MUST close the poisoned session, open a fresh session with cleared `SessionID`/`ResumeSessionID`, preserve workspace fields and base system prompt, append the latest checkpoint diary summary plus the corrupted-session handoff note, and retry the pending prompt.
- **FR-005**: Automatic recovery MUST preserve interjections drained during a failed turn (and any deferred interjections) in the fresh session context, without duplicating them on normal successful turns.
- **FR-006**: Automatic recovery MUST remain bounded to at most two resets per epoch and MUST surface the original error when the bound is exhausted.
- **FR-007**: While another non-host tool call is in flight, a pre-tool hook MUST NOT inject drained interjection text as hook `AdditionalContext`; it MUST still emit the interjection event and record gate state, and MUST defer delivery to the next safe turn boundary or recovery prompt.
- **FR-008**: When no other non-host tool call is in flight, pre-tool hook `AdditionalContext` formatting MUST remain byte-compatible with existing human and MCP-fenced output.
- **FR-009**: The Codex plugin MUST settle an interrupted turn when `turn/interrupt` is sent on stream cancellation and MUST ignore a stale `turn/completed` whose turn ID does not match the active Codex turn.
- **FR-010**: Host-tool wrappers MUST keep interjection text in their tool result and retain it for recovery if the turn later fails.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: 100% of tested orphaned-tool-call provider errors are classified as recoverable HTTP 400 `INTERNAL` and never as auth/quota/context-limit or HTTP 500.
- **SC-002**: 100% of tested interrupted-tool + orphan-error sequences recover with a fresh session and complete the phase.
- **SC-003**: 100% of tested permanent auth/config failures trigger zero session resets.
- **SC-004**: Persistent orphan errors stop after exactly two resets (three opens) and return the original error.
- **SC-005**: 100% of tested mid-flight interjection drains emit one event, return no unsafe hook `AdditionalContext`, and deliver the text at the next safe boundary or fresh-session recovery prompt.

## Assumptions

- The host (`nib/session`) owns bounded fresh-session recovery through the public CloseSession/OpenSession plugin RPCs; the Codex plugin owns error classification and interrupted-turn settling.
- Workspace filesystem edits remain on disk outside the poisoned thread, so the fresh session preserves workspace state by reusing the same working directory and session configuration.
- This fix does not alter HCL, scheduler, actor topology, or dashboard behavior.
