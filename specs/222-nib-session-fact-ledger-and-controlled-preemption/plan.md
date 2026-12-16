# Slice 222 Implementation Plan

## Touched Files

| Action | Path | Purpose |
| :---: | :--- | :--- |
| Create | `nib/session/fact_ledger.go` | Thread-safe `ExecutionFactLedger` with 6 KiB rendering, LRU reads, modification invalidation, and recent actions |
| Create | `nib/session/fact_ledger_test.go` | Red tests for read extraction, modification invalidation, recent actions/exit codes, and 6 KiB UTF-8 cap |
| Modify | `nib/session/recent_diary.go` | Add `DefaultHandoffDiaryMaxBytes` and `FormatHandoffDiarySummary` |
| Modify | `nib/session/recent_diary_test.go` | Red test proving 12 KiB coordinates survive handoff formatting while 4 KiB summary truncates |
| Modify | `nib/session/watchdog.go` | Add `TurnPreemptReason`, `WatchdogTurnOptions.PreemptCh`, `RunTurnWithPreemption`, and shared abort/drain path |
| Create | `nib/session/preempt_turn_test.go` | Red test proving Abort, in-flight host-tool drain, swallowed 499 error, and single RunTurn attempt |

## Design

- `ExecutionFactLedger` owns its own `sync.Mutex` so it can be embedded or stored behind
  `GateController.mu` without locking assumptions. Zero value is usable.
- JSON extraction uses case-aware lookups for `path`/`file_path`/`filePath`/`TargetFile` and
  line range keys (`offset`/`limit`, `start_line`/`end_line`, `StartLine`/`EndLine`). Shell
  extraction reuses existing `nib/session` shell tokenization helpers (`splitShellSegments`,
  `parseShellWords`, `wordValues`, `stripLeadingEnvWords`, `commandBaseName`,
  `canonicalizeShellCommand`) without invoking any process.
- Write and snapshot invalidation normalize separators and treat exact matches or path-segment
  suffixes as the same relative path. Read deduplication is stricter: only an exactly equal
  `Target` and `RangeOrQuery` refreshes an LRU entry. Every read target stores a `Modified` flag;
  writes and snapshot digest changes flip matching entries so stale line numbers are explicitly
  called out.
- `FormatSnapshot` builds deterministic Markdown, then applies `truncateUTF8` with the 6 KiB
  ceiling to guarantee both the byte cap and valid UTF-8.
- `recent_diary.go` reuses `FormatRecentDiarySummaryWithLimit` with the 16 KiB handoff budget.
- `watchdog.go` introduces a small preemption watcher sharing the existing `abortMu`,
  `turnFinished`, `turnFinishedCh`, `stopWatch`, `abortGrace`, and `cancelTurn` guards. The
  retry loop returns `(summary, reason, nil)` before stall recovery after
  `WaitForZeroActiveTools(ctx)` drains active host tools.

## Test Strategy

1. Red: add the three required named tests plus supporting assertions and run them to observe
   expected compile/assertion failures.
2. Green: implement `fact_ledger.go`, `recent_diary.go`, and `watchdog.go` minimally.
3. Refactor: keep every production function under `funlen <= 80` and `gocognit <= 30`, run
   `gofmt`, `go test ./nib/session/... -count=1`, `go run ./cmd/hookspurity ./nib/...`, and
   `go run ./scripts/check-go-quality.go`.

## Risks & Mitigations

- **Watchdog regressions**: keep `triggerStall` behavior intact and only share the abort lock.
- **UTF-8 budget overflow**: always run final output through `truncateUTF8`.
- **Git boundary test**: never import `os/exec` or use exact `"git"` literal in production
  `nib/session` files; reuse pure string helpers only.
