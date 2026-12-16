# Plan — Slice 226

## Technical Context

- New pure gate: `nib/session/reasoning_log_budget.go` (package `session`), importing
  only stdlib and `nib/harness/runtime`.
- Gate tests: `nib/session/reasoning_log_budget_test.go`.
- Legacy daemon pipeline: `internal/legacy/worker/daemon/daemon.go`
  (`nodeLogPipeline`, `eventKindLabel`, `logEventIsStructural`) and
  `internal/legacy/worker/daemon/daemon_log_cap_test.go`.
- Stage 13 executor forwarding: `internal/worker/runner/sofa_worker_executor.go`
  (`workerRunBundle`, `Execute`, `prepareRun`, `forwardHarnessEvents`,
  `harnessEventKindName`) and `internal/worker/runner/sofa_executors_test.go`.
- Event types: `nib/harness/runtime` `Event` / `EventKind`.
- Architecture baseline: `tests/arch/testdata/nib_dependency_snapshot.json` records the
  blueprint-required `internal/worker/runner -> nib/session` import edge (one added line;
  no other graph edge changes).

## Approach

1. **Red — Gate tests**: Add `reasoning_log_budget_test.go` with the two blueprint-named
   tests plus UTF-8-safe prefix and attribution-change coverage; run and confirm the
   expected compile/test failure before implementation.
2. **Green — Gate**: Implement `ReasoningLogGate` with small helpers:
   `resolveReasoningGateConfig`, `sameReasoningGroup`, `flushPendingLocked`,
   `appendReasoningLocked`, `exhaustReasoningLocked`, `emitTruncationWarningLocked`,
   and `utf8SafePrefix`. Every function stays well below `funlen <= 80` and
   `gocognit <= 30`.
3. **Red/Green — Daemon pipeline**: Add the 20 MiB reasoning + tool integration test to
   `daemon_log_cap_test.go`, wire `reasoningGate` into `newNodeLogPipeline`,
   `Emit`/`emitRaw`, periodic flush, and `FlushAndClose`, and add the two new event
   labels plus `EventCompactionCompleted` structural classification.
4. **Red/Green — Executor forwarding**: Add `TestSofaWorkerExecutorReasoningCoalescingAndSubQuota`
   to `sofa_executors_test.go`; wire the gate into `forwardHarnessEvents`, return
   `emit`/`flush`, and flush in `Execute` before `settleRun`.
5. **Quality gates**: Run `gofmt` on touched Go files, the three-package test command,
   the focused Issue #22 `TestNodeLogPipeline` suite, and
   `go run ./scripts/check-go-quality.go`.
6. **QC revision — encoded JSONL budgeting**: Add `EncodedSize func(runtime.Event) int64`
   to `ReasoningLogGateConfig`. Split the gate into small helpers for text emission
   (`emitTextEventLocked`, `emitEncodedTextEventLocked`, `encodedTextBudgetLocked`,
   `fitEncodedPrefixLocked`, UTF-8 boundary helpers) so the forced warning is reserved
   inside `PrimaryMax/4` and the truncated prefix is the longest rune-safe prefix whose
   redacted encoded JSONL fits. Wire `nodeLogPipeline` with `EncodedSize:
   p.encodedEventBytes` backed by shared `buildLogEvent`/`encodeLogEventLine` helpers so
   measurement and emission are byte-for-byte consistent.
7. **QC revision — usage preservation**: Track usage-bearing reasoning deltas separately
   from coalesced text (`pendingUsages`, `usageOnlyEvent`, `dropSuppressedLocked`). Keep
   the first delta's usage on its text chunk, emit later usages as ordered usage-only
   reasoning events, preserve empty-text usage deltas, and emit post-exhaustion usage
   records with empty text without charging or bypassing the text sub-quota.
8. **QC revision — primary reasoning accounting and metadata overflow (QC-003/QC-005)**:
   Add `EmitMetadata func(runtime.Event)` to `ReasoningLogGateConfig`. Charge every
   encoded reasoning record (coalesced text, usage-only records before and after
   exhaustion, and the warning) against the primary sub-quota. Hold a bounded safe
   warning reserve across attribution changes; if the actual warning still does not fit
   the remaining primary headroom, route it through `EmitMetadata`. Route usage-only
   records that do not fit the remaining primary headroom through `EmitMetadata` without
   reducing the reserved 75% primary tool budget.
9. **QC revision — daemon metadata separation and usage fallback (QC-003/QC-004)**:
   Track primary-pool and metadata-allowance bytes separately in `nodeLogPipeline`, add
   `emitMetadata` for metadata-only reasoning overflow, and when a coalesced reasoning
   text event carrying usage is rejected by the spool cap, attempt to persist the
   attributed usage-only record once before recording the dropped event and Issue #22
   truncation marker. Add the six-usage near-cap tool regression, coalesced-line
   rejection regression, and short-to-long attribution exact-75% tool regression.
10. **Closure**: Tick all tasks in `tasks.md`, write `/.sofa/artifacts/summary.md`, and
   call `sofa_complete_work`.

## Constitution Check

- **Spec-first**: This spec/plan/tasks triplet is created before production code.
- **TDD**: Failing tests precede each implementation step.
- **Pure core + real boundaries**: `ReasoningLogGate` is pure, mutex-guarded logic with
  no I/O; daemon tests exercise the real local spool/archive pipeline, and executor
  tests exercise the real event-forwarding path.
- **Runtime enforcement**: The 4 MiB sub-quota is enforced deterministically in the host
  log pipeline, not via LLM prompts.
- **`nib/` boundary**: No `os/exec`, `"git"`, `sofa/internal/...`, `hcl`, `cty`, or
  `golden` imports in `nib/session`.
- **Complexity gates**: Helpers keep every added/modified production function within
  `funlen <= 80` and `gocognit <= 30`, without `//nolint` abuse.
- **Parallel isolation**: Only the six blueprint-listed files, the one-line architecture
  snapshot update for the intentional `nib/session` reuse edge, this spec directory, and
  the summary artifact are touched.
