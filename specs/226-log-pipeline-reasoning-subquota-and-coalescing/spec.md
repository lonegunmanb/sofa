# Slice 226 — Log Pipeline Reasoning Sub-Quota and Coalescing

## Overview

Protect the Issue #22 log-cap contract (`DefaultMaxLogBufferBytes` = 16 MiB and
`DefaultLogMetadataBytes` = 1 MiB) from high-volume `assistant_reasoning_delta`
streams. A reusable, dependency-free `ReasoningLogGate` in `nib/session` coalesces
consecutive reasoning deltas (same `SessionRole`, `Round`, `SessionID`, and
`MessageID`) into 4 KiB chunks and imposes an independent reasoning byte sub-quota
(default 4 MiB, or 25% of the primary spool cap when that is smaller). Once the
sub-quota is exhausted, only further reasoning deltas are dropped, with exactly one
observable `session_warning` marker, leaving at least 75% of the primary log pool for
tool calls, outputs, and assistant messages.

Both the legacy daemon log pipeline (`internal/legacy/worker/daemon`) and the Stage 13
`SofaWorkerExecutor` harness-event forwarding path (`internal/worker/runner`) use the
same gate.

## Requirements

1. **Reusable gate (`nib/session/reasoning_log_budget.go`)**
   - Export `DefaultReasoningCoalesceBytes = 4 * 1024`,
     `DefaultMaxReasoningLogBytes = 4 * 1024 * 1024`, and
     `ReasoningTruncatedPrefix = "reasoning_log_truncated:"`.
   - Export `ReasoningLogGateConfig{CoalesceBytes, MaxBytes, PrimaryMax, EncodedSize,
     EmitMetadata}` and `NewReasoningLogGate(cfg)`. `EncodedSize`, when supplied, returns
     the actual redacted, JSON-encoded JSONL line size of one emitted event including
     framing. `EmitMetadata`, when supplied by a capped caller, receives structural
     reasoning records (usage-only records or an oversized truncation warning) that no
     longer fit in the primary reasoning sub-quota so the caller can charge them against
     its separate bounded Issue #22 metadata allowance instead of consuming the reserved
     primary tool space.
   - `CoalesceBytes <= 0` defaults to 4 KiB.
   - `MaxBytes <= 0` defaults to 4 MiB; when `PrimaryMax > 0`, the effective cap is
     `min(DefaultMaxReasoningLogBytes, PrimaryMax/4)` (explicit `MaxBytes` is clamped
     to `PrimaryMax/4` when larger, preserving the 75% headroom invariant).
   - Consecutive `EventAssistantReasoningDelta` events with the same
     `(SessionRole, Round, SessionID, MessageID)` are coalesced into one event whose
     `Text` is the concatenation, flushing immediately at `>= CoalesceBytes`.
   - Any non-reasoning event first flushes the buffered reasoning tail synchronously
     before emitting that event, preserving strict event ordering (100% append-only).
   - `Flush(emit)` flushes any buffered tail; empty reasoning text without
     `TokenUsage` is ignored, and empty/nil emitters are safe.
   - The cumulative reasoning contribution written through the primary emit callback is
     strictly capped by both the raw text ceiling and, when `EncodedSize` is supplied,
     the actual encoded JSONL ceiling (including framing, every usage-only reasoning
     record, and the single truncation warning). The gate holds a bounded warning
     reserve across attribution changes; when the next delta would exceed either ceiling,
     the gate emits the longest UTF-8-safe prefix that fits, flushes, marks itself
     exhausted, and emits exactly one `EventSessionWarning` whose text begins with
     `ReasoningTruncatedPrefix` and carries the truncated chunk's session attribution.
     If an attribution change makes the actual warning larger than the remaining primary
     headroom, the warning is routed through `EmitMetadata` (or the normal emitter when
     no metadata sink is configured).
   - Every reasoning delta carrying `TokenUsage` preserves its usage record and
     attribution (event ID, session, round, role, model) in arrival order even when its
     text is coalesced, empty, or suppressed by the sub-quota. Within a coalesced chunk,
     the first delta's usage rides the text event and later deltas' usages are emitted as
     usage-only reasoning events in order; usage records after exhaustion are emitted
     with empty text and never re-enable or bypass the reasoning text cap. Every
     usage-only reasoning record is charged against the same encoded primary reasoning
     headroom when it fits; records that cannot fit there are routed through
     `EmitMetadata` so an unbounded usage stream cannot displace the 75% primary tool
     reserve.
   - Subsequent reasoning deltas after exhaustion are dropped without emitting more
     warnings. Non-reasoning events continue to pass through untouched.
   - `nib/session` remains Git-free: no `os/exec`, no `"git"` literal, and no
     `sofa/internal/...`, `hcl`, `cty`, or `golden` imports.

2. **Legacy daemon pipeline (`internal/legacy/worker/daemon/daemon.go`)**
   - `nodeLogPipeline` owns a `*session.ReasoningLogGate` initialized with
     `PrimaryMax: cfg.MaxBytes`, `EncodedSize: p.encodedEventBytes`, and
     `EmitMetadata: p.emitMetadata`, where the sizer shares `buildLogEvent` (redaction and
     field mapping) and `encodeLogEventLine` (`json.Marshal` plus trailing newline) with
     `emitRaw`, so JSON escaping (`<` -> 6 bytes), event framing, and timestamp width are
     all accounted for.
   - The pipeline tracks primary-pool bytes and metadata-allowance bytes separately.
     `emitMetadata` writes only to the bounded metadata allowance without consuming
     primary capacity; normal structural events still fill the primary pool first and
     then spill into metadata as required by Issue #22.
   - `Emit(ev)` routes through the gate to the existing `emitRaw(ev)` implementation
     (redaction, PubSub, JSONL capping, incremental uploads, and `log_truncated` markers
     keep their existing Issue #22 semantics).
   - When a coalesced reasoning text line carrying the first delta's `TokenUsage` is
     rejected by the spool cap, the pipeline tries once to persist an attributed
     usage-only record before incrementing the dropped count and writing the
     `log_truncated` marker, preserving ordering and hard caps.
   - Periodic flush ticks flush the gate before checking dirty bytes; `FlushAndClose`
     flushes the gate before writing the final suppression summary and uploading.
   - Under a default 16 MiB primary cap, the effective reasoning sub-quota is exactly
     4 MiB, leaving at least 12 MiB for tool calls, outputs, and assistant messages.
   - `eventKindLabel` maps `EventContextPressure` to `"context_pressure"` and
     `EventCompactionCompleted` to `"compaction_completed"`; `logEventIsStructural`
     marks `EventCompactionCompleted` as structural so it survives a full primary pool
     inside the 1 MiB metadata allowance.

3. **Stage 13 executor forwarding (`internal/worker/runner/sofa_worker_executor.go`)**
   - `forwardHarnessEvents` routes harness events through the same `ReasoningLogGate`
     and returns both the emit callback and a flush callback.
   - `SofaWorkerExecutor.Execute` flushes the gate after the worker runner finishes and
     before `settleRun`, so trailing reasoning and the executor outcome preserve order.
   - `harnessEventKindName` maps `EventContextPressure` to `"context_pressure"` and
     `EventCompactionCompleted` to `"compaction_completed"`.

## Non-Goals / Boundaries

- Do not change the Issue #22 total caps (`DefaultMaxLogBufferBytes` 16 MiB,
  `DefaultLogMetadataBytes` 1 MiB), `log_truncated` marker format, incremental upload
  triggers, or `summarizeSessionRuntime` semantics.
- Do not modify `nib/session/**` Git-free constraints or add internal dependencies to
  `nib/session`.
- Do not modify `plugins/**`, `internal/spec/**`, HCL schema, or unrelated packages.
- Do not drop or reorder any non-reasoning event.

## Acceptance Criteria

- `TestReasoningLogGate_40kDeltas20MiBPreserves100PercentToolLogs`:
  40,000 x 550-byte reasoning deltas (> 21 MB / > 4 MiB) interleaved with and followed
  by 100 tool-call/shell-output/completion/message cycles produce:
  - `<= 1,100` emitted `assistant_reasoning_delta` events;
  - cumulative emitted reasoning text `<= 4 MiB`;
  - exactly one `session_warning` beginning with `reasoning_log_truncated:`;
  - 100% of non-reasoning tool/message events preserved in order.
- `TestReasoningLogGate_StrictOrderingBeforeToolStart`:
  a 500-byte reasoning delta followed immediately by `EventToolExecutionStart` emits
  the reasoning delta strictly before the tool start event.
- `TestNodeLogPipeline_ReasoningSubQuotaPreservesToolLogs`:
  the 16 MiB daemon pipeline survives a > 20 MiB reasoning stream with 100% of
  interleaved/trailing tool and assistant events on disk and zero main-pool
  `log_truncated` markers, while all existing Issue #22 `TestNodeLogPipeline` tests
  remain green.
- `TestReasoningLogGate_PreservesUsageAcrossCoalescingAndExhaustion` and
  `TestNodeLogPipeline_ReasoningPreservesUsageAcrossCoalescingAndExhaustion`:
  consecutive same-group reasoning deltas with distinct `Usage.APICallID`s, empty-text
  usage deltas, and post-exhaustion usage-bearing deltas all archive their usage records
  in arrival order with attribution intact, while reasoning text stays inside the
  sub-quota and only one truncation warning is emitted.
- `TestReasoningLogGate_EncodedSizeCapsEscapedTextAndReservesWarning` and
  `TestNodeLogPipeline_ReasoningEscapedSubQuotaPreservesToolLogs`:
  reasoning deltas composed of `<` (which JSON-encodes to `\u003c`, six bytes) stay
  within the encoded 4 MiB sub-quota including framing and the warning, leave the 16 MiB
  primary pool untruncated, and preserve 100% of interleaved/trailing tool calls, shell
  outputs, completions, and assistant messages.
- `TestReasoningLogGate_UsageOnlyOverflowRoutesToMetadataAndPreservesOrder`,
  `TestReasoningLogGate_WarningReservationAcrossAttributionChange`,
  `TestReasoningLogGate_HugeAttributionWarningRoutesToMetadata`, and the daemon
  regressions for six usages near a full primary pool, coalesced-line rejection with a
  storable usage record, and short-to-long attribution followed by exact 75% encoded
  tool output:
  every usage-only record is charged to the primary reasoning sub-quota or routed to the
  bounded metadata allowance, attribution changes never push the actual warning past
  the remaining primary reasoning budget, a rejected coalesced text line still archives
  its first attributed usage record before the truncation marker when it fits, and tool
  output retains the full 75% primary reservation.
- `TestSofaWorkerExecutorReasoningCoalescingAndSubQuota`:
  `SofaWorkerExecutor` event forwarding coalesces reasoning deltas, emits one
  `reasoning_log_truncated:` warning at the 4 MiB sub-quota, drops only excess reasoning,
  and preserves tool events plus trailing reasoning flush ordering.
- All acceptance commands pass:
  - `go test ./nib/session/... ./internal/legacy/worker/daemon/... ./internal/worker/runner/... -count=1`
  - `go run ./scripts/check-go-quality.go`
