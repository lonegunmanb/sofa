# Slice 222 — `nib/session` Physical Execution Fact Ledger, 16 KiB Handoff Diary Budget, and Controlled Preemption Channel

## Overview

Prepare the slice 223 active-handoff and passive-compaction foundation inside `nib/session`:
an objective physical execution fact ledger, a 16 KiB handoff diary format budget, and a
non-error controlled-preemption channel that exits a turn through the watchdog dual barrier
without retrying the old session.

## Requirements

1. **Physical execution fact ledger (`nib/session/fact_ledger.go`)**
   - Zero workflow-specific assumptions and zero process execution; `nib/session` remains
     free of `os/exec`, `sofa/internal`, HCL/cty/golden, and exact `"git"` string literals.
   - Track the latest workspace changed-file list, the latest three write/verification
     actions with exit codes, and up to 24 LRU read entries `(Target, RangeOrQuery)`.
   - Extract structured read paths/ranges from JSON arguments and extract shell read targets
     from `sed`, `head`, `tail`, `cat`, `nl`, and `go doc` command previews; fall back to a
     normalized command signature truncated to 120 characters.
   - Deduplicate identical `(Target, RangeOrQuery)` reads, move them to the LRU tail, evict the
     oldest entry above 24, and clear `Modified` when a previously invalidated target is
     re-read.
   - A write action or a changed workspace snapshot must immediately mark matching reads
     `[MODIFIED SINCE LAST READ]`.
   - `FormatSnapshot()` must render a compact Markdown physical fact snapshot and enforce a
     strict `6 KiB` UTF-8-safe byte ceiling.

2. **16 KiB handoff diary budget (`nib/session/recent_diary.go`)**
   - Export `DefaultHandoffDiaryMaxBytes = 16 * 1024`.
   - Export `FormatHandoffDiarySummary(diaries []CheckpointDiary) string`, formatting the latest
     two diaries under the expanded 16 KiB budget so dense `file:line:func` coordinates survive
     without truncation.
   - Existing 4 KiB `FormatRecentDiarySummary` behavior remains unchanged.

3. **Controlled preemption channel (`nib/session/watchdog.go`)**
   - Define `TurnPreemptReason` with `TurnPreemptNone`, `TurnPreemptContextHandoff`, and
     `TurnPreemptBlindGateDeny`.
   - Add `PreemptCh <-chan TurnPreemptReason` to `WatchdogTurnOptions`.
   - Add `RunTurnWithPreemption(ctx, sess, prompt, opts)` returning
     `(runtime.TurnSummary, TurnPreemptReason, error)` while keeping
     `RunTurnWithRetryAndWatchdog` as a delegating compatibility wrapper.
   - On a non-zero preemption reason, share the stall watchdog's `abortMu` + `sess.Abort`
     + configured abort grace + `cancelTurn()` sequence, and never mark the turn as stalled.
   - In the retry loop, after parent-context checks and before stall recovery, wait for all
     in-flight host tools to drain via `WaitForZeroActiveTools(ctx)` and return the turn
     summary with the preemption reason and no error, swallowing abort-induced `turnErr` and
     consuming zero model/lifecycle/stall retries.
   - Preserve existing stall recovery and transient retry behavior.

## Non-Goals

- No `runner.go` active-handoff orchestration changes (deferred to slice 223).
- No HCL attributes, plugin changes, log-pipeline changes, or UI changes.

## Acceptance Criteria

- `TestExecutionFactLedger_InvalidatesModifiedFileAndCapsAt6KiB` passes.
- `TestFormatHandoffDiarySummary_Preserves12KiBCoordinates` passes.
- `TestRunTurnWithPreemption_DrainsInFlightHostToolAndSkipsRetry` passes.
- `go test ./nib/session/... -count=1` passes.
- `go run ./cmd/hookspurity ./nib/...` passes.
- `go run ./scripts/check-go-quality.go` passes.
