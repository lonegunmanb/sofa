# Tasks: `container_nesting` Trusted-Repo Dual-Directory Isolation, Work Image-Store Lifecycle & End-to-End Wiring (`044-container-nesting-trusted-repo-and-runner`)

**Input**: `specs/044-container-nesting-trusted-repo-and-runner/spec.md`, `plan.md`
**Blueprint**: `docs/stage5/044-container-nesting-trusted-repo-and-runner.md`

> **TDD rule (AGENTS.md §4).** Every story lists its failing test tasks **before** its implementation tasks. Each
> test is run first and its exact failure output is recorded in `summary.md` before the implementation is written.

## Phase 0: Spec-first artifacts

- [x] T000 Author `spec.md`, `plan.md`, `tasks.md` (this file) before any production or test code.

## Phase 1: US2 — `internal/git` full-history isolated clone + exact worktree mirror

### Tests first (Red)

- [x] T101 [US2] `TestSyncWorktreeFilesMirrorsDeletionsAndRejectsEscapingSymlink` in
  `internal/git/isolated_workspace_test.go` (pure filesystem, `t.TempDir()`, no git): copies new + modified files,
  preserves the executable bit (skipped on Windows), deletes a file present only in the destination, deletes a
  directory present only in the destination, leaves top-level `.git` and `.sofa` untouched, and returns an error
  mentioning the offending link when a symlink resolves outside the source worktree. Run and capture the Red output
  (undefined `CLIAdapter.SyncWorktreeFiles`).
- [x] T102 [US2] `TestCloneLocalIsolatedProducesIndependentObjects` in `internal/git/isolated_workspace_test.go`:
  seeds a local repository with `git init` + commits in `t.TempDir()`, clones with `CloneLocalIsolated`, asserts the
  destination is not shallow, that the full `BaseSHA..HEAD` log is present, then rewrites a pack file inside the
  destination and asserts the source repository's objects are byte-identical. `t.Skip` with an explicit reason when
  `git` is not on `PATH`. Run and capture the Red output.
- [x] T103 [US2] `TestFastForwardWorktreeAndResetHardClean` in `internal/git/isolated_workspace_test.go`: after a new
  commit in the source repo, `FastForwardWorktree(dst, src)` advances `dst` and `StatusPaths(dst)` is empty;
  `ResetHardClean` drops an untracked file. Run and capture the Red output.

### Implementation

- [x] T111 Implement `internal/git/isolated_workspace.go`: `CloneLocalIsolated`, `SyncWorktreeFiles`,
  `FastForwardWorktree`, `ResetHardClean` plus the `os.Root`-based tree walk. Reuse `fileURLForPath`,
  `ensureContained`, `isolatedRepoInitCommands`; never `--depth`.
- [x] T112 Re-run T101–T103 until green.

## Phase 2: US6 + US1 + US3 + US4 — `phaseWorkspace` / trusted-repo lifecycle

### Tests first (Red)

- [x] T201 [US6] `TestRunnerNestingDisabledKeepsSingleWorkspaceNoVolumeAndNoClone` in
  `internal/worker/runner/runner_test.go`: a nesting-free run launches exactly one WorkspaceDir, never calls
  `CreateVolume`/`RemoveVolume`, never creates `trusted-repo`/`work-workspace`, and every captured
  `SessionLaunchRequest.NestingStorageVolume` is empty. Run and capture the Red output.
- [x] T202 [US1] `TestRunnerTrustedRepoSurvivesCorruptedWorkGitAndBlocksUnauthorizedWrites` in
  `internal/worker/runner/runner_test.go`: the Work turn deletes `work-workspace/.git` and writes a path outside
  `writable_paths`; assert the trusted repo HEAD/file contents are unchanged, the node fails with an
  unauthorized-paths failure, and `work-workspace` is rebuilt with a usable `.git`. Run and capture the Red output.
- [x] T203 [US4] `TestRunnerQCRoundWritesDoNotAffectTrustedRepoOrPublishedSHA` in
  `internal/worker/runner/runner_test.go`: the QC session writes into its round clone; the published SHA equals the
  Work-only commit, the trusted repo is untouched, and the round clone directory is gone after the round. Run and
  capture the Red output.
- [x] T204 [US1] `TestRunnerWorkWorkspaceFastForwardKeepsCleanStatus` in
  `internal/worker/runner/runner_test.go`: after a periodic checkpoint the work workspace has clean status and its log
  still contains `BaseSHA..HEAD`. Run and capture the Red output.
- [x] T205 [US1] `TestRunnerSyncsWorktreeIntoTrustedBeforeEveryVerdict` in
  `internal/worker/runner/nesting_workspace_test.go`: the work tree is mirrored into the trusted repo before every
  verdict, every `StatusPaths`/`RevertPaths` call targets the trusted repo, the work workspace is cloned exactly once,
  and the trusted repo is never handed to a container. Run and capture the Red output.

  > **Rename (as built).** The blueprint task named this `TestPhaseWorkspaceNestingCopiesWorktreeBeforeVerdicts`. The
  > as-built router is `nestingWorkspace` on `*WorkerRunner` (no long-lived `phaseWorkspace` struct survives in
  > `Run`), and helpers living in `package runner` cannot be exercised from `package runner_test`, so the test asserts
  > the same invariant through the public `Run` entry point.

### Implementation

- [x] T211 Implement `internal/worker/runner/nesting_workspace.go`: `nestingRepoGit`, `nestingRepoGitFor`,
  `nestingWorkspace` (`newNestingWorkspace`, `WorkDir`, `LedgerDir`, `SyncWorktree`, `Refresh`, `Rebuild`,
  `ResetToTrusted`, `PrepareQCRound`), `qcWorkspace` (`Dir`, `Close`) and `nestingVolumeName`.
- [x] T212 Route every `workspaceDir` call site in `WorkerRunner.Run` through `nestingWorkspace`; seed `trusted-repo`
  as the ledger when nesting is active; pass `qc-workspace-r<n>` to `RunGatekeepers` and the read-only QC session.
  The verdict router is a `saveCheckpoint` closure (sync → forbidden revert → `SaveCheckpoint` → refresh) plus the new
  `workAttemptParams.VerdictDir` / `SyncVerdictState` fields consumed by `workerControlHooks`.
- [x] T213 Re-run T201–T205 until green.

## Phase 3: US5 — Work image-store volume lifecycle + request plumbing

### Tests first (Red)

- [x] T301 [US5] `TestRunnerWorkReworkReusesSameNestingStorageVolume`: two Work attempts carry the same non-empty
  volume and every `GatekeeperRunSpec.NestingStorageVolume` is `""`.
- [x] T302 [US5] `TestRunnerQCSessionsAlwaysHaveEmptyNestingStorageVolume`: every QC `SessionLaunchRequest` carries
  `""` even though the QC sandbox declares `container_nesting`.
- [x] T303 [US5] `TestRunnerRemovesWorkStoreVolumeExactlyOnce`: success and failure paths each call `RemoveVolume`
  exactly once with the exact created name.
- [x] T304 [US5] `TestSessionLaunchRequestCarriesNestingStorageVolume` and
  `TestSessionMountLayoutForOverridesCallerMountFields` in `internal/worker/runner/nesting_launch_layout_test.go`:
  `sessionMountLayoutFor` (used by `ContainerSessionLauncher.Launch`) forwards `req.NestingStorageVolume` into
  `layout.NestingStorageVolume` and still owns the derived mount fields.
- [x] T305 [US5] `TestRunnerNestingWithoutVolumeManagerFailsClosed`: an engine without `VolumeManager` produces the
  explicit unsupported error.
- [x] Run T301–T305 and capture the Red output (missing field / missing calls).

### Implementation

- [x] T311 Add `NestingStorageVolume string` to `SessionLaunchRequest` and populate
  `layout.NestingStorageVolume` inside `sessionMountLayoutFor`, which `ContainerSessionLauncher.Launch` calls.
- [x] T312 Create `sofa-work-store-<shortID>` through the narrow `sandboxruntime.VolumeManager` assertion when
  `workSandbox.ContainerNesting != nil`; pass it to every Work attempt; register the exactly-once `RemoveVolume`
  defer with a 10s background timeout.
- [x] T313 Re-run T301–T305 until green.

## Phase 4: Daemon propagation

### Test first (Red)

- [x] T401 `TestDaemonPropagatesContainerNestingToNodeRequest` in `internal/worker/daemon/daemon_test.go`: the
  `NodeExecutionRequest` produced from `StartNodeRequest` carries the JSON-decoded `ContainerNesting` for both the
  Work and QC sandbox with no dropped fields. Run and capture the Red output.

### Implementation

- [x] T411 Fix any forwarding gap the test exposes (expected: none beyond `NestingStorageVolume` plumbing, because the
  daemon copies the whole `Sandboxes` map); re-run T401 until green. **Outcome: no production change was required** —
  the test passed on first run, so it stands as a regression guard against future field-dropping (disclosed in
  `summary.md`).

## Phase 5: Tier 2 integration

- [x] T501 `TestCloneLocalIsolatedPreservesFullHistoryAndNoHardlinks` in `internal/git/cli_integration_test.go`
  (`//go:build integration`): full `git log --oneline base..HEAD`, no `.git/shallow`, independent inode/pack.
- [x] T502 `TestWorkerRunnerContainerNestingEndToEnd` in `internal/worker/runner/runner_integration_test.go`
  (`//go:build integration`): `container_nesting {}` enabled; Worker runs
  `podman run --rm -v /workspace:/app:ro alpine/git:latest …` successfully, Gatekeeper and read-only QC each run in their
  own clean Sidecar, a clean branch commit is produced, and zero leftover containers/named volumes remain after exit.
  `t.Skip` with a precise reason when `podman` is unavailable.

## Phase 6: Verification gates + summary

- [x] T601 `gofmt -l .` (must print nothing)
- [x] T602 `go vet ./...`
- [x] T603 `go vet -tags integration ./...`
- [x] T604 `go test ./... -count=1`
- [x] T605 `go test ./internal/git/ ./internal/worker/runner/ ./internal/worker/daemon/ -count=1`
- [x] T606 Write `specs/044-*/summary.md` with the TDD evidence table, gate output, integration results and SKIP
  reasons.

## Phase 7: QC remediation (verdict "revise", 13 findings)

Each item below started from a failing test or a documented reproduction, then was fixed surgically.
No assertion was relaxed; no safety gate was weakened.

- [x] T701 [QC-001] Assert `sandboxruntime.VolumeManager` on `*sandboxruntime.DispatchEngine` via forwarding
  `CreateVolume`/`RemoveVolume` (do not widen `sandboxruntime.Engine`). Tests
  `dispatch_volume_test.go`: `TestDispatchEngineImplementsVolumeManager`,
  `TestDispatchEngineRoutesVolumeLifecycleToContainerEngine`, `TestDispatchEngineCreateVolumeRejectsInvalidName`.
- [x] T702 [QC-002] `SyncWorktreeFiles` reconciles destination entry types without following destination symlinks
  (`reconcileDestinationEntry`, `destEntryKind`). Regression:
  `TestSyncWorktreeFilesPreservesTrustedGitThroughTrackedAlias` (integration) — a tracked `alias -> .git` can no longer
  overwrite trusted `.git/HEAD`.
- [x] T703 [QC-003] Handle file↔dir↔symlink transitions in both directions.
  Regression: `TestSyncWorktreeFilesMirrorsEntryTypeTransitions` (integration).
- [x] T704 [QC-004] `ResetToTrusted` resets the trusted repo to the last trusted commit, then `Refresh`es Work from it
  (with `Rebuild` fallback) instead of trusting `work-workspace/.git`'s own HEAD.
- [x] T705 [QC-005] `handoffRecover` + `rollbackUnauthorizedState` apply the same two-tree recovery to
  `sofa_checkpoint`/`sofa_complete_work` rejection, post-freeze, error and escalation paths.
  Tests: `TestRunnerHandoffRejectionRollsBackBothTrees`, `TestRunnerHandoffRejectionKeepsSingleWorkspaceSemantics`
  (unit) and `TestWorkerRunnerNestingHandoffRejectionRevertsBothTreesIntegration` (real Git).
- [x] T706 [QC-006] Host Work bookkeeping roots (`.sofa/artifacts`, `.sofa/imports`) follow `work-workspace` when
  nesting is activated by either sandbox.
- [x] T707 [QC-007] `prepareNestedHostQCWorkspace` gives nesting-enabled host QC the full-history `CloneLocalIsolated`
  path; the shallow snapshot remains exclusive to nesting-disabled host QC.
- [x] T708 [QC-008] `Run` uses named returns so `RemoveVolume` failures are always joined into the returned error, with
  or without an event callback.
- [x] T709 [QC-009] `CloneLocalIsolated` removes a destination it created when verification fails, joining errors, and
  leaves a pre-existing caller directory untouched. Tests: `TestCloneLocalIsolatedRemovesRejectedClone`,
  `TestCloneLocalIsolatedLeavesCallerDirectoryOnRejection`.
- [x] T710 [QC-010] Probe configuration travels through `OpenSessionRequest.harness_env`, supports per-phase
  (`work`/`qc`) commands, captures Work output to a published path, uses a git-capable nested image, and gates
  gatekeeper/QC on real nested calls plus image-store isolation. Channel proof (executes without podman):
  `TestWorkerRunnerHostNestedProbeReceivesSessionEnvIntegration`.
- [x] T711 [QC-011] Real-Git integration tests replace recording-only isolation assertions:
  `TestWorkerRunnerNestingCheckpointPublishesFromTrustedRepoIntegration`,
  `TestWorkerRunnerNestingCorruptedWorkGitSurvivesIntegration`,
  `TestWorkerRunnerNestingHandoffRejectionRevertsBothTreesIntegration`,
  `TestWorkerRunnerNestingQCRoundIsFullHistoryCloneIntegration`. Mutation-verified (`handoffRecover = nil` fails).
- [x] T712 [QC-012] Move every real-Git test out of the default suite into
  `internal/git/isolated_workspace_integration_test.go` (`//go:build integration`); Tier 1 keeps only the pure
  filesystem mirror test.
- [x] T713 [QC-013] Reconcile `summary.md` and `/.sofa/artifacts/summary.md` with delivered behaviour: contained
  absolute symlinks are rebased (not rejected), `ResetHardClean`/`FastForwardWorktree` use `clean -fd` (not `-fdx`),
  `contracts/isolated-workspace.md` is listed, orchestration evidence is separated from real filesystem/Git evidence.
- [x] T714 Discovery fix (not in the QC list): isolated clones never inherit `.git/info/exclude`, so `clean -fd` deleted
  `work-workspace/.sofa/artifacts`. Added `EnsureSofaExclude` after every clone; `fakeGitAdapter` records
  `excludeDirs`.
- [x] T715 [QC-014] Never discard the disposable QC round workspace cleanup error. `closeQCRoundWS` now wraps a
  failed `qcWorkspace.Close()` as `remove QC round workspace %q`, emits `EventSessionWarning` when `OnEvent` is set,
  and accumulates into a deferred join on the named `runErr` (which the daemon reports as `err_message`), so the
  failure survives every `return`. Pinned by `TestRunnerQCRoundCleanupFailureIsReported` (Red:
  `An error is expected but got nil.`), `TestRunnerQCRoundCleanupFailureSurfacesWithoutEventCallback` and
  `TestRunnerQCRoundCleanupSuccessIsSilent`; the seam `removeQCWorkspaceDir` is exposed to the external test package
  through `export_test.go` because the removal always succeeds as root, so a failing cleanup must be injected.

## Test Matrix (explicit)

| # | Test | Tier | File | Story |
| --- | --- | --- | --- | --- |
| 1 | `TestRunnerNestingDisabledKeepsSingleWorkspaceNoVolumeAndNoClone` | 1 | `runner_test.go` | US6 |
| 2 | `TestRunnerWorkReworkReusesSameNestingStorageVolume` | 1 | `runner_test.go` | US5 |
| 3 | `TestRunnerQCSessionsAlwaysHaveEmptyNestingStorageVolume` | 1 | `runner_test.go` | US5 |
| 4 | `TestRunnerRemovesWorkStoreVolumeExactlyOnce` | 1 | `runner_test.go` | US5 |
| 5 | `TestRunnerTrustedRepoSurvivesCorruptedWorkGitAndBlocksUnauthorizedWrites` | 1 | `runner_test.go` | US1/US3 |
| 6 | `TestRunnerQCRoundWritesDoNotAffectTrustedRepoOrPublishedSHA` | 1 | `runner_test.go` | US4 |
| 7 | `TestRunnerWorkWorkspaceFastForwardKeepsCleanStatus` | 1 | `runner_test.go` | US1 |
| 8 | `TestSessionLaunchRequestCarriesNestingStorageVolume` | 1 | `nesting_launch_layout_test.go` | US5 |
| 9 | `TestSyncWorktreeFilesMirrorsDeletionsAndRejectsEscapingSymlink` | 1 | `isolated_workspace_test.go` | US2 |
| 10 | `TestCloneLocalIsolatedProducesIndependentObjects` | 2 (moved by QC-012) | `internal/git/isolated_workspace_integration_test.go` | US2 |
| 11 | `TestRunnerSyncsWorktreeIntoTrustedBeforeEveryVerdict` | 1 | `nesting_workspace_test.go` | US1 |
| 12 | `TestRunnerNestingWithoutVolumeManagerFailsClosed` | 1 | `runner_test.go` | US5 |
| 13 | `TestDaemonPropagatesContainerNestingToNodeRequest` | 1 | `daemon_test.go` | US5 |
| 14 | `TestCloneLocalIsolatedPreservesFullHistoryAndNoHardlinks` | 2 | `cli_integration_test.go` | US2 |
| 15 | `TestWorkerRunnerContainerNestingEndToEnd` | 2 | `runner_integration_test.go` | US1–US5 |
| 16 | `TestRunnerSyncsWorktreeIntoTrustedBeforeEveryVerdict` (added) | 1 | `nesting_workspace_test.go` | US1 |
| 17 | `TestSessionMountLayoutForOverridesCallerMountFields` (added) | 1 | `nesting_launch_layout_test.go` | US5 |
| 18 | `TestFastForwardWorktreeAndResetHardClean` (added) | 2 (moved by QC-012) | `internal/git/isolated_workspace_integration_test.go` | US2 |

### QC remediation test matrix

| # | Test | Tier | File | Finding |
| --- | --- | --- | --- | --- |
| 19 | `TestDispatchEngineImplementsVolumeManager` | 1 | `dispatch_volume_test.go` | QC-001 |
| 20 | `TestDispatchEngineRoutesVolumeLifecycleToContainerEngine` | 1 | `dispatch_volume_test.go` | QC-001 |
| 21 | `TestDispatchEngineCreateVolumeRejectsInvalidName` | 1 | `dispatch_volume_test.go` | QC-001 |
| 22 | `TestSyncWorktreeFilesPreservesTrustedGitThroughTrackedAlias` | 2 | `internal/git/isolated_workspace_integration_test.go` | QC-002 |
| 23 | `TestSyncWorktreeFilesMirrorsEntryTypeTransitions` | 2 | `internal/git/isolated_workspace_integration_test.go` | QC-003 |
| 24 | `TestCloneLocalIsolatedRemovesRejectedClone` | 2 | `internal/git/isolated_workspace_integration_test.go` | QC-009 |
| 25 | `TestCloneLocalIsolatedLeavesCallerDirectoryOnRejection` | 2 | `internal/git/isolated_workspace_integration_test.go` | QC-009 |
| 26 | `TestCloneLocalIsolatedProducesIndependentObjects` | 2 (moved from Tier 1) | `internal/git/isolated_workspace_integration_test.go` | QC-012 |
| 27 | `TestFastForwardWorktreeAndResetHardClean` | 2 (moved from Tier 1) | `internal/git/isolated_workspace_integration_test.go` | QC-012 |
| 28 | `TestRunnerHandoffRejectionRollsBackBothTrees` | 1 | `nesting_workspace_test.go` | QC-005 |
| 29 | `TestRunnerHandoffRejectionKeepsSingleWorkspaceSemantics` | 1 | `nesting_workspace_test.go` | QC-005 |
| 30 | `TestWorkerRunnerNestingCheckpointPublishesFromTrustedRepoIntegration` | 2 | `nesting_workspace_integration_test.go` | QC-011 |
| 31 | `TestWorkerRunnerNestingCorruptedWorkGitSurvivesIntegration` | 2 | `nesting_workspace_integration_test.go` | QC-004/QC-011 |
| 32 | `TestWorkerRunnerNestingHandoffRejectionRevertsBothTreesIntegration` | 2 | `nesting_workspace_integration_test.go` | QC-005/QC-011 |
| 33 | `TestWorkerRunnerNestingQCRoundIsFullHistoryCloneIntegration` | 2 | `nesting_workspace_integration_test.go` | QC-007/QC-011 |
| 34 | `TestWorkerRunnerHostNestedProbeReceivesSessionEnvIntegration` | 2 (runs without podman) | `runner_integration_test.go` | QC-010 |
| 35 | `TestWorkerRunnerContainerNestingEndToEnd` | 2 (SKIP: no podman) | `runner_integration_test.go` | QC-010 |
| 36 | `TestRunnerQCRoundCleanupFailureIsReported` | 1 | `nesting_workspace_test.go` | QC-014 |
| 37 | `TestRunnerQCRoundCleanupFailureSurfacesWithoutEventCallback` | 1 | `nesting_workspace_test.go` | QC-014 |
| 38 | `TestRunnerQCRoundCleanupSuccessIsSilent` | 1 | `nesting_workspace_test.go` | QC-014 |
