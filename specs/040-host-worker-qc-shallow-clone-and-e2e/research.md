# Research — 040 Host WorkerRunner & QC shallow-clone isolation

Investigation gate record required by `AGENTS.md` §2 / Constitution Principle VI. For each
blueprint §2/§3 item: the exact current symbol, what is missing, and which existing capability is
reused.

## R1. Host workspace layout & `.git/info/exclude` (blueprint §3.1, §3.2)

* **Current**: `internal/git/cli.go` `CLIAdapter.PrepareWorkspace` clones/checks out from a pinned
  SHA and `initIsolatedRepo` strips remotes; `CommitAllAndPush` stages `git add -A`. Nothing writes
  `.git/info/exclude`.
* **Missing**: (a) an idempotent `/.sofa/` exclude helper; (b) a `.sofa/**` forbidden-prefix gate
  so staged `.sofa` is reverted even under `writable_paths = ["**"]`.
* **Reuse**: `runGit` (env/auth/redaction plumbing), `sanitizedGitBaseEnv`, `StatusPaths`
  (`status --porcelain=v1 -z -uall`), the `os.OpenRoot` containment pattern already in
  `CLIAdapter.RevertPaths` (`removePathInRoot`, `pruneEmptyParentsInRoot`,
  `validateWorkspaceRelPathForRevert`), and `git.FindUnauthorizedPaths` /
  `git.MatchGlob`.
* **Not re-implemented from `golden`**: nothing; this is Git plumbing, not HCL.

## R2. Host skill-directory relocation (blueprint §3.3)

* **Current**: `internal/worker/runner/skills.go` `prepareSessionSkills(sessionSkillsInput)` +
  `relocateSkillDirectory(raw, bundleDir)` maps bundle-relative `config/…`, `modules/…`,
  `external_skills/…` to `/.sofa/bundle/…` and everything else to `/workspace/…`; disabled-skill
  staging writes `<StageRootDir>/dir-%02d` and returns `/.sofa/skills/dir-NN`.
  `mapContainerSkillDirToHost` exists for the host-gatekeeper path only.
* **Missing**: a `HostMode` branch that emits **absolute host** paths, and host-mode
  `SkillDirectories` without the `/.sofa/skills/` prefix.
* **Reuse**: `copyCleanSkillTree` (already preserves `+x` by inspecting `#!`), `isBundleSkillRelative`,
  `resolveSkillSourceDir`, `parseSkillFrontmatterName`, `StageRootDir` naming.
* **`HostSkillsDir` semantics**: stays untouched for container mode; host mode simply returns the
  staged absolute dirs.

## R3. Host `QuotePaths` (blueprint §3.5)

* **Current**: `internal/tool/runtime/executor.go` `resolveQuoteRootAndRel` resolves
  `/.sofa/imports/`, `/.sofa/bundle/`, `/workspace/`, rejects other absolute paths, and treats
  anything else as workspace-relative. `ExecutorOptions` already has `HostMode`/`HostToolsDir`.
  Host tool execution already switches cmd to `filepath.Join(hostToolsDir, id+executableSuffix(GOOS))`.
* **Missing**: in `HostMode`, absolute host paths contained in `BundleDir` or a skill dir must be
  accepted; container-shaped absolute prefixes are meaningless and must be rejected.
* **Decision**: `.sofa/imports/<rel>` and `.sofa/artifacts/<rel>` are handled as **workspace-relative**
  paths, resolving to `<WorkspaceDir>/.sofa/imports/<rel>` and `<WorkspaceDir>/.sofa/artifacts/<rel>`.
  In the host layout `importsDir`/`artifactsDir` *are* exactly those directories, so no new
  `ExecutorOptions` field is needed. Documented in `contracts/quote-paths-host.md`.
* **Reuse**: `os.OpenRoot` + `Lstat` symlink/dir rejection already present in `verifySingleQuote`.
* **Not re-implemented from `golden`**: nothing.

## R4. Host session launcher & dispatch (blueprint §3.4, §3.6)

* **Current**: `internal/worker/runner/types.go` `SessionLauncher` / `ContainerSessionLauncher` /
  `containerSessionHandle{opener *harnessruntime.GRPCClientOpener, cid string}`.
  `harnessruntime.NewHostSubprocessOpener(binPath, workDir, baseEnv, OpenerOptions)` exists (039).
  `harnessinstaller.Installer.Prepare(ctx, cfg, platform, opts)` + `Platform.Validate()` exist.
  `toolruntime.Compiler.Compile` + `StageToolsDir` + `executableSuffix(targetOS)` exist.
* **Missing**: `HostSessionLauncher`; a `SessionLauncher` that dispatches on `req.Sandbox.Runtime`;
  a `hostPlatform()` helper.
* **Reuse**: `NewHostSubprocessOpener`, `Installer.Prepare`, `Compiler.Compile`,
  `Compiler.StageToolsDir`, `Platform.Validate`, and the existing
  `detectTargetPlatformBestEffort` normalisation intent (blueprint §3.4).

## R5. WorkerRunner host workspace & per-phase platform (blueprint §3.1, §3.4)

* **Current**: `worker_runner.go` builds `execRoot/workspace`, `execRoot/imports`,
  `execRoot/artifacts`, `workStoreDir`, `qcStoreDir`, `workToolsDir`, `qcToolsDir`; sets
  `SessionConfig.WorkingDirectory = DefaultContainerWorkingDir`, `SessionStoreDirectory =
  "/.sofa/session-store"`, and always calls `r.resolveTargetPlatform(ctx)`.
* **Missing**: host dirs (`<workspace>/.sofa/{artifacts,imports}`), absolute host
  `WorkingDirectory`/`SessionStoreDirectory`, `HostWorkspaceDir`, `HostMode: true` executors,
  `EnsureSofaExclude` after `PrepareWorkspace`, and per-phase platform selection.
* **Reuse**: `sandboxruntime.ResolveHostWorkingDir`, `workerspec` artifact helpers
  (`HostArtifactsRoot`, `HostImportsRoot`), `artifact.Validate`, existing checkpoint manager calls
  (same `artifactsDir`/`importsDir`).

## R6. QC `--depth=1` shallow-clone isolation (blueprint §5)

* **Current**: `runQCRound` runs `r.sandboxEngine().RunGatekeepers` and the LLM QC directly against
  `workspaceDir` (mounted read-only in containers).
* **Missing**: `prepareHostQCWorkspace`, the clone, worktree sync, `.sofa` copy, gatekeeper + LLM QC
  against the clone, and the tamper snapshot.
* **Reuse**: the new `CloneShallowSnapshot` / `SyncWorktreeChanges` / `EnsureSofaExclude`, plus
  `r.gitAdapter`'s `StatusPaths`, and the existing 041 prompt builders with the clone path passed
  as `WorkingDir` (container mode keeps `p.WorkspaceDir`).

## R7. CLI dev/worker dispatch wiring (blueprint §3.7)

* **Current**: `internal/cli/server_cmd.go` `runDevServer` creates a `PodmanEngine` for both
  `WorkerDaemon.Options.SandboxEngine` and the per-node `NodeRunnerDepsProvider`, plus a
  `ContainerSessionLauncher`. `detectTargetPlatformBestEffort` falls back to hard-coded
  `{OS: "linux"}`. `worker_cmd.go` mirrors this with `DevMode: false`.
* **Missing**: `DispatchEngine` wiring, dispatch `SessionLauncher`, host `ToolExecFactory`, and a
  real-host-platform fallback.
* **Reuse**: `sandboxruntime.NewDispatchEngine`, `NewHostEngine`, the 038 `DevWorkerTempDir` flag,
  `RunStartDefaults`.

## R8. Container-mode / 038 / 039 / 041 regression safety

* Every host-specific branch is guarded by `sandbox.Runtime == sandboxspec.HostRuntime` or
  `ExecutorOptions.HostMode`/`sessionSkillsInput.HostMode`. Container-mode literals
  (`/.sofa/artifacts`, `/.sofa/imports`, `/.sofa/session-store`, `DefaultContainerWorkingDir`,
  `p.WorkspaceDir` in the 041 prompt builders) are left in place.
* `git.Adapter` is **not** extended; host git helpers are new concrete methods on `*CLIAdapter`.
  The runner exposes a narrow optional interface and returns a deterministic error when the
  injected adapter does not implement it.
* `plugins/**` is not written; `Installer.Prepare` is called with the existing
  `ResolveOptions{PluginDir: …}`.

## R9. Anti-monolith check

This slice is a single purpose (make the already-frozen `runtime = "host"` contract executable) and
its sub-areas A–F are strictly sequential dependencies of the same execution loop:
workspace layout → skill relocation → quote verification → launcher → QC isolation → CLI wiring.
No HCL family, no `golden` wrapper, no Stage 5 work is bundled.
## R10. Revision round investigation (QC verdict `revise`, QC-001 … QC-009)

Each finding was reproduced before any fix, using the existing seams (real bare repositories,
`mockSandboxEngine.onRun` for a mutating gatekeeper, and native subprocesses).

| Issue | Reproduction | Existing capability reused | Gap that was actually fixed |
|-------|--------------|----------------------------|-----------------------------|
| QC-001 | Force-stage `.sofa/artifacts/forced.txt`, then checkpoint / pause / escalate, and inspect the persisted checkpoint tree with `git ls-tree`. | `git.FindUnauthorizedPathsWithForbidden` + `git.RevertPaths` (already used by `post-freeze`). | No call site existed on the checkpoint path; `rollbackUnauthorizedIfPresent` short-circuited on `writablePaths == nil`. Added `revertForbiddenPathsIfPresent` and included it before every `SaveCheckpoint`. |
| QC-002 | Build a container Work layout (`<execRoot>/{artifacts,imports}`) and then run host QC; compare copied contents. | `phaseLayout` (already returns the phase-specific dirs) and `copyFileWithin`/`copyDirectories`. | `prepareHostQCWorkspace` hard-coded `<workspaceDir>/.sofa/*` and turned a missing source into an empty destination. Now takes `hostQCStateDirs` and errors on a missing source. |
| QC-003 | Gatekeeper writes `.sofa/artifacts/report.json`; QC reported `pass` and published the pre-gatekeeper artifact. | `snapshotHostWorkspace` (no new mechanism needed). | The baseline was taken after the gatekeepers (and re-taken again inside `runQCRound`). Baseline is now captured at preparation time, verified right after the gatekeepers, and reused by `runQCRound`. |
| QC-004 | Create/delete/chmod an empty directory, or touch `.sofa/artifacts/pkg/.git/x`, during QC. | Same snapshot walk. | Directories were skipped and every `.git` entry was pruned. Now dirs record their mode and only the root `.git` is excluded. |
| QC-005 | Repository containing a tracked symlink → QC rejected it before the turn. | `filepath.WalkDir` `DirEntry.Type()`/`Readlink`. | Any symlink was a hard error. Links are now recorded by target; additions/removals/retargeting surface as the frozen tamper error. |
| QC-006 | Absolute skill dir `/tmp/outside-skills` that maps to no permitted root reached `SkillDirectories`. | Existing `relocateSkillDirectoryForHost` / `underHostSkillRoot` / `mapContainerSkillDirToHost` containment helpers. | The "lenient missing skill" branch swallowed it. Absolute unmapped dirs now return the frozen rejection message; relative unmapped dirs keep the lenient behaviour. |
| QC-007 | Source path containing `%41` or a space → `git clone` resolved a different path. | `net/url` (stdlib) `PathEscape`; existing `fileURLForPath` Windows/Unix branch shape. | Plain string concatenation. Now escapes per segment while preserving `file:///…` and `file:///C:/…` forms. |
| QC-008 | Inspect the CLI host E2E: it had no `qc` block at all, so no QC turn, gatekeeper or clone assertion ever ran. | Existing `testdata/scriptedplugin`, `crossCompileScriptedPlugin`, Dapr dev server harness. | Added a real `qc` block (`qc-model`, non-empty `criteria`, `shallow_clone` gatekeeper with `require_clean_worktree`), a second seed commit so `HEAD^` discriminates shallow from full, and a `SOFA_SCRIPTED_QC_MARKER` observation hook. |
| QC-009 | Read `summary.md` / tasks while the defects above were reproducible. | — | Bookkeeping only; corrected in `summary.md`, `tasks.md`, `spec.md` and `/.sofa/artifacts/summary.md`. |

| QC-010 | Real git: tracked link `escape-link -> ../workspace/allowed/feature.txt`; QC writes through it from the clone cwd. | `snapshotHostWorkspace` (reused unchanged) as the state digest. | The clone baseline only records the link *target*, which stays unchanged, so the round passed with `status=succeeded`, pushed the work branch, and published `qc-tampered`. `git clone` checks links out verbatim and host mode has no jail; deleting escaping links would dirty the tree and break `require_clean_worktree` gatekeepers while making QC review a different tree. Fixed by a pre-clone Work-state baseline (`captureHostQCSourceBaseline`) verified before publication: `verifySourceUnchanged` reports `worker runner: qc mutated the work workspace during read-only QC round %d: <label>: <rel>`. |
| QC-011 | A gatekeeper that mutates the clone and then fails / reworks / exhausts its budget. | The existing `verifyUnchanged` call site, moved. | Verification sat after the `gkErr`/`gkFail` handling, so four exits returned or published first (the exhausted-fallback branch published and returned `nil`). Now `verifyIsolation()` runs immediately after `RunGatekeepers`, before the outcome is interpreted. |
| QC-012 | `allowed-skill` under an approved root whose *ancestor* is a symlink pointing outside every root. | `filepath.EvalSymlinks` + the existing frozen rejection string. | `underHostSkillRoot` compares path *strings*. Added `verifyHostSkillContainment`, which resolves the entry and each root (`hostSkillRoots`: bundle, workspace, imports, mount sources), keeps the documented `/workspace` and `/.sofa/imports` mappings, and stays lenient only when a path cannot be resolved. |

The persisted QC ledger is **not** discoverable as plaintext in `--state-dir`: the dev server keeps
it in the Dapr actor state store (`<state-dir>/dapr/actor-state.db`). QC-008 therefore deliberately
anchors on two mechanisms that are observable regardless of the state backend: the gatekeeper exit
code (`git rev-parse --verify HEAD^` → 128 only in a shallow clone) and the marker the scripted QC
turn writes after its own clone assertions pass.

No `golden` capability was re-implemented in this round either: no HCL block, meta-attribute, DAG or
`variable`/`locals` logic was touched, and container-mode code paths (`/.sofa/...` mounts, podman
engine, prompt builder) are unchanged.
