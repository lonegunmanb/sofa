# Feature Specification: Log Cap Runtime/Usage Preservation & Incremental Log Flush (`fix-issue22-log-cap-runtime-usage`)

**Feature Branch**: `issue22-log-cap-runtime-usage`

**Created**: 2026-12-08

**Status**: Implemented

**Input**: GitHub Issue #22 — QC/worker round & token usage freeze at the 16 MiB log cap and lag during QC rounds.

## Problem

`internal/worker/daemon` streams every harness event into a local JSONL spool and archives it under
`runs/<run>/logs/<node>/epoch-<n>.jsonl`. The spool is capped at
`DefaultMaxLogBufferBytes` (16 MiB) and `nodeLogPipeline.Emit` drops **every** event once the cap is
reached — including `assistant_usage` (token accounting), `session_role`/`round` attribution, and
`gatekeeper_*` phase transitions. The Node Inspector's `summarizeSessionRuntime` therefore freezes
the displayed QC/worker round and token usage at whatever was recorded before the cap, and a long
QC round additionally shows stale progress because the archive is only uploaded on
`sofa_checkpoint` completion or task teardown.

Two smaller defects compound the freeze:

1. `summarizeSessionRuntime` uses `bufio.Scanner` with a 4 MiB max token. One oversized line makes
   `Scan` return `bufio.ErrTooLong`, `scanner.Err()` is returned, and `readSessionRuntime` degrades
   to `nil` — the whole digest disappears instead of skipping the bad line.
2. Nothing flushes the spool between checkpoints, so already-written metadata can lag by a whole QC
   round.

## Required Behavior

1. **Bounded metadata survival across the cap**
   - Once `writtenBytes` reaches `MaxBytes`, non-structural streaming events (`*_delta`,
     `tool_execution_progress`, `tool_shell_output`, plain messages) MUST be suppressed.
   - Structural events MUST keep being persisted inside a separate bounded allowance
     (`DefaultLogMetadataBytes`, layered above `MaxBytes`): `assistant_usage` (including any event
     carrying `TokenUsage`), `session_warning`, `session_idle`, `subagent_*`,
     `gatekeeper_start|failure|result`, `human_interjection`, `board_message`, and
     `tool_execution_complete` (which carries `sofa_checkpoint` final summaries).
   - Total spool growth MUST stay bounded by `MaxBytes + MaxMetadataBytes`.
   - Suppression MUST be explicit and observable: exactly one `log_truncated` marker line is
     appended when the primary cap is first reached, and one summary marker (with the suppressed
     event count) is appended at flush/close. Dropped events are never silent.
2. **Incremental uploads**
   - The pipeline MUST upload on worker/QC role changes, round changes, `gatekeeper_start`,
     `gatekeeper_failure`, `gatekeeper_result`, and `session_idle`, in addition to the existing
     `sofa_checkpoint` completion trigger.
   - A cancellable periodic ticker MUST upload dirty bytes on a configurable interval
     (`DefaultLogFlushInterval`, default 20s) and stop in `FlushAndClose`.
   - Uploads remain mutex-serialized against writes, never duplicate or lose bytes (the file is
     re-read from offset 0 under the pipeline mutex), preserve `uploadErr` fail-closed behavior, and
     preserve the zero-credential guard.
   - A tick/transition with no new bytes MUST NOT issue a redundant upload.
3. **Digest resilience**
   - `summarizeSessionRuntime` MUST use a bounded `bufio.Reader` line loop instead of
     `bufio.Scanner`: a line longer than `sessionRuntimeMaxLineBytes` (4 MiB) is skipped, scanning
     continues with the next JSONL line, and no `bufio.ErrTooLong` is ever returned.
   - Existing semantics are preserved: malformed lines skipped, last-wins non-empty
     `session_id`/non-zero `round`, accumulated `assistant_usage`, last attributed role wins the
     active phase, non-EOF reader errors still return `(nil, err)`.
4. **No regressions**: existing log metadata, redaction, zero-credential, cache, and bounded-window
   tests keep passing; no changes outside `internal/worker/daemon` and `internal/server`.

## Acceptance Scenarios

1. Given a spool cap of N bytes and a stream of large worker deltas followed by `assistant_usage`,
   a QC round-2 usage event, a `gatekeeper_result`, and a `sofa_checkpoint` completion, when the
   task finishes, the archived JSONL still contains every usage/structural event with correct
   token totals and round attribution, contains a `log_truncated` marker, and its size is at most
   `N + MaxMetadataBytes + marker overhead`.
2. Given `LogFlushInterval = 20ms`, when the executor emits deltas and keeps running, the archive
   is uploaded at least twice before completion.
3. Given a large flush interval, when the executor changes session role or round, the archive is
   uploaded before task completion.
4. Given a JSONL log containing a line larger than 4 MiB between two valid attributed events,
   `summarizeSessionRuntime` returns the digest of both valid events with no error.
5. Given a mid-stream reader failure, `summarizeSessionRuntime` still returns `(nil, err)`.

## Out of Scope

- Web/UI rendering changes, new REST fields, and MCP surfaces.
- Changes to the 16 MiB default itself or to any other package.
