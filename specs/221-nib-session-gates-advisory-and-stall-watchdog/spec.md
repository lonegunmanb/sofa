# Slice 221 — `nib/session` Dual-Channel Read-Budget Gates, Atomic Advisory Buffer, and Post-Commit Stall Watchdog

## Overview

Wire the slice 220 `WorkspaceProbe`, `CappedReadOnlyBucket`, and `SnapshotReadDedup`
primitives into `GateController` for both non-host tools (`PreToolUse` /
`PostToolUseContext`) and host-managed tools (`WrapHostTool`), add an atomic
single-shot pending-advisory buffer, and extend the checkpoint watchdog with
post-commit stall detection backed by `CallsSinceLastMutation`.

## Requirements

1. **Gate configuration and lifecycle**
   - Extend `GateControllerConfig` with `WorkspaceProbe`, `PermissionMode`,
     `ReadOnlyCallCap`, `PostCommitStallSoftThreshold`,
     `PostCommitStallHardThreshold`, `SupportsPostToolContext`, and
     `DenyFeedbackMode`.
   - Initialize a `CappedReadOnlyBucket`, a `SnapshotReadDedup`, in-flight read
     metadata, and resolved post-commit stall thresholds (defaults 45 soft / 60 hard;
     values `<= 0` use defaults; hard is clamped to at least soft).
   - Provide `SeedWorkspaceBaseline(ctx)` that samples the probe outside the
     controller mutex and seeds the initial digest in both the bucket and dedup lock.

2. **Non-host tool channel (`PreToolUse` + `PostToolUseContext`)**
   - In `PreToolUse`, after existing safety gates, duplicate-call handling, and quota
     reservation, enforce the same-snapshot duplicate-read lock and the capped
     read-only bucket. Existing `NegotiationOnly`, round, checkpoint, pause, human,
     quota, and writable-path gates remain authoritative and must never be bypassed
     by the read budget. A quota denial must never spend a read-budget probation
     pass; a read-guard denial after quota reservation rolls the quota back.
   - Store per-call canonical read key and command preview when the call is admitted,
     for both named and anonymous calls. Anonymous read metadata is reconciled only
     against anonymous reservations and never borrows a named call's metadata.
   - Implement `PostToolUseContext` that correlates the terminal report with the live
     admitted invocation, samples the workspace fingerprint outside the mutex, and
     settles the bucket and dedup state exactly once across event-fallback,
     definitive, and alias reports while preserving definitive failure quota
     rollback. Turn cleanup (`EndTurn` / `AbortTurnCleanup`) clears all per-call read
     metadata and settlement markers.
   - When `SupportsPostToolContext` is true, return the advisory synchronously in
     `PostToolUseOutput.AdditionalContext`; otherwise buffer it atomically in
     `pendingAdvisoryContext`.

3. **Atomic pending-advisory delivery**
   - `pendingAdvisoryContext` is consumed exactly once under the controller mutex.
   - On every final `PreToolUse` allow in inline-feedback mode (including same-ID
     retry early returns), append the consumed advisory to `AdditionalContext`.
   - On every `PreToolUse` denial in inline-feedback mode (including negotiation
     locks, drain errors, existing gates, and quota denials), consume the pending
     advisory and append it to `DenyReason` so concurrent tool bursts cannot
     duplicate the warning and denials cannot drop it.
   - Blind-feedback mode leaves the pending advisory buffered for later handoff
     handling.

4. **Host-managed tool channel (`WrapHostTool`)**
   - For `HostToolReadOnly` and `HostToolBusiness`, enforce the duplicate-read lock
     and read bucket at admission after existing safety gates and quota reservation,
     mapping `HostToolReadOnly` to `ToolCategoryRead` and `HostToolBusiness` to
     `ToolCategoryUnspecified`. Quota denial never spends a probation pass, and a
     read-guard denial rolls reserved quota back.
   - Protocol host tools (`HostToolCheckpoint`, `HostToolCompleteWork`,
     `HostToolHandoff`, `HostToolCustomTerminate`, `HostToolNegotiation`,
     `HostToolBoardReply`) remain exempt and always usable even when tokens are zero.
   - On completion, sample the workspace fingerprint outside the mutex, settle the
     read bucket for non-protocol tools, and append any settlement advisory or
     pending advisory to `TextResultForLLM`. Host-tool result delivery is never a
     no-op and preserves existing interjection behavior.

5. **Post-commit stall watchdog**
   - Add `DefaultPostCommitStallSoftThreshold = 45` and
     `DefaultPostCommitStallHardThreshold = 60`.
   - `updateNoChangeWatchdogLocked` returns immediately while `handoffDraining` is
     true so handoff checkpoints never increment the no-change streak.
   - `noChangeWatchdogReportLocked` considers both consecutive no-change checkpoints
     and `CallsSinceLastMutation`; hard thresholds win over soft thresholds and
     warnings retain the existing no-change wording while adding explicit
     post-commit stall wording when driven by call count.
   - `checkpointAcceptedPayload` includes `"calls_since_last_mutation"` whenever it
     is greater than zero.

6. **Runner wiring**
   - `WorkSessionConfig` propagates `WorkspaceProbe`, `ReadOnlyCallCap`, and the
     post-commit stall thresholds into `GateControllerConfig`; QC/arbitrator configs
     accept an optional read-only `WorkspaceProbe` and guarantee a read-only gate
     context from the phase itself, independent of optional event role labels or
     `BaseSession.PermissionMode`, while duplicate-read checks remain active.
   - `prepareQCNegotiation` guarantees an inherently read-only gate context with a
     `qc-negotiation` session-role fallback and `PermissionMode: read_only`, while
     retaining same-snapshot duplicate-read checks through the assembled hooks.
   - `assembleSessionConfig` binds both `PostToolUseHook` and
     `PostToolUseContextHook` to the gate controller.
   - `openWorkPhaseSession` installs the event relay before seeding the workspace
     baseline so initial probe warnings reach `WorkSessionConfig.OnEvent`.

7. **Boundaries and non-goals**
   - Do not implement 80% watermark handoff, fact ledger, or compaction reinjection
     (slice 222/223).
   - `nib/session` production files must never import `os/exec`, `sofa/internal/...`,
     `hcl`, `cty`, or `golden`, and must never contain the standalone string literal
     `"git"`.
   - Tests must not depend on external processes, network, or containers.

## Acceptance Criteria

1. `TestGateController_PostCommitStall93ShellCallsBlockedAndWarned` reproduces the
   post-commit read-only spin: after progress, rotating read-only shell calls emit
   `[HARNESS BUDGET]` starting at 25, are hard-denied at 36, and post-commit soft
   (>=45) / hard (>=60) stall warnings appear precisely from `CallsSinceLastMutation`.
2. `TestGateController_ContinuousMarkdownOrArtifactEditsZeroFalsePositive` runs a
   pure document/artifact task for 80 steps with periodic physical fingerprint
   changes and observes zero denials and zero stall warnings.
3. `TestGateController_PendingAdvisorySingleShotAcrossConcurrentPreToolUse` verifies
   that with `SupportsPostToolContext=false`, exactly one of four concurrent
   allowed `PreToolUse` calls receives a queued advisory, and a subsequent denied
   `PreToolUse` receives it in `DenyReason` without loss.
4. `TestGateController_HostReadOnlyToolConsumesReadBucket` verifies read-only host
   tools share the 35-call cap and three-read duplicate lock, while protocol host
   tools remain unblocked at zero tokens.
5. Existing `nib/session` and `internal/session` tests remain green, including
   `TestProductionFilesNeverInvokeGit`.
6. `go run ./cmd/hookspurity ./nib/...` and `go run ./scripts/check-go-quality.go`
   pass with all production functions within `funlen <= 80` and `gocognit <= 30`.

## Out of Scope

- Watermark handoff rotation, fact ledgers, and passive compaction reinjection.
- Git/process-backed workspace probing (provided by the host runner in slice 225).
- Any mutation outside `nib/session/**` and this spec directory.

## QC Round 2 Rework Requirements

- Event-first settlements must be distinguished from the definitive
  `PostToolUse` report. When `SupportsPostToolContext=true`, an advisory
  generated by the synthetic event fallback must remain pending until it can be
  delivered exactly once in the definitive `PostToolUseAck`; if no definitive
  report arrives, the next `PreToolUse` allow context or denial reason must
  deliver it. Bucket and duplicate-read settlement must still occur once.
- A provisional verifier refill awarded by an event-first success must be
  reconciled against the definitive report. A definitive failure on the same
  unchanged snapshot must remove that attempt's refill, leave the
  successful-verifier credit unconsumed, and apply exactly one normal
  no-progress charge (zero tokens and incremented stalled-call count when the
  bucket was exhausted). Later physical progress that changes the workspace
  digest must not be undone.

## QC Round 3 Rework Requirements

- Turn cleanup must transfer any undelivered advisories retained in
  `pendingPostCompletions` into `pendingAdvisoryContext` before clearing the
  per-call pending completion map. An event-only completion at the end of a turn
  must therefore deliver its advisory exactly once on the next tool decision,
  while per-call read metadata, reservations, and settlement markers are still
  cleared.
- Reconciling a definitive verifier failure against an event-first provisional
  refill must recompute the post-commit stall advisory from the updated
  `CallsSinceLastMutation` count. Any undelivered provisional stall warning for
  that call must be replaced in both delivery modes: the synchronous
  `PostToolUseAck` and the buffered next-`PreToolUse` advisory.
- Workspace probe samples across both the non-host and host settlement paths
  must be ordered so an older probe completing after a newer mutation cannot
  refill the exhausted bucket, reset the stalled-call counter, or clear
  `SnapshotReadDedup` history without further physical workspace progress.

## QC Round 4 Rework Requirements

- QC negotiation sessions must automatically exempt the Work-only read cap based
  on the phase itself, even when no optional role or permission metadata is
  supplied, while keeping same-snapshot duplicate-read denial active. Exercising
  the assembled `PreToolUseHook` and `PostToolUseContextHook` from
  `prepareQCNegotiation` must allow more than 35 distinct reads and deny the
  third identical read.
- Snapshot resolution must distinguish a missing probe from a known obsolete
  snapshot. A delayed completion whose probe sampled an older, different digest
  must not apply verifier credit, read-bucket charges, stall increments, or
  duplicate-read history to the newer snapshot on either tool channel. A missing
  probe continues to account against the current snapshot, and concurrent
  completions whose older probe matches the current digest must still account.
