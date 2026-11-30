# Summary: `044-container-nesting-trusted-repo-and-runner`

**Slice**: FINAL Stage 5 slice — `container_nesting` trusted-repo dual-directory isolation, Work image-store
volume lifecycle, and end-to-end wiring.
**Blueprint**: `docs/stage5/044-container-nesting-trusted-repo-and-runner.md`.
**Prerequisites**: `042` (schema + prompt) and `043` (sidecar engine) merged on `main` — **neither was modified**.
**Revision**: rewritten after a QC "revise" verdict; §8 maps every finding to its resolution, and §4/§6 separate
*orchestration* evidence from *real filesystem/Git* evidence.

---

## 1. Scope delivered

### 1.1 `internal/git` — full-history isolated clone + exact worktree mirror (blueprint §3.1)

`internal/git/isolated_workspace.go` (new) adds four `*CLIAdapter` methods, declared on the narrow `nestingRepoGit`
interface the runner asserts (the `git.Adapter` interface is unchanged):

| Method | Actual behaviour |
| --- | --- |
| `CloneLocalIsolated(ctx, srcRepoDir, dstDir) error` | `git clone --no-local --no-hardlinks <fileURL> <dst>`, then `isolatedRepoInitCommands()` (incl. `core.autocrlf=false`). Full current-branch history — **never** `--depth`. Fails closed when the clone is shallow, borrows objects via `.git/objects/info/alternates`, or shares an object inode/pack with the source (`os.SameFile`). On failure the destination **this call created** is removed and the verification/cleanup errors are joined; a pre-existing caller directory is left untouched. |
| `SyncWorktreeFiles(ctx, srcWorktree, dstWorktree) error` | Mirrors added/modified regular files and their executable bits, deletes destination-only files/dirs (children before parents), skips top-level `.git` and `.sofa`. Destination entries are reconciled by type **without ever following a destination symlink**, so a tracked `alias -> .git` cannot be used to write into trusted metadata. Symlinks whose target resolves outside the worktree (or does not resolve) are rejected with a clear error; a **contained absolute** target is accepted and rebased to a relative link so the mirror stays portable. |
| `FastForwardWorktree(ctx, repoDir, srcRepoDir) error` | `git fetch --no-tags <fileURL> HEAD` → `reset --hard FETCH_HEAD` → `clean -fd`. |
| `ResetHardClean(ctx, repoDir) error` | `reset --hard` + `clean -fd` (deliberately **not** `-fdx`: ignored state such as `.sofa` must survive unless the caller excludes it explicitly). |

Containment reuses the `os.Root` / `ensureContained` pattern from `SyncWorktreeChanges` (dual `os.OpenRoot` for source
and destination); `fileURLForPath` builds the URL so Windows yields `file:///D:/...`. `git.Adapter`,
`CloneShallowSnapshot` and `SyncWorktreeChanges` are untouched.

### 1.2 `internal/worker/runner/nesting_workspace.go` (new) — trusted-repo lifecycle (§3.2/§3.3)

- `nestingRepoGit` is a narrow optional interface (`CloneLocalIsolated`, `SyncWorktreeFiles`, `FastForwardWorktree`,
  `ResetHardClean`, `EnsureSofaExclude`), asserted from `git.Adapter` by `nestingRepoGitFor`, which fails closed with
  `git adapter %T cannot create the isolated trusted repo required by container_nesting`.
- `nestingWorkspace` owns the dual directory layout for one attempt:
  - `trusted-repo` (`ledgerDir`) — host-only, seeded from the remote checkout, **never mounted into any container**, and
    the only source of every security verdict and every commit;
  - `work-workspace` (`workDir`) — a `CloneLocalIsolated` of the trusted repo, mounted as `/workspace` for Work and
    shared with the 043 sidecar (privileged inner containers may corrupt it).
- `SyncWorktree` mirrors work → trusted before a verdict runs. `Refresh` fast-forwards the work copy through
  `FastForwardWorktree` and calls `Rebuild` (delete + re-clone) on **any** failure.
- `ResetToTrusted` hard-resets the **trusted repo** to the last trusted commit and then calls `Refresh`, so Work is
  rebuilt from the trusted repo instead of trusting its own possibly-rewritten `HEAD`; a damaged or divergent
  `work-workspace` is re-cloned by `Rebuild`. This matches blueprint §1.2 ("hard-reset BOTH directories").
- `PrepareQCRound(ctx, round)` produces `<execRoot>/qc-workspace-r<n>` as a **full-history** `CloneLocalIsolated` of the
  trusted repo plus `SyncWorktreeFiles` of the uncommitted Work deltas; `qcWorkspace.Close()` removes it at round end.
- `EnsureSofaExclude` runs after **every** isolated clone. This fixes a real defect found while writing the integration
  tests: `git clone` does not copy `.git/info/exclude`, so `git clean -fd` in `FastForwardWorktree` / `ResetHardClean`
  deleted `work-workspace/.sofa/artifacts` (the artifact the runner had just validated).
- `nestingVolumeName(req)` derives `sofa-work-store-<12 hex>` from `sha256(RunID\0NodeAddr\0Epoch)` so rework rounds
  converge on one node-level volume name.
- Every method is nil-safe, so non-nesting code paths need no `if nesting != nil` guards at call sites.

### 1.3 `internal/worker/runner/worker_runner.go` — routing, handoff recovery, volume lifecycle (§3.2/§3.4)

- Activation: `workSandbox.ContainerNesting != nil || qcSandbox.ContainerNesting != nil`.
- **Inactive**: the existing single `<execRoot>/workspace` path is used for every phase — no clone, no mirror, no
  volume, identical git calls and ordering (proved by
  `TestRunnerNestingDisabledKeepsSingleWorkspaceNoVolumeAndNoClone`).
- **Active**: `workspaceDir` *becomes* `<execRoot>/trusted-repo`, so `PrepareWorkspace` / `RecoverLatestAligned` /
  `ensureHostWorkspaceExclude` seeding is reused and `<execRoot>/workspace` is never created.
- A single `saveCheckpoint` closure is the ONLY checkpoint path (periodic, tool checkpoints, pause, escalation, final):
  `SyncWorktree` → unauthorized-path scan on the trusted repo → `SaveCheckpoint` → `Refresh`. Publishing therefore
  always happens on the trusted repo.
- **Handoff rejection (QC-005)**: `workAttemptParams` gains `VerdictDir` and `SyncVerdictState`; the runner passes
  `handoffRecover`, so a `sofa_checkpoint` / `sofa_complete_work` rejection caused by unauthorized paths immediately
  hard-resets **both** trees through `ResetToTrusted` instead of only returning an issue list. The post-freeze (Step 2b)
  and error/escalation paths call the same `rollbackUnauthorizedState` helper, so every recovery path is identical.
- **QC rounds**: gatekeepers and the read-only QC session consume `qc-workspace-r<n>`; the round directory is removed
  when the round ends, and `GatekeeperRunSpec.NestingStorageVolume` is written as `""` at the call site.
- **QC round cleanup (QC-014)**: `closeQCRoundWS` no longer discards `qcWorkspace.Close()`. A failed removal is wrapped
  as `remove QC round workspace %q`, emitted as `EventSessionWarning`, and joined into the named `runErr` by a `defer`
  that runs after every `return`, so it reaches the daemon's `err_message` even with no event observer. The
  already-decided node status is not rewritten (same policy as the QC-008 volume cleanup).
- **Host QC (QC-007)**: `host_qc.go` gained `prepareNestedHostQCWorkspace` / `finishHostQCWorkspace`, so a nesting-enabled
  container Work followed by host QC takes the full-history isolated clone path (never `--depth=1`) while keeping host
  QC's state copying and tamper snapshots. `prepareHostQCWorkspace` (shallow) is used only when nesting is inactive.
- **Host Work + nesting QC (QC-006)**: the host session's `.sofa/artifacts` and `.sofa/imports` roots follow
  `<execRoot>/work-workspace` when nesting is active, so the advertised relative paths the prompts use exist and get
  validated/published.
- **Volume lifecycle (QC-001/QC-008)**: `sandboxruntime.VolumeManager` is asserted (fail-closed with
  `sandbox engine %T cannot own the named volume required by container_nesting`) and is now satisfied by
  `*runtime.DispatchEngine` (§1.4). `Run` uses named return values so a `RemoveVolume` failure under
  `context.WithTimeout(context.Background(), 10*time.Second)` is always joined into the returned error — success,
  failure, timeout, cancellation and interrupt each remove the volume exactly once and never swallow the error.

### 1.4 `internal/sandbox/runtime/dispatch.go` — production volume forwarding (QC-001)

`DispatchEngine` (the engine both CLI entry points inject) now implements `VolumeManager` by forwarding
`CreateVolume`/`RemoveVolume` to its container engine, with `var _ VolumeManager = (*DispatchEngine)(nil)`. The
`sandboxruntime.Engine` interface was **not** widened.

### 1.5 `internal/worker/runner/types.go` — request plumbing

`SessionLaunchRequest.NestingStorageVolume string`; `ContainerSessionLauncher.Launch` assembles its layout through
`sessionMountLayoutFor`, which forwards `NestingStorageVolume` into `layout.NestingStorageVolume` so 043's sidecar path
receives it. QC requests always carry `""`.

### 1.6 `internal/worker/daemon`

No production change needed: the daemon forwards the whole `Sandboxes` map (with `ContainerNestingSpec` JSON tags) and
the new request field, so nothing is dropped on the Dapr wire form. `TestDaemonPropagatesContainerNestingToNodeRequest`
guards that.

### 1.7 Probe wiring (`testdata/scriptedplugin`, test-only)

The `container_nesting` end-to-end probe reads its configuration from `OpenSessionRequest.harness_env` (the per-session
gRPC channel) instead of `os.Getenv`, which cannot carry per-session config into an already-launched container process.
`SOFA_SCRIPTED_NESTED_COMMAND` is a JSON array (all phases) or an object mapping `work`/`qc` → argv;
`SOFA_SCRIPTED_NESTED_OUTPUT` is a workspace-relative capture path written only during the Work phase, because QC and
gatekeeper rounds must never write to the tree they audit.

### Out of scope — untouched

- `internal/sandbox/runtime` sidecar internals: `BuildRunArgs`, `BuildSidecarRunArgs`, socket/tmp volumes, registry
  mirror, readiness probe (043).
- Prompt injection (`prompt_contract.go`) and HCL schema/validation/`.sofaplan` persistence (042).
- `git.Adapter`, `CloneShallowSnapshot`, `SyncWorktreeChanges`, `sandboxruntime.Engine`.
- Any `golden` capability: no block decoding, `variable`/`locals`, `for_each`/`depends_on`/`precondition`/`dynamic`
  or DAG traversal was re-implemented or intercepted.

---

## 2. Files changed (23 files vs slice base `b411639`)

| File | Status | Purpose |
| --- | --- | --- |
| `internal/git/isolated_workspace.go` | **new** | `CloneLocalIsolated`, `SyncWorktreeFiles`, `FastForwardWorktree`, `ResetHardClean`, `verifyIsolatedObjects`, destination-entry reconciliation |
| `internal/git/isolated_workspace_test.go` | **new** | 1 pure Tier 1 filesystem test (deletions, escaping symlink) |
| `internal/git/isolated_workspace_integration_test.go` | **new** | 6 real-Git Tier 2 tests (independence, full history, alias protection, rejected-clone cleanup, entry-type transitions, fast-forward/reset) |
| `internal/git/cli_integration_test.go` | modified | `+TestCloneLocalIsolatedPreservesFullHistoryAndNoHardlinks` (Tier 2) |
| `internal/worker/runner/nesting_workspace.go` | **new** | Trusted-repo dual-directory router, QC round copies, volume naming |
| `internal/worker/runner/nesting_workspace_test.go` | **new** | Tier 1 orchestration tests (fake git/engine recorders) + 3 QC-014 cleanup-reporting tests |
| `internal/worker/runner/export_test.go` | **new** | Test-only re-export of the QC-workspace removal seam to the external test package |
| `internal/worker/runner/nesting_workspace_integration_test.go` | **new** | 4 real-Git Tier 2 tests using the real `git.CLIAdapter` |
| `internal/worker/runner/nesting_launch_layout_test.go` | **new** | Layout propagation tests (internal package) |
| `internal/worker/runner/host_qc.go` | modified | Nested host-QC full-history clone path |
| `internal/worker/runner/worker_runner.go` | modified | Activation, routing, `saveCheckpoint`, handoff recovery, QC round, volume lifecycle, host `.sofa` roots |
| `internal/worker/runner/types.go` | modified | `SessionLaunchRequest.NestingStorageVolume`, `sessionMountLayoutFor` |
| `internal/worker/runner/runner_test.go` | modified | Fakes extended: nesting git surface, volume recorders, `engineWithoutVolumes`, reset/clone snapshots |
| `internal/worker/runner/runner_integration_test.go` | modified | Rewritten `TestWorkerRunnerContainerNestingEndToEnd` + `TestWorkerRunnerHostNestedProbeReceivesSessionEnvIntegration` (Tier 2) |
| `internal/worker/runner/testdata/scriptedplugin/main.go` | modified | `harness_env`-driven, per-phase nested probe (test-only) |
| `internal/sandbox/runtime/dispatch.go` | modified | `DispatchEngine` implements `VolumeManager` by forwarding |
| `internal/sandbox/runtime/dispatch_volume_test.go` | **new** | 3 forwarding tests |
| `internal/worker/daemon/daemon_test.go` | modified | `+TestDaemonPropagatesContainerNestingToNodeRequest` |
| `specs/044-…/spec.md`, `plan.md`, `tasks.md`, `summary.md` | **new** | Spec-first artifacts |
| `specs/044-…/contracts/isolated-workspace.md` | **new** | Contract for the four isolated-workspace methods |

No `go.mod`/`go.sum` change: **no new third-party dependency**.

---

## 3. New API introduced by 044

```go
// internal/git
func (a *CLIAdapter) CloneLocalIsolated(ctx context.Context, srcRepoDir, dstDir string) error
func (a *CLIAdapter) SyncWorktreeFiles(ctx context.Context, srcWorktree, dstWorktree string) error
func (a *CLIAdapter) FastForwardWorktree(ctx context.Context, repoDir, srcRepoDir string) error
func (a *CLIAdapter) ResetHardClean(ctx context.Context, repoDir string) error

// internal/sandbox/runtime — DispatchEngine now satisfies VolumeManager (Engine is NOT widened)
func (d *DispatchEngine) CreateVolume(ctx context.Context, sandbox sandboxspec.SandboxConfig, name string) error
func (d *DispatchEngine) RemoveVolume(ctx context.Context, sandbox sandboxspec.SandboxConfig, name string) error

// internal/worker/runner (exported)
type SessionLaunchRequest struct {
    // ...
    NestingStorageVolume string // caller-owned named volume for the nested engine image store
}

// internal/worker/runner (unexported, exercised by in-package tests)
// CloneLocalIsolated / SyncWorktreeFiles / FastForwardWorktree / ResetHardClean are new in 044;
// EnsureSofaExclude is the pre-existing Stage-4 helper (internal/git/host_workspace.go), reused as-is.
type nestingRepoGit interface { /* ...those five methods... */ }
type nestingWorkspace struct { /* newNestingWorkspace, WorkDir, LedgerDir, SyncWorktree, Refresh, Rebuild, ResetToTrusted, PrepareQCRound */ }
type qcWorkspace struct { /* Dir, Close */ }
func nestingVolumeName(req NodeExecutionRequest) string
func sessionMountLayoutFor(req SessionLaunchRequest, prepared harnessinstaller.PreparedPlugin) sandboxruntime.SessionMountLayout
func (r *WorkerRunner) prepareNestedHostQCWorkspace(...)   // host QC full-history clone
var removeQCWorkspaceDir = os.RemoveAll                    // QC-014 test seam, re-exported only from export_test.go
```

---

## 4. TDD evidence

### 4.1 Red evidence from the original slice (test first, run, failure captured, then implemented)

| Test | Observed first failure (verbatim) |
| --- | --- |
| `TestSyncWorktreeFilesMirrorsDeletionsAndRejectsEscapingSymlink` | `internal/git/isolated_workspace_test.go:123:29: adapter.SyncWorktreeFiles undefined (type *CLIAdapter has no field or method SyncWorktreeFiles)` → `FAIL github.com/lonegunmanb/sofa/internal/git [build failed]` |
| `TestCloneLocalIsolatedProducesIndependentObjects` | same build-failure block (`CloneLocalIsolated` undefined) |
| `TestFastForwardWorktreeAndResetHardClean` | same build-failure block (`FastForwardWorktree` / `ResetHardClean` undefined) |
| nesting unit tests | `nesting_workspace_test.go:240:23: req.NestingStorageVolume undefined (type ... SessionLaunchRequest has no field or method NestingStorageVolume)`; `:431:36: outcome.PublishedSHA undefined` → `[build failed]` |
| `TestRunnerWorkReworkReusesSameNestingStorageVolume` | `"1" is not greater than or equal to "2"`; earlier `"[]" should have 1 item(s), but has 0` |
| `TestRunnerQCSessionsAlwaysHaveEmptyNestingStorageVolume` | `Should NOT be empty, but was []` |
| `TestRunnerRemovesWorkStoreVolumeExactlyOnce` | `"[]" should have 1 item(s), but has 0` (no `createdVolumes`) |
| `TestRunnerNestingWithoutVolumeManagerFailsClosed` | `An error is expected but got nil` |
| `TestRunnerSyncsWorktreeIntoTrustedBeforeEveryVerdict` | `Should NOT be empty, but was []` (no `syncCalls`) |
| `TestRunnerTrustedRepoSurvivesCorruptedWorkGitAndBlocksUnauthorizedWrites` | `expected: "succeeded" actual: "failed"` → `max protocol attempts exhausted (attempts=11, max=10)` |
| `TestRunnerQCRoundWritesDoNotAffectTrustedRepoOrPublishedSHA` | `index out of range [0]` at `cloneCalls[0]` (root cause: zero QC clones recorded) |
| `TestSessionLaunchRequestCarriesNestingStorageVolume` | `nesting_launch_layout_test.go:27:14: undefined: sessionMountLayoutFor` → `[build failed]`; after extraction without forwarding: `expected: "sofa-work-store-abc123" actual: ""` |

### 4.2 Red evidence from the QC remediation (each fix preceded by a failing test)

| Test | Observed first failure (verbatim) |
| --- | --- |
| `TestRunnerHandoffRejectionRollsBackBothTrees` | `"{\"accepted\":true,\"summary\":\"done\"}" does not contain "\"accepted\":false"` (handoff was never rejected/rolled back) |
| same, after wiring `handoffRecover` | test **hung** → `test timed out after 1m0s`: the fake kept reporting the unauthorized path forever, so `sofa_complete_work` rework-looped endlessly. Fixed by having the fake's `ResetHardClean` clear `statusPaths` (a hard reset leaves the tree clean). |
| `TestSyncWorktreeFilesPreservesTrustedGitThroughTrackedAlias` | trusted `.git/HEAD` was overwritten through a destination symlink; now reconciled without following the symlink |
| `TestSyncWorktreeFilesMirrorsEntryTypeTransitions` | `mkdir ...: file exists` when a directory replaced a file; `EEXIST` when a symlink replaced a file |
| `TestCloneLocalIsolatedRemovesRejectedClone` | rejected clone left its destination behind |
| `TestWorkerRunnerNestingHandoffRejectionRevertsBothTreesIntegration` (Tier 2) | `the trusted repo after the rollback must be clean, got "?? allowed/feature.txt\n?? secret/leak.txt"` |
| `TestWorkerRunnerHostNestedProbeReceivesSessionEnvIntegration` (Tier 2) | probe never ran because the plugin read the process environment instead of `harness_env` |
| `TestRunnerQCRoundCleanupFailureIsReported` | first `internal/worker/runner/nesting_workspace_test.go:496:14: undefined: removeQCWorkspaceDir` → `FAIL ... [build failed]`; then, with the seam in place but the error still discarded: `An error is expected but got nil.` — `a QC round cleanup failure must not be discarded` |

### 4.3 Honest disclosure — tests written after the code they cover

| Test | Disclosure |
| --- | --- |
| `TestDaemonPropagatesContainerNestingToNodeRequest` | Written **after** implementation, passed on first run. A **regression guard**, not Red→Green: no daemon production change was required. It round-trips the request through `encoding/json`, so a dropped field fails it. |
| `TestDispatchEngineImplementsVolumeManager`, `TestDispatchEngineRoutesVolumeLifecycleToContainerEngine`, `TestDispatchEngineCreateVolumeRejectsInvalidName` | First-run guards for QC-001 (forwarding already existed when they were run); they pin the behaviour and the compile-time interface assertion. |
| `TestCloneLocalIsolatedPreservesFullHistoryAndNoHardlinks` | Written **after** `CloneLocalIsolated` existed (independence was already covered). Passes. |
| `TestWorkerRunnerContainerNestingEndToEnd` | Rewritten after QC-010 and **never executed**: `podman` is not installed here (§6.3). |
| `TestWorkerRunnerHostNestedProbeReceivesSessionEnvIntegration` | Written after the plugin change; it does execute here and passes, which is what proves the `harness_env` channel works. |
| `TestRunnerQCRoundCleanupFailureSurfacesWithoutEventCallback`, `TestRunnerQCRoundCleanupSuccessIsSilent` | Written **after** the QC-014 fix, first-run guards for the no-observer path and for the silent-success path. Only `TestRunnerQCRoundCleanupFailureIsReported` was Red→Green. |

### 4.4 Test-authoring corrections (test defects; no assertion was weakened to make production pass)

1. The shared worker fixture declared QC criteria but no gatekeeper, so no rework round could occur; a `unit`
   gatekeeper was added.
2. A `require.*` inside a scripted turn callback runs on the session watchdog goroutine, so `runtime.Goexit` leaves the
   watchdog blocked (`internal/session/watchdog.go:268`) and the test **hangs**. Integration callbacks are now
   non-fatal (`h.checkTrue`/`h.checkAccepted`/`h.checkCleanTree` record into `h.problems`, asserted after `Run`).
3. `TestRunnerSyncsWorktreeIntoTrustedBeforeEveryVerdict` originally counted QC clones; it now counts only
   `work-workspace` clones and asserts every trusted-repo sync reads the work worktree.
4. `TestRunnerTrustedRepoSurvives…` originally injected the unauthorized path before handoff, which makes a *scripted*
   agent loop forever. It now models the real threat — the inner container mutating the worktree after handoff — and
   asserts the fail-closed freeze gate.
5. The same test first asserted "a reset must never touch the trusted repo". Blueprint §1.2/§3.2 requires resetting
   **both**, and the stray write is mirrored into the ledger before it is judged; the assertion was corrected.

---

## 5. Verification gates (run after all fixes)

| Command | Result |
| --- | --- |
| `gofmt -l .` | *no output* (clean) |
| `go vet ./...` | pass, no output, exit 0 |
| `go vet -tags integration ./...` | pass, no output, exit 0 |
| `go test ./... -count=1` | pass, exit 0 |
| `go test ./internal/git/ ./internal/worker/runner/ ./internal/worker/daemon/ -count=1` | `ok internal/git 0.019s`, `ok internal/worker/runner 0.164s`, `ok internal/worker/daemon 0.223s` |
| `go test ./internal/worker/runner/ -run TestRunnerQCRoundCleanup -count=1` | 3/3 PASS (QC-014) |
| `go test -tags integration ./internal/git/ -count=1` | `ok github.com/lonegunmanb/sofa/internal/git 0.966s` (all integration tests PASS) |
| `go test -tags integration ./internal/worker/runner/ -run 'TestWorkerRunnerNesting\|TestWorkerRunnerHostNestedProbe\|TestWorkerRunnerHostRuntimeEndToEnd' -v` | `ok ... 6.920s`, 6/6 PASS |
| `go test -tags integration ./internal/worker/runner/ -count=1` (whole package) | **FAIL** — 6 pre-existing podman-dependent tests (§6.2) |

---

## 6. Integration tests: results, skips and pre-existing failures

### 6.1 Executed and PASSING

| Test | Tier |
| --- | --- |
| `TestCloneLocalIsolatedProducesIndependentObjects` | 2 |
| `TestFastForwardWorktreeAndResetHardClean` | 2 |
| `TestSyncWorktreeFilesPreservesTrustedGitThroughTrackedAlias` | 2 |
| `TestSyncWorktreeFilesMirrorsEntryTypeTransitions` | 2 |
| `TestCloneLocalIsolatedRemovesRejectedClone` | 2 |
| `TestCloneLocalIsolatedLeavesCallerDirectoryOnRejection` | 2 |
| `TestCloneLocalIsolatedPreservesFullHistoryAndNoHardlinks` | 2 |
| `TestWorkerRunnerNestingCheckpointPublishesFromTrustedRepoIntegration` | 2 |
| `TestWorkerRunnerNestingCorruptedWorkGitSurvivesIntegration` | 2 |
| `TestWorkerRunnerNestingHandoffRejectionRevertsBothTreesIntegration` | 2 |
| `TestWorkerRunnerNestingQCRoundIsFullHistoryCloneIntegration` | 2 |
| `TestWorkerRunnerHostNestedProbeReceivesSessionEnvIntegration` | 2 |

The four `TestWorkerRunnerNesting*Integration` tests run the **real** `git.CLIAdapter` against a real bare remote and
real worktrees; only the sandbox engine and session launcher are in-process fakes, because podman is unavailable. They
inspect real `git status --porcelain` output, real commits on the remote and real re-clones. Verified by mutation:
setting `handoffRecover = nil` makes
`TestWorkerRunnerNestingHandoffRejectionRevertsBothTreesIntegration` fail with
`the trusted repo after the rollback must be clean, got "?? allowed/feature.txt\n?? secret/leak.txt"`.

### 6.2 Pre-existing failures caused by the missing container runtime

Six integration tests that predate this slice (introduced in `67e55db`, "feat(stage2): complete 018 dual-container
worker/qc runner and merge primitive") require `podman` and **fail** rather than skip in this environment:

- `TestWorkerRunnerEndToEndGitPodmanAndBlobStoreIntegration`
- `TestWorkerRunnerCrossEpochDivergedWorkBranchRepublishGitIntegration`
- `TestExecuteMergeCandidateEndToEndGitAndPodmanIntegration`
- `TestWorkerRunnerBundleMountSkillStagingAndGatekeeperIntegration`
- `TestWorkerRunnerWithExternalCopilotPluginPodmanIntegration`
- `TestWorkerRunnerWithExternalAntigravityPluginPodmanIntegration`

Every failure is `exec: "podman": executable file not found in $PATH` (from `DetectPlatform` or `RunGatekeepers`); none
touches 044 code and none was modified by this slice.

### 6.3 Skipped

| Test | Skip reason (verbatim) |
| --- | --- |
| `TestWorkerRunnerContainerNestingEndToEnd` | `podman is required for the container_nesting end-to-end test: exec: "podman": executable file not found in $PATH` |

**Not verified here — not claimed as evidence.** The E2E *probe channel* is covered by
`TestWorkerRunnerHostNestedProbeReceivesSessionEnvIntegration`, which executes for real. Inside the E2E test durable
evidence exists only for the Work phase (its output is published under `writable_paths`); the gatekeeper and QC probes
assert through exit codes because those rounds must stay read-only.

---

## 7. Deviations from `docs/stage5/044-*.md`

| Deviation | Justification |
| --- | --- |
| `ResetToTrusted` resets the trusted repo and then `Refresh`es Work (instead of resetting Work in place) | QC-004: resetting Work to its own rewritten `HEAD` left the trees inconsistent. Refreshing from the trusted repo (with `Rebuild` fallback) is the only way both trees agree. |
| Handoff rejection (`sofa_checkpoint` / `sofa_complete_work`) performs the full two-tree reset | Blueprint §1.2 requires the reset; QC-005 showed it was wired only into the post-freeze path. |
| `EnsureSofaExclude` (existing Stage-4 helper, `internal/git/host_workspace.go`) called after every isolated clone | `git clone` does not copy `.git/info/exclude`, so `clean -fd` deleted `.sofa/artifacts`. No new helper was written; only a new call site plus an interface method. |
| `DispatchEngine` implements `VolumeManager` forwards | QC-001: the production CLIs inject `*DispatchEngine`, so every Work nesting node failed before launch. `Engine` was not widened, as required. |
| `SyncWorktreeFiles` rebases contained absolute symlinks instead of rejecting them | Rejecting them would break legitimate absolute links inside the worktree; escaping targets are still rejected. |
| Real-Git tests live in `//go:build integration` files, including `TestCloneLocalIsolatedProducesIndependentObjects` (originally in the default suite) | QC-012 / AGENTS.md §4: Tier 1 must not spawn external processes. |

---

## 8. QC findings and resolution

| ID | Severity | Resolution |
| --- | --- | --- |
| QC-001 production dispatcher missing VolumeManager | P1 | `DispatchEngine` forwards `CreateVolume`/`RemoveVolume`; compile-time assertion + 3 tests. |
| QC-002 mirror follows destination symlink into `.git` | P1 | `reconcileDestinationEntry` converts the destination entry to the required type without following symlinks; `TestSyncWorktreeFilesPreservesTrustedGitThroughTrackedAlias`. |
| QC-003 mirror rejects valid entry-type transitions | P2 | Same reconciliation handles file↔dir↔symlink; `TestSyncWorktreeFilesMirrorsEntryTypeTransitions`. |
| QC-004 rollback trusts untrusted Work HEAD | P1 | `ResetToTrusted` → trusted reset + `Refresh` + `Rebuild` fallback; real-Git integration regression. |
| QC-005 handoff rejection does not roll back | P1 | `handoffRecover`/`rollbackUnauthorizedState` centralise two-tree recovery for handoff, freeze, error and escalation paths; unit + real-Git integration tests. |
| QC-006 QC-only nesting breaks host artifact/import paths | P1 | Host `.sofa` roots follow `work-workspace` when nesting is active. |
| QC-007 host QC bypasses full-history clone | P2 | `prepareNestedHostQCWorkspace` uses `CloneLocalIsolated` in nesting mode; shallow snapshots only when inactive. |
| QC-008 volume cleanup error silently discarded | P2 | `Run` named returns; cleanup errors are always joined into the returned error. |
| QC-009 rejected isolated clone left behind | P2 | Deferred removal of destinations created by the call, with joined errors; `TestCloneLocalIsolatedRemovesRejectedClone`. |
| QC-010 E2E probe not wired/complete | P1 | Probe config travels in `harness_env`, per-phase commands, git-capable nested image, gatekeeper+QC nested isolation probes, durable Work evidence; channel proven by a test that runs here. |
| QC-011 runner isolation tests mock away required state | P1 | 4 real-Git integration tests inspect real trees, commits and status; unit tests remain as orchestration coverage. |
| QC-012 real-Git tests in the process-free tier | P2 | Moved to `isolated_workspace_integration_test.go` (`//go:build integration`). |
| QC-014 QC round workspace cleanup error discarded | P2 | `closeQCRoundWS` wraps the `Close()` failure, emits `EventSessionWarning` and joins it into the named `runErr` via a `defer` that survives every `return`; pinned by 3 Tier 1 tests (failure with/without an event observer, and silence on success). |
| QC-013 summary does not match delivered behaviour | P2 | This rewrite: absolute symlinks are rebased (not rejected), `clean -fd` (not `-fdx`), `contracts/isolated-workspace.md` listed, orchestration vs real evidence separated. |