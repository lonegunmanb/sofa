# Implementation Plan — Slice 156

**Blueprint**: `docs/stage10/156-worker-runner-duo-review-execution-and-fresh-qc.md`
**Spec**: `spec.md`

## 1. Touch points (blueprint file list only)

| Layer | File | Change |
| --- | --- | --- |
| DTO | `internal/worker/runner/types.go` | `NodeOutcome.ArbitrationDecision *ArbitrationDecisionPayload` and the pure payload fields `TriggerRound`, `RouteReason`, `SplitReason`, `IsOverrideConfirm`, `FailedCriteria`, `QCSummary`, `Expert1`, `Expert2`, `ResultJSON` |
| Host guard | `internal/worker/runner/host_qc.go` | role-parameterized `prepareHostQCWorkspace`, `hostQCWorkspaceDirName`, `containerQCWorkspace.StrictWorkspace`, `captureStrictWorkspace`, `verifyStrict` |
| Arbitration | `internal/worker/runner/arbitration.go` (new) | expert role paths, config resolution, concurrent `runDuoReviewArbitration`, role system prompt, Gatekeeper summary, failed-criteria union, 64 KiB `runWorkspaceGitDiff` / `captureWorkspaceDiff` |
| Runner wiring | `internal/worker/runner/worker_runner.go` | startup expert dirs and mounts, ledger flags, negotiation bypass, Gatekeeper pass capture, trigger/scene routing, pause checkpoint, fresh-QC supersede and prompt override, `qcRoundParams.PromptOverride` |
| Tests | `internal/worker/runner/arbitration_test.go` (new), `arbitration_internal_test.go` (new) | blueprint TDD cases 1–8 plus role naming, strict guard, diff cap and failed-criteria union |

No other file is modified. `internal/actor/*`, `web/*`, `MergeActor`, `ProcessRegistryActor`,
`MCPEventJournalActor` and `wontonsched` are untouched.

## 2. Frozen behavior details

- Arbitration only observes a fully passing Gatekeeper batch; a failure vetoes it.
- Expert sessions are read-only (`ReadOnlyWorkspace`, `ReadOnlyArtifacts`), use the role-specific
  store/tools/skills/tool-IPC directories and the expert role plugin port from slice 155.
- Container guard capture/verify and process reaping surround `errgroup.Wait`, never run inside a
  per-expert goroutine.
- Host experts each receive a fresh shallow clone; clones are never shared with QC or Work.
- The scene switch persists the ledger before pausing and returns the payload; a persistence
  failure fails the node rather than returning a non-durable pause.
- Fresh QC uses `PromptOverride`; the ordinary round prompt builder is untouched.
- Diff capture is evidence, not a gate: an unreadable diff yields an empty diff and the prompt
  still asks the auditor to inspect the workspace/`git diff` itself.

## 3. Red → Green evidence

Red tests were authored first in `arbitration_test.go`:

1. `TestWorkerRunnerDuoReviewGatekeeperVetoSkipsExperts`
2. `TestWorkerRunnerDuoReviewDisablesNegotiation`
3. `TestWorkerRunnerDuoReviewPassOverridePublishes`
4. `TestWorkerRunnerDuoReviewOverrideRequiresHumanPauses`
5. `TestWorkerRunnerDuoReviewProceedE3AndFreshQC`
6. `TestWorkerRunnerDuoReviewSplitPauses` (`verdict_conflict`, `criteria_mismatch`)
7. `TestWorkerRunnerDuoReviewArbitratesOnlyOnce`
8. `TestWorkerRunnerDuoReviewHostTamperFails`

Internal helpers are covered by `TestHostQCWorkspaceDirNameRoleScoped`,
`TestContainerQCWorkspaceVerifyStrictRejectsWorkspaceWrites`,
`TestRunWorkspaceGitDiffTruncatesAtCap` and `TestUnionFailedCriteriaStableAndDeduplicated`.

Both experts block on a barrier in every arbitration test, so the suite proves real concurrency
rather than sequential launches. The runner tests use the host sandbox seam, while the strict guard
and truncation tests exercise the container snapshot and real Git diff code paths directly.

## 4. Risks and mitigations

- **Concurrent map write**: expert opinions are stored in two indexed slots, verified with
  `go test -race`.
- **Shared Git index race**: all guard work is outside `errgroup.Wait`.
- **Orphan SIGKILL**: `reapNodeContainerProcesses` runs once after both experts finish.
- **Stale blocker deadlock**: `SupersedeAllOpenIssues` runs and is persisted before the fresh QC
  session opens.
- **Double arbitration on resume**: both once-only flags come from the persisted ledger.
- **No-arbitrator regression**: every new path is gated on `duo != nil`; the targeted and full
  existing runner suites stay green.
