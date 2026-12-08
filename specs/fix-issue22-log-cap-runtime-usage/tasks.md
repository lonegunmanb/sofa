# Tasks: `fix-issue22-log-cap-runtime-usage`

**Input**: `spec.md`, `plan.md`

## Phase 1 — RED (tests first, must fail before production edits)

- [x] T001 Add `internal/worker/daemon/daemon_log_cap_test.go`:
      `TestNodeLogPipeline_PersistsStructuralEventsPastCap` — tiny `MaxLogBufferBytes`, a flood of
      large worker deltas, then worker usage, QC round-2 usage, `gatekeeper_result` and a
      `sofa_checkpoint` completion; assert the archive retains all usage/structural events with
      correct token totals/rounds, contains a `log_truncated` marker, and stays within
      `MaxBytes + LogMetadataBytes + marker overhead`.
- [x] T002 Add `TestNodeLogPipeline_FlushesOnPhaseAndRoundTransitions` — long
      `LogFlushInterval`, executor emits worker round-1 delta, blocks; test observes the archive
      via a counting store; role change (worker→gatekeeper) and round change (1→2) each trigger an
      upload before task completion.
- [x] T003 Add `TestNodeLogPipeline_FlushesPeriodicallyWhileDirty` — short `LogFlushInterval`
      (20ms), executor emits a delta, blocks; archive uploads happen at least twice without any
      checkpoint event.
- [x] T004 Add `internal/server/session_runtime_test.go`:
      `TestSummarizeSessionRuntime_OversizedLineIsSkippedWithoutWipingDigest` — a >4 MiB junk line
      between valid attributed lines yields no error and both valid events' metadata/usage.
- [x] T005 Add `TestSummarizeSessionRuntime_OversizedTrailingLineKeepsEarlierDigest` — oversized
      final line without a trailing newline still yields the earlier digest and no error.
- [x] T006 Run the new tests plus existing metadata tests and confirm they fail for the expected
      reason (cap drops structural events, no non-checkpoint uploads, `bufio.ErrTooLong`).

## Phase 2 — GREEN (minimal production change)

- [x] T007 `internal/worker/daemon/daemon.go`: add `DefaultLogMetadataBytes`,
      `DefaultLogFlushInterval`, `logTruncationMarkerKind`; `Options.LogMetadataBytes` /
      `Options.LogFlushInterval`; resolve defaults in `New`.
- [x] T008 `internal/worker/daemon/daemon.go`: extend `logPipelineConfig` and
      `nodeLogPipeline`; implement `logEventIsStructural`, `logEventIsPhaseBoundary`,
      structural allowance accounting in `Emit`, and the explicit truncation marker.
- [x] T009 `internal/worker/daemon/daemon.go`: dirty-byte periodic ticker (`stopCh`/`tickerDone`/
      `stopOnce`), transition flush in `Emit`, and cancellable join in `FlushAndClose`; keep
      `uploadErr` fail-closed and zero-credential guard.
- [x] T010 `internal/server/session_runtime.go`: replace `bufio.Scanner` with a bounded
      `bufio.Reader` loop (`readBoundedRuntimeLine`, `accumulateRuntimeLine`) that skips oversized
      lines and preserves existing digest semantics and non-EOF error handling.

## Phase 3 — REFACTOR & VERIFY

- [x] T011 Refactor for readability (shared classification helpers, marker writer); keep all tests
      green.
- [x] T012 Run `go run ./scripts/check-go-quality.go` and record evidence.
- [x] T013 Run `go test ./internal/worker/daemon/... ./internal/server/... -count=1` and
      `go test ./... -count=1`; record evidence.

## Evidence

| Gate | Command | Result |
|------|---------|--------|
| RED (server) | `go test ./internal/server/ -run TestSummarizeSessionRuntime -count=1` before the fix | FAIL `bufio.Scanner: token too long` |
| RED (daemon) | `go test ./internal/worker/daemon/ -run TestNodeLogPipeline -count=1` before the fix | FAIL (does not compile: unknown field `LogMetadataBytes`) |
| GREEN (server) | `go test ./internal/server/ -run TestSummarizeSessionRuntime -count=1` | PASS |
| GREEN (daemon) | `go test ./internal/worker/daemon/ -run TestNodeLogPipeline -count=1` | PASS |
| Packages | `go test ./internal/worker/daemon/ ./internal/server/ -count=1` | `ok internal/worker/daemon 0.807s`, `ok internal/server 2.945s` |
| Quality | `go run ./scripts/check-go-quality.go` (gofmt + `go vet ./...` + `go test ./... -count=1`) | PASS, all packages ok |
| Full suite | `go test ./... -count=1` | PASS |

Notes recorded during implementation:

- T006 was confirmed before any production edit; the daemon tests failed to compile because
  `Options.LogMetadataBytes` did not exist yet, which is the intended RED state.
- Both flush tests initially observed a partially uploaded archive because `Stat` succeeds on the
  first incremental upload; they now block on `waitForNodeReports` so assertions run against the
  completed spool. This removed a `t.TempDir` cleanup race in the periodic test.
- The suppression summary marker now begins with `log truncated:` so every `log_truncated` marker
  states the truncation explicitly rather than only the first one.
