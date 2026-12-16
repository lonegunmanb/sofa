# Slice 222 Summary — Physical Execution Fact Ledger, 16 KiB Handoff Diary, and Controlled Preemption

## Implemented

- Added `nib/session/fact_ledger.go` with thread-safe `ExecutionFactLedger`:
  - records the current changed-file list and the latest three write/verifier actions with
    `exit=` / failed status;
  - extracts structured read targets and line ranges from common JSON keys, and shell read
    targets from `sed -n`, `head`, `tail`, `cat`, `nl`, and `go doc`, falling back to a
    normalized 120-char command signature;
  - maintains a 24-entry LRU of `(Target, RangeOrQuery)` reads and deduplicates only exactly
    equal `Target` and `RangeOrQuery` pairs, so suffix-related relative paths such as
    `src/config.go` and `config.go` remain separate tracked reads;
  - a write invalidates every tracked read matching the target by normalized path or path-segment
    suffix, and a later reread refreshes only the exact `(Target, RangeOrQuery)` entry while
    leaving unread ranges and other suffix-related targets invalidated;
  - a changed workspace digest conservatively invalidates every tracked read matching either the
    previous or current changed-file set, including retained dirty paths whose re-edit cannot be
    distinguished from a newly added path;
  - renders `## Physical Execution Fact Snapshot` and enforces the `6 KiB` UTF-8-safe cap via
    `truncateUTF8`.
- Extended `nib/session/recent_diary.go` with `DefaultHandoffDiaryMaxBytes = 16 * 1024` and
  `FormatHandoffDiarySummary`, preserving dense `file:line:symbol` coordinates while leaving the
  existing 4 KiB `FormatRecentDiarySummary` unchanged.
- Extended `nib/session/watchdog.go` with `TurnPreemptReason` (`None`, `ContextHandoff`,
  `BlindGateDeny`), `WatchdogTurnOptions.PreemptCh`, and `RunTurnWithPreemption`.
  `RunTurnWithRetryAndWatchdog` delegates to `RunTurnWithPreemption`. Preemption and stall share
  `abortMu` and a single-owner claim: once preemption is recorded, the stall path cannot mark the
  turn stalled or issue a second `Abort`; an in-flight stall abort is upgraded to the controlled
  preemption reason without another RPC. Controlled preemption waits for
  `WaitForZeroActiveTools`, swallows abort-induced `turnErr` (e.g. 499), and returns the summary
  plus reason with zero in-place retries or retry-budget consumption. Existing stall recovery and
  transient retry behavior remain intact.

## Tests Added / Updated

- `nib/session/fact_ledger_test.go`:
  - `TestExecutionFactLedger_InvalidatesModifiedFileAndCapsAt6KiB` (now supplies retained
    multibyte reads that exceed 6 KiB before truncation, asserts the cap is filled, UTF-8 stays
    valid, and the retained tail sentinel beyond the cap is absent);
  - `TestExecutionFactLedger_PartialRereadKeepsOtherRangesInvalidated`;
  - `TestExecutionFactLedger_ChangedDigestInvalidatesRetainedDirtyPath`;
  - `TestExecutionFactLedger_KeepsDistinctSuffixRelatedReadTargets` (verifies `src/config.go` and
    `config.go` at lines 1-10 appear as separate current reads);
  - `TestExecutionFactLedger_SuffixRelatedReadKeepsModifiedWarning` (verifies rereading
    `config.go` after editing `src/config.go` leaves the modification warning intact until the
    exact target is reread).
- `nib/session/recent_diary_test.go`: `TestFormatHandoffDiarySummary_Preserves12KiBCoordinates`
- `nib/session/preempt_turn_test.go`:
  - `TestRunTurnWithPreemption_DrainsInFlightHostToolAndSkipsRetry`;
  - `TestRunTurnWithPreemption_StallWatchdogDoesNotDoubleAbort` (waits for hard cancellation and
    proves one `Abort`, one `RunTurn`, zero retries, controlled reason);
  - `TestStallWatchdog_PreemptionSuppressesOverlappingStall` (deterministic overlap under
    `abortMu`).

## Verification

- `go test ./nib/session/... -count=1` — pass.
- `go test -race ./nib/session/... -count=1` — pass.
- `golangci-lint run ./nib/session/...` — `0 issues.`
- `go run ./cmd/hookspurity ./nib/...` — pass (exit 0).
- `go run ./scripts/check-go-quality.go` — pass (exit 0; full repo tests and quality checks).
- `gofmt -l` on all touched Go files — clean.

## Scope

No `runner.go`, HCL, plugin, log-pipeline, or UI changes were made. `nib/session` remains free of
`os/exec`, `sofa/internal`, HCL/cty/golden imports, and exact `"git"` string literals.
