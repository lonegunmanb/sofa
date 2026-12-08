# Implementation Plan: Log Cap Runtime/Usage Preservation & Incremental Log Flush (`fix-issue22-log-cap-runtime-usage`)

## Constitution Check

- **I. Spec-First**: `spec.md` (this slice) precedes all production edits.
- **II. TDD**: `tasks.md` lists failing tests first; each was observed red before implementation.
- **III. Pure core / boundaries**: no new external dependency; the pipeline already owns the
  filesystem spool and `blob.Store` boundary.
- **IV. Runtime enforcement**: cap classification, truncation markers and upload freshness are
  deterministic runtime behavior, not prompt trust.
- **V. Single-node/distributed parity**: unchanged; both modes share the daemon spool.
- **VI. Research-first & surgical**: scoped to two files plus their tests; `log_window.go` was
  studied as the bounded-oversized-line reference and left untouched.

## Architecture

```
harness Event ──► nodeLogPipeline.Emit
                    ├─ mutate to LogEvent (redacted)
                    ├─ PubSub publish (unchanged)
                    └─ mutex:
                         ├─ classify: structural vs streaming text
                         ├─ write under MaxBytes, overflow structural into the LogMetadataBytes allowance
                         ├─ on first overflow: append one `log_truncated` marker
                         └─ flush triggers:
                              ├─ sofa_checkpoint completion (existing)
                              ├─ role / round change, gatekeeper_*, session_idle
                              └─ dirty-byte periodic ticker (cancellable)
FlushAndClose ──► stop ticker → append suppression summary → upload → close temp file

server.summarizeSessionRuntime ──► bufio.Reader bounded-line loop
                                    ├─ line > 4 MiB: skip to newline, keep scanning
                                    ├─ non-EOF error: (nil, err) unchanged
                                    └─ EOF: return accumulated digest
```

## Changes

### `internal/worker/daemon/daemon.go`

- New constants `DefaultLogMetadataBytes` (1 MiB structural allowance) and
  `DefaultLogFlushInterval` (20s), plus `logTruncationMarkerKind = "log_truncated"`.
- `Options`: `LogMetadataBytes`, `LogFlushInterval`; `WorkerDaemon` caches resolved values in
  `New` (falling back to the defaults).
- `logPipelineConfig`: `MetadataBytes`, `FlushInterval`.
- `nodeLogPipeline`: `metadataBytes`, `lastUploadedBytes`, `droppedEvents`, `truncationMarked`,
  `lastRole`, `lastRound`, `stopCh`, `tickerDone`, `stopOnce`.
- `newNodeLogPipeline`: starts the periodic ticker goroutine only when a usable store and a
  positive interval are configured.
- `Emit`: classify structural vs streaming; write streaming only under `MaxBytes`; write
  structural under `MaxBytes` then the metadata allowance; append one explicit `log_truncated`
  marker on first suppression; flush on the existing checkpoint trigger plus role, round, and
  phase-boundary transitions.
- `FlushAndClose`: idempotently stop/join the ticker, append the suppression summary marker,
  upload, close, remove temp file.
- `uploadLocked` records `lastUploadedBytes` on success; `uploadIfDirtyLocked` skips no-op
  uploads for tick/transition triggers.

### `internal/server/session_runtime.go`

- Replace `bufio.Scanner` with a reusable `bufio.Reader` plus `readSessionRuntimeLine`, which
  accumulates at most `sessionRuntimeMaxLineBytes` and skips the remainder of an oversized line.
- Extract per-line accumulation into `accumulateSessionRuntimeLine`, preserving malformed-line skipping,
  last-wins identity/round, usage accumulation and phase attribution.
- Non-EOF reader errors still return `(nil, err)`; EOF returns the accumulated digest.

## Testing Strategy (Red → Green → Refactor)

- **RED**:
  - Daemon: cap-crossing usage/structural survival + marker + bounded size; transition flush with
    a long interval; periodic flush with a short interval (both observed through a counting
    `blob.Store` decorator while the executor blocks).
  - Server: oversized middle line, oversized trailing line without newline, and no regression on
    reader-error semantics.
- **GREEN**: minimal pipeline ordering/classification/allowance, ticker and transition triggers,
  bounded-line reader.
- **REFACTOR**: shared small helpers (`logEventIsStructural`, `logEventIsPhaseBoundary`,
  `readSessionRuntimeLine`, `accumulateSessionRuntimeLine`) with no behavior change.

## Verification

- `go run ./scripts/check-go-quality.go`
- `go test ./internal/worker/daemon/... ./internal/server/... -count=1`
- `go test ./... -count=1`

## Implementation Notes

- `Options.LogMetadataBytes` (default `DefaultLogMetadataBytes` = 1 MiB) and
  `Options.LogFlushInterval` (default `DefaultLogFlushInterval` = 20s, negative disables) are
  resolved in `New` and forwarded to `logPipelineConfig.MetadataBytes` / `FlushInterval`.
- Both `log_truncated` markers (first suppression and the teardown summary) carry a `log truncated`
  prefix so truncation is explicit and observable, never a silent whole-stream drop.
- `FlushAndClose` still uploads unconditionally, preserving the pre-existing final-archive
  behavior; the ticker and transition triggers use `uploadIfDirtyLocked`.
