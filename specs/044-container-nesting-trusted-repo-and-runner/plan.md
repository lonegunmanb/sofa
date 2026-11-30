# Implementation Plan: `container_nesting` Trusted-Repo Dual-Directory Isolation, Work Image-Store Lifecycle & End-to-End Wiring (`044-container-nesting-trusted-repo-and-runner`)

**Branch**: `044-container-nesting-trusted-repo-and-runner` | **Spec**: [spec.md](./spec.md)
**Blueprint**: `docs/stage5/044-container-nesting-trusted-repo-and-runner.md`

## Summary

Three additive seams, all gated on `container_nesting` being enabled:

1. `internal/git` gains `CloneLocalIsolated`, `SyncWorktreeFiles`, and the two small git helpers
   (`FastForwardWorktree`, `ResetHardClean`) that the runner needs to keep the container-visible clone in step with
   the host-private ledger. `git.Adapter`, `CloneShallowSnapshot` and `SyncWorktreeChanges` are untouched.
2. `internal/worker/runner/nesting_workspace.go` (new) owns `trusted-repo` / `work-workspace` / `qc-workspace-r<n>`
   and exposes a `phaseWorkspace` router that every existing `workspaceDir` call site in `Run` goes through.
3. `internal/worker/runner` volume lifecycle: `SessionLaunchRequest.NestingStorageVolume`, node-level
   `sofa-work-store-<shortID>` created once for Work and removed exactly once by a top-level `defer`; Gatekeeper and
   QC always see an empty store.

## File Map

| File | Change |
| --- | --- |
| `internal/git/isolated_workspace.go` | **new**: `CloneLocalIsolated`, `SyncWorktreeFiles`, `FastForwardWorktree`, `ResetHardClean`, tree-walk helpers |
| `internal/git/isolated_workspace_test.go` | **new**: `TestSyncWorktreeFilesMirrorsDeletionsAndRejectsEscapingSymlink` (pure filesystem — the only Tier 1 test here after the QC-012 split) |
| `internal/git/isolated_workspace_integration_test.go` | **new** (`//go:build integration`): real-Git clone independence, entry-type transitions, tracked-alias `.git` protection, rejected-clone cleanup, fast-forward/reset |
| `internal/git/cli_integration_test.go` | add `TestCloneLocalIsolatedPreservesFullHistoryAndNoHardlinks` (`//go:build integration`) |
| `internal/worker/runner/nesting_workspace.go` | **new**: `nestingWorkspace`, `nestingRepoGit`, `phaseWorkspace` |
| `internal/worker/runner/nesting_workspace_test.go` | **new**: pure-filesystem `phaseWorkspace`/mirror tests, volume/QC-round orchestration tests, and the QC-014 cleanup-reporting tests |
| `internal/worker/runner/export_test.go` | **new**: test-only re-export of the QC-workspace removal seam to the external test package |
| `internal/worker/runner/worker_runner.go` | route workspace ops through `phaseWorkspace`; volume create/defer-remove; QC round clone lifecycle |
| `internal/worker/runner/types.go` | `SessionLaunchRequest.NestingStorageVolume`; `ContainerSessionLauncher.Launch` populates `layout.NestingStorageVolume` |
| `internal/worker/runner/runner_test.go` | extend fakes (`fakeGitAdapter` nesting surface, `mockSandboxEngine` volume recording) + Tier 1 nesting tests |
| `internal/worker/runner/runner_integration_test.go` | add `TestWorkerRunnerContainerNestingEndToEnd` (per-phase nested probes) and `TestWorkerRunnerHostNestedProbeReceivesSessionEnvIntegration` |
| `internal/worker/runner/nesting_workspace_integration_test.go` | **new** (`//go:build integration`): 4 real-Git dual-tree isolation/rollback/QC-clone tests |
| `internal/worker/runner/host_qc.go` | `prepareNestedHostQCWorkspace` full-history clone for nesting-enabled host QC |
| `internal/worker/runner/testdata/scriptedplugin/main.go` | per-phase nested probe driven by `OpenSessionRequest.harness_env` |
| `internal/sandbox/runtime/dispatch.go` | `DispatchEngine` forwards `CreateVolume`/`RemoveVolume` to its container engine |
| `internal/sandbox/runtime/dispatch_volume_test.go` | **new**: 3 `VolumeManager` forwarding tests |
| `internal/worker/daemon/daemon_test.go` | `TestDaemonPropagatesContainerNestingToNodeRequest` |
| `specs/044-*/` | spec/plan/tasks/summary + `contracts/isolated-workspace.md` |

## §Research — Inspection Findings (verified, not assumed)

| Blueprint claim / prerequisite | Verified evidence |
| --- | --- |
| `SandboxConfig.ContainerNesting` exists | `internal/sandbox/spec/schema.go:60` — `ContainerNesting *ContainerNestingSpec` |
| `ContainerNestingSpec{Runtime,Image,Privileged,StartupTimeout,RegistryMirror,Resources}` | `internal/sandbox/spec/schema.go:45-58` |
| Nesting is plan-time validated | `Validate()` → `validateContainerNesting()` at `schema.go:64-65`, `144-174` |
| **Nesting implies a container runtime, per sandbox** | `validateContainerNesting` rejects any runtime outside `podman`/`docker`/`nerdctl` (`schema.go:147-152`). So `workIsHost == false` when `workSandbox.ContainerNesting != nil`. Activation is however `work || qc` nesting, so **host Work + nested QC is reachable**; QC-006 requires the host `.sofa/{artifacts,imports}` roots to follow `work-workspace` in that mode, and `.sofa` stays excluded from clone/mirror either way. |
| `VolumeManager{CreateVolume,RemoveVolume}` exists | `internal/sandbox/runtime/spec.go:121-125` |
| `VolumeManager` implemented by `*PodmanEngine` | `internal/sandbox/runtime/podman.go:110` (`var _ VolumeManager = (*PodmanEngine)(nil)`) |
| **Correction (QC-001): the production engine is not `*PodmanEngine`** | `internal/cli/worker_cmd.go:146`, `internal/cli/server_cmd.go:265`/`566` inject `*sandboxruntime.DispatchEngine`. It did **not** implement `VolumeManager`, so the narrow assertion failed for every real Work nesting node. Fixed by forwarding `CreateVolume`/`RemoveVolume` to `d.container` (`dispatch.go:42-52`) — `Engine` itself is unchanged. |
| `SessionMountLayout.NestingStorageVolume` exists | `internal/sandbox/runtime/spec.go:78` |
| `GatekeeperRunSpec.NestingStorageVolume` exists | `internal/sandbox/runtime/spec.go:98` |
| `043` clears the store at the gatekeeper boundary | `podman.go` `RunGatekeeper` forces `NestingStorageVolume: ""` — 044 keeps the field empty at the call site as a second, local guarantee |
| `internal/worker/runner/nesting_workspace.go` absent | `ls internal/worker/runner/` — no such file |
| `internal/git` has no `CloneLocalIsolated`/`SyncWorktreeFiles` | `grep -rn 'CloneLocalIsolated\|SyncWorktreeFiles' internal/git` — no hits |
| `fileURLForPath` / `ensureContained` reusable | `internal/git/host_workspace.go` — `fileURLForPath`, `ensureContained`, `CloneShallowSnapshot`, `SyncWorktreeChanges` |
| `isolatedRepoInitCommands()` exists | `internal/git/cli.go` — init + user.name/email + `commit.gpgsign=false` + `core.autocrlf=false` |
| `StatusPaths` / `RevertPaths` / `CommitAllAndPush` / `PushCommit` exist on `git.Adapter` | `internal/git/adapter.go` |
| `FindUnauthorizedPaths` / `FindUnauthorizedPathsWithForbidden` exist | `internal/git/pathmatch.go` |
| `checkpoint.Manager.SaveCheckpoint(ctx, epoch, workspaceDir, artifactsDir, writablePaths, diary)` | `internal/checkpoint/manager.go` — workspace-centric, so 044 passes it `trusted-repo` |
| Daemon never builds `SessionLaunchRequest` | `internal/worker/daemon/daemon.go` `runNodeTask` copies `StartNodeRequest.Sandboxes` into `NodeExecutionRequest`; the launch request is built inside `WorkerRunner`. The daemon-level assertion therefore covers `ContainerNesting` forwarding; the launch-request field is asserted in the runner/launcher test. |
| Real-git tests live behind `//go:build integration` | `internal/git/host_workspace_test.go` is pure filesystem; `internal/git/cli_integration_test.go` carries the real-git helpers (`runTestGit`, `initBareRepoWithBaseCommit`) |
| `os.Root` supports containment helpers used here | Go 1.27.3: `Lstat`, `Readlink`, `Symlink`, `MkdirAll`, `OpenFile`, `Chmod`, `RemoveAll`, `Rename` |
| Existing fakes to extend | `runner_test.go`: `fakeGitAdapter`, `mockSandboxEngine` (captures `calls []GatekeeperRunSpec`), `scriptedSessionLauncher` (captures `requests []SessionLaunchRequest`) |

## Key Design Decisions

1. **`phaseWorkspace` router instead of scattering conditionals.** `Run` has ~10 workspace-touching call sites
   (`RecoverLatestAligned` seeding, four `SaveCheckpoint`s, two `rollbackUnauthorizedIfPresent`s, two
   `revertForbiddenPathsIfPresent`s, `StatusPaths`/`RevertPaths`, `PushCommit`). Each is redirected through
   `phaseWorkspace`, whose zero-nesting implementation is a literal pass-through to the legacy `workspaceDir`. This is
   what makes "nesting inactive is byte-identical" provable: `nesting == nil` short-circuits every new branch.
2. **Ledger seeding by name, not by copy.** When nesting is active, `workspaceDir` itself becomes
   `<execRoot>/trusted-repo`; `RecoverLatestAligned` / `PrepareWorkspace` / `EnsureSofaExclude` therefore seed the
   trusted repo directly with zero extra copying, and `<execRoot>/workspace` is never created.
3. **Narrow optional git surface.** `CloneLocalIsolated`/`SyncWorktreeFiles`/`FastForwardWorktree`/`ResetHardClean`
   are **not** added to `git.Adapter`. The runner asserts a narrow `nestingRepoGit` interface (same pattern as
   `hostWorkspaceGit` in `host_workspace.go`) and fails closed with an explicit error when the configured adapter does
   not provide it. `git.Adapter` implementers are unaffected.
4. **Runner stays free of `os/exec`.** The fast-forward (`git fetch --no-tags <fileURL> HEAD` →
   `reset --hard FETCH_HEAD` → `clean -fd`) and the hard reset live in `internal/git`, honouring the
   "pure domain packages must not shell out" rule.
5. **Repair path is recovery, not failure.** `Refresh()` (fast-forward) failure deletes and re-clones `work-workspace`
   from `trusted-repo`. A checkpoint therefore succeeds even when a privileged inner container destroyed
   `work-workspace/.git`; only a failing re-clone surfaces an error.
6. **Volume lifecycle at the outermost scope.** `CreateVolume` runs immediately after the nesting workspace is
   established, before the Work loop, and the `defer`-registered `RemoveVolume` is the last thing registered, so it
   runs after `os.RemoveAll(execRoot)`. Removal uses `context.WithTimeout(context.Background(), 10*time.Second)` so a
   cancelled node context cannot suppress it. A created-name flag gates the removal so a failed `CreateVolume` never
   produces a spurious `RemoveVolume` (`F5`).
7. **QC round clone lifecycle.** `qc-workspace-r<n>` is created lazily at the top of each loop iteration (round
   counter `qcRound+1`, matching the existing `prepareHostQCWorkspace` numbering) and removed by a `defer` scoped to
   that iteration, so every `continue` path (artifact rework, gatekeeper rework, QC revise) also cleans up.
8. **Symlink policy in `SyncWorktreeFiles`.** Symlinks are copied as links only when the resolved target stays inside
   the source worktree; an escaping or unresolvable target is a hard error before any destination mutation of that path.
   Contained **absolute** targets are rebased to the equivalent relative link, because an absolute host path would
   resolve differently inside a container mount. Destination entry types are reconciled first
   (`reconcileDestinationEntry`) so a destination symlink is replaced rather than followed — otherwise a tracked
   `alias -> .git` could redirect mirror writes into the trusted repository's metadata.
9. **Deletion mirroring is directory-aware.** Directories present in the destination but absent from the source are
   removed wholesale, then empty parent directories of deleted files are pruned, so `git status` in the ledger stays
   clean after a container deletes a whole subtree.

## State Machine — trusted-repo sync loop

```
                    ┌──────────────────────────── Loop iteration ────────────────────────────┐
                    │                                                                        │
 [Work turn ends]   ▼                                                                        │
 SyncWorktreeFiles(work → trusted)                                                           │
        │                                                                                    │
        ▼                                                                                    │
 StatusPaths(trusted) + FindUnauthorizedPathsWithForbidden(trusted, writable, forbidden)      │
        │                                                                                    │
   ┌────┴─────────────────────────┐                                                          │
   │ unauthorized                 │ clean                                                    │
   ▼                              ▼                                                          │
 RevertPaths(trusted, unauth)   SaveCheckpoint(trusted)  ── commits BaseSHA..HEAD ──┐        │
 Refresh(work)  ─┐              │                                                    │        │
   │             │              ▼                                                    │        │
   │             │        Refresh(work): fetch trusted HEAD → reset --hard → clean -fd │       │
   │             │              │  ok                                                │        │
   │             │              │  err → Rebuild(work): RemoveAll + CloneLocalIsolated │       │
   │             └──────────────┴──────────────────────────────────────────────────────┘       │
   └──── fail node with unauthorized-paths error ───────────────────────────────────────────────┘
```

Per-round QC branch:

```
 QC round r starts
   → CloneLocalIsolated(trusted → qc-workspace-r<r>)
   → SyncWorktreeFiles(work → qc-workspace-r<r>)      (uncommitted deltas)
   → RunGatekeepers{NestingStorageVolume: ""} on qc-workspace-r<r>
   → read-only QC session on qc-workspace-r<r>
   → round ends (any path) → os.RemoveAll(qc-workspace-r<r>)
```

## Data Model

| Field | Type | Owner | Lifetime |
| --- | --- | --- | --- |
| `phaseWorkspace.WorkDir` | `string` | `WorkerRunner.Run` | execRoot |
| `phaseWorkspace.LedgerDir` | `string` | `WorkerRunner.Run` | execRoot |
| `phaseWorkspace.nesting` | `*nestingWorkspace` | `WorkerRunner.Run` | nil when nesting off |
| `nestingWorkspace.workDir` | `string` | nesting helper | rebuilt on corruption |
| `nestingWorkspace.ledgerDir` | `string` | nesting helper | never mounted |
| `SessionLaunchRequest.NestingStorageVolume` | `string` | `Run` → launcher → `SessionMountLayout` | per attempt |
| `workStoreVolume` | `string` | `Run` | node execution |
| `qc-workspace-r<n>` | dir | `Run` loop iteration | one round |

## Constitution Check (Principles I–VI)

| Principle | Verdict | Evidence |
| --- | --- | --- |
| **I. Spec-First Delivery** | PASS | `spec.md`, `plan.md`, `tasks.md` authored before any production edit; blueprint `docs/stage5/044-*.md` §3.1–§3.4 followed verbatim for file paths, signatures and invariants; 042/043 semantics untouched. |
| **II. Strict Test-Driven Development** | PASS | Every task in `tasks.md` lists its failing test before its implementation, and each Red failure text is recorded in `summary.md`. All real-process tests are `//go:build integration`; the default suite is process-free. |
| **III. Anti-Monolith / Single-Purpose Slices** | PASS | One coherent slice: three seams of one contract (git primitives → workspace router → volume plumbing) with no unrelated HCL families or subsystems. |
| **IV. Deterministic Runtime Safety (no prompt-based gates)** | PASS | Every verdict is an exit code, a SHA, or `FindUnauthorizedPaths` over `trusted-repo`. No safety behavior is delegated to the LLM; the `.git:ro` mount, `.sofa` exclusion, epoch fencing and `work_branch` registration are untouched. |
| **V. Reuse Over Re-implementation** | PASS | Reuses `fileURLForPath`, `ensureContained`/`os.Root`, `isolatedRepoInitCommands`, `FindUnauthorizedPaths(WithForbidden)`, `checkpoint.Manager`, `hostWorkspaceGitFor` pattern, `sandboxruntime.VolumeManager`. **No `golden` capability is re-implemented**: no custom HCL decode, no DAG traversal, no `for_each`/`depends_on`/`precondition`/`dynamic` handling. No new third-party dependency. |
| **VI. Observability & Operator Control** | PASS | Failures carry the concrete directory and the operation (`sync worktree`, `refresh work workspace`, `create nesting volume`); a failing re-clone repair wraps its error, and `RemoveVolume` failures are joined into the node result even when no event callback is configured (QC-008). |

### Test-tier resolution (Principle II)

1. **Blueprint §4 mis-tiered two real-Git cases.** §4 listed `TestCloneLocalIsolatedProducesIndependentObjects` as
   Tier 1 "real local git" while the constitution defines Tier 1 as zero external processes. After the QC-012
   finding, both real-Git cases (`...ProducesIndependentObjects`, `TestFastForwardWorktreeAndResetHardClean`) moved
   into `internal/git/isolated_workspace_integration_test.go` under `//go:build integration`. Tier 1 retains only
   `TestSyncWorktreeFilesMirrorsDeletionsAndRejectsEscapingSymlink`, which is pure filesystem.
   Consequence: blueprint §4's Tier 1 row for clone independence is satisfied by the Tier 2 suite plus
   `TestCloneLocalIsolatedPreservesFullHistoryAndNoHardlinks`; `summary.md` states this explicitly rather than
   claiming process-free coverage.
2. **Runner nesting unit tests assert orchestration only.** Git's own guarantees (full history, no hardlinks, no
   `.git/shallow`, real rollback) are asserted by `nesting_workspace_integration_test.go` against the real
   `git.CLIAdapter`. The Tier 1 runner tests assert routing, volume lifecycle and the shape of each recovery - and
   the real-Git suite is what backs AC-4. QC-011 found that the earlier Tier 1 tests had been presented as proof of
   isolation; they are not, and `summary.md` now separates the two kinds of evidence.

## Complexity Tracking

Empty. No new interfaces on `git.Adapter` or `sandboxruntime.Engine` (both remain exactly as before), no new
dependency, no new package outside `internal/`, and every added exported symbol is required by the blueprint
(`CloneLocalIsolated`, `SyncWorktreeFiles`, `NestingStorageVolume`, `FastForwardWorktree`, `ResetHardClean`).

## Risks & Mitigations

| Risk | Mitigation |
| --- | --- |
| `git clean -fd` deleting container-created but intentionally-untracked state | Only run after `SyncWorktreeFiles` already mirrored the tree into the ledger and the ledger committed it, so anything deleted was deliberately absent from the source. |
| Symlink loops during the mirror walk | `SyncWorktreeFiles` never follows symlinks (`os.Root.Lstat`), and resolved targets are compared against the source root before copying. |
| Windows path/quoting | All `%q` expectations built with `fmt.Sprintf("%q", path)`; file URLs only via `fileURLForPath`; executable-bit assertions skipped on Windows; symlink tests skip on Windows privilege errors. |
| Volume leak on interrupt | `defer` + background context with 10s timeout, independent of the node context. |
| Behaviour drift in the non-nesting path | `phaseWorkspace` returns `WorkspaceDir` unchanged and every new branch is guarded by `nesting != nil`; proven by `TestRunnerNestingDisabledKeepsSingleWorkspaceNoVolumeAndNoClone`. |

## Revision after QC (verdict "revise")

The first delivery was rejected with 13 findings. The resulting design changes are normative for this slice:

10. **Volume lifecycle must survive the production engine.** The engine wired by `cmd`/`internal/cli` is
    `*sandboxruntime.DispatchEngine`, not `*PodmanEngine`. `DispatchEngine` now forwards `CreateVolume`/`RemoveVolume`
    to its container engine so the narrow optional assertion succeeds in production without widening
    `sandboxruntime.Engine`. The assertion still fails closed with an explicit error for engines that genuinely lack
    volume support.
11. **Rollback trusts only the trusted repo.** `ResetToTrusted` resets `trusted-repo` to the last trusted commit and
    then `Refresh`es `work-workspace` from it; a valid-but-rewritten Work HEAD is therefore discarded rather than
    trusted, and a damaged Work `.git` triggers `Rebuild`.
12. **One recovery path for every rejection.** Checkpoint, completion/handoff rejection, post-freeze, node error and
    escalation all funnel through `handoffRecover`/`rollbackUnauthorizedState`, so the two trees can never diverge based
    on which surface observed the unauthorized write.
13. **Host Work bookkeeping follows the active workspace.** When nesting is active (from either sandbox) the host
    `.sofa/artifacts` and `.sofa/imports` roots live under `work-workspace`, so host prompts using workdir-relative
    paths still resolve; `.sofa` stays excluded from clone/mirror and is re-excluded after every clone via
    `EnsureSofaExclude` (without it `clean -fd` deletes `.sofa/artifacts`).
14. **Nesting-enabled host QC clones full history.** `prepareNestedHostQCWorkspace` takes the
    `CloneLocalIsolated` path; `--depth=1` snapshots remain exclusive to nesting-disabled host QC.
15. **Real-Git verification lives in Tier 2.** Every test that spawns `git` moved into `//go:build integration`
    files; Tier 1 keeps only the pure filesystem mirror test, honouring the zero-external-process rule.
16. **Every disposable-directory lifecycle is reported.** `closeQCRoundWS` no longer discards
    `qcWorkspace.Close()`: the failure is wrapped as `remove QC round workspace %q %w`, emitted as
    `EventSessionWarning`, and joined into the named `runErr` by a `defer` that runs after every `return`, so a
    removal failure reaches the node report's `err_message` even when no event observer is wired (QC-014). The
    already-decided node status is not rewritten, matching the `RemoveVolume` behaviour of QC-008. Because the
    removal always succeeds as root, the seam `removeQCWorkspaceDir` is re-exported to the external test package from
    `export_test.go` so a failing cleanup can be injected.
