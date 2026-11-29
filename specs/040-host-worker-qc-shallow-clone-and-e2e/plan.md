# Implementation Plan — 040 Host WorkerRunner & QC shallow-clone isolation

## 1. Package-by-package plan

### 1.1 `internal/git` (Section A + `.sofa` gate)

| File | Change |
|------|--------|
| `host_workspace.go` (new) | `SofaExcludePattern = "/.sofa/"`; `(*CLIAdapter).EnsureSofaExclude`, `CloneShallowSnapshot`, `SyncWorktreeChanges`; helpers `fileURLForPath`, `ensureRealDir`, `containedRelPath`. |
| `pathmatch.go` | Add `FindUnauthorizedPathsWithForbidden(changed []ChangedPath, writableGlobs, forbiddenPrefixes []string) []string`; keep `FindUnauthorizedPaths` as a thin wrapper with `nil` forbidden prefixes. |
| `adapter.go` | **Unchanged** (extending it would break the existing fakes). |
| `cli.go` | **Unchanged** — host helpers reuse `runGit` and the `os.Root` helpers. |

`CloneShallowSnapshot` derives the `file://` URL from an absolute source path
(`file:///D:/…` on Windows via `runtime.GOOS` + `filepath.ToSlash`), runs
`git clone --depth=1 --no-local <url> <dest>`, then asserts `<dest>/.git/shallow` exists.

### 1.2 `internal/tool/runtime` (Section B)

* `ExecutorOptions` gains `SkillDirs []string`.
* `Executor` gains `skillDirs []string`.
* `resolveQuoteRootAndRel` gains a `HostMode` branch: absolute paths must be contained in
  `BundleDir` or a `SkillDirs` entry; relative `.sofa/imports/<rel>` → `importsDir`,
  `.sofa/artifacts/<rel>` → `<WorkspaceDir>/.sofa/artifacts/<rel>` (workspace-relative, documented),
  everything else workspace-relative. Container branch untouched.
* No new `os/exec`: host tool execution already routes through the injected
  `ContainerExecFunc` (`HostEngine.Exec`).

### 1.3 `internal/worker/runner` (Sections C–F)

| File | Change |
|------|--------|
| `types.go` | Add `SessionLaunchRequest.Sandbox` usage for dispatch (already present); add `HostSessionLauncher`/dispatcher in a new file instead of touching the interface. `WorkerRunnerDeps` unchanged in shape; `sessionLauncher()` default switches on configuration. |
| `host_launcher.go` (new) | `HostSessionLauncher`, `hostPlatform()`, `DispatchSessionLauncher`, `hostSessionHandle`. |
| `skills.go` | `sessionSkillsInput.HostMode bool`; host branch in `prepareSessionSkills` / `relocateSkillDirectory`; revision round adds `hostSkillRoots` + `verifyHostSkillContainment` for resolved (symlinked-ancestor) containment. |
| `worker_runner.go` | `phaseLayout` struct; host dirs; `EnsureSofaExclude`; forbidden `.sofa/` prefix in every status gate; per-phase platform; `HostMode` executors; host QC branch. |
| `host_qc.go` (new) | `hostQCWorkspace`, `prepareHostQCWorkspace`, `snapshotHostWorkspace`, `verifyHostWorkspaceUnchanged`; revision round adds `hostQCSourceBaseline`/`captureHostQCSourceBaseline`/`verifySourceUnchanged`/`verifyIsolation`/`firstHostSnapshotOffender` (single shared diff, so clone and Work-state reports stay deterministic). |
| `prompt_contract.go` | **Unchanged** — QC prompt receives `qcWorkspaceDir` as `WorkingDir`. |

Per-phase platform: a `phasePlatform(req, sandboxRuntime)` helper returns
`{OS: runtime.GOOS, Arch: normalizeArch(runtime.GOARCH)}` for host and
`r.resolveTargetPlatform(ctx)` for container.

### 1.4 `internal/cli` (Section G)

* `server_cmd.go`: `runDevServer` builds `sandboxruntime.NewDispatchEngine` with a host engine and
  the podman engine; uses it for `WorkerDaemon.Options.SandboxEngine` **and** the per-node
  `NodeRunnerDepsProvider`; sets `SessionLauncher` to `DispatchSessionLauncher{Host:
  HostSessionLauncher{…}, Container: ContainerSessionLauncher{…}}`; `ToolExecFactory` routes a
  blank container id to `dispatch.Exec`. `detectTargetPlatformBestEffort` falls back to the real
  host platform. `RunStartDefaults` only asserts `RequiredArch` when a container plan exists.
* `worker_cmd.go`: same wiring, `DevMode: false` preserved.

### 1.5 Docs (Section H)

`docs/hcl-contract.md` host rows: `.git/info/exclude`, `.sofa/**` never committed, QC `depth=1`
clone + tamper snapshot, host skill relocation. One surgical row in `docs/architecture-contract.md`
for the dispatch engine/launcher if the section already describes worker engine wiring.

## 2. Dependency injection boundaries

`internal/` domain code stays free of `os/exec` beyond the *existing* adapters
(`internal/git/cli.go`, `internal/sandbox/runtime/{host,podman}.go`,
`internal/tool/runtime` build/exec plumbing). Specifically:

| Consumer boundary | Injected interface |
|-------------------|--------------------|
| `WorkerRunner` | `git.Adapter` (existing) + optional `hostWorkspaceGit` narrow interface for the three new helpers |
| `WorkerRunner` | `sandboxruntime.Engine` (existing `SandboxEngine` dep) |
| `WorkerRunner` | `SessionLauncher` (existing dep) — supplied as `DispatchSessionLauncher` in CLI, `ContainerSessionLauncher` in container tests |
| `WorkerRunner` | `func(containerID string) toolruntime.ContainerExecFunc` (existing `ToolExecFactory`) |
| `HostSessionLauncher` | `*harnessinstaller.Installer`, `*toolruntime.Compiler` (struct fields set by the CLI) |
| `internal/cli` | `sandboxruntime.NewDispatchEngine`, `HostEngine`, `PodmanEngine` |

No new `os/exec` call is introduced inside `internal/worker/runner`;
`HostSessionLauncher` starts the plugin through `harnessruntime.NewHostSubprocessOpener` (039).

## 3. Constitution Check

| Principle | Assessment |
|-----------|------------|
| **I — Spec-First, Frozen Contracts** | ✅ `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/*`, `tasks.md` authored before production code. Blueprint §2/§3/§4 followed verbatim; no contract re-litigated. |
| **II — No `golden` Re-implementation** | ✅ No HCL decoding/registration/DAG/meta-attribute code touched. `golden` is not imported by any file in this slice. |
| **III — Fast-Core / Real-Dependency Split** | ✅ Tier 1 tests are pure Go with `t.TempDir()`; real git / real host plugin cases live behind `//go:build integration`. No container is required for any host test. |
| **IV — Runtime Enforcement over Prompt Trust** | ✅ `.sofa/**` exclusion + forbidden-prefix gate are runtime Git checks, not prompt instructions. The QC tamper snapshot is a byte-level check, not a prompt. Read-only isolation is enforced by a `--depth=1` clone plus two byte-level baselines (clone and published Work state), checked after every gatekeeper exit and after every LLM QC turn — never by prompt wording. |
| **V — Deterministic Error Taxonomy** | ✅ Every new failure has a frozen string listed in `data-model.md` §4 and `contracts/*`. |
| **VI — Research-First** | ✅ `research.md` records the exact symbol / gap / reuse per blueprint item, including the anti-monolith check. |

**Result: PASS.** No constitutional violation and no complexity waiver required.

## 4. Complexity Tracking

| Item | Why needed | Alternative rejected |
|------|------------|----------------------|
| New `hostWorkspaceGit` narrow interface in `runner` | Keeps `git.Adapter` frozen (would break every fake) while giving host code a typed seam and a deterministic "not supported" error. | Extending `git.Adapter` (breaks fakes and third-party implementers). |
| `FindUnauthorizedPathsWithForbidden` instead of a new matcher | Reuses the proven glob engine and keeps the existing wrapper signature. | Passing `[".sofa/"]` as a negative glob — the matcher has no negation. |
| `phasePlatform` computed per phase | Requirement of §3.4: one node may mix `host` and `podman`. | A single node-level platform (breaks mixed nodes). |
| Snapshot over SHA-256 + mode map | Deterministic, cross-platform, no timestamps/inode noise. | mtime/hash of `stat` (non-deterministic). |
| **Two** QC baselines (clone + Work state) | Host mode has no filesystem jail and `git clone` checks tracked symlinks out verbatim, so a link can resolve back into the published workspace. A second baseline over the Work workspace and its artifact/import directories makes such a write a deterministic, pre-publication failure. | (a) `chroot`/jail for the QC process — not portable, needs root; (b) delete escaping links from the clone — dirties the tree, breaks `require_clean_worktree` gatekeepers and makes QC review a different tree; (c) reject unchanged tracked links — contradicts QC-005 and the frozen blueprint. |
| `verifyIsolation` called on the possibly-nil `*hostQCWorkspace` | Keeps every gatekeeper exit and the QC round on one code path without container/host branching at four call sites. | Four `if hostQC != nil` branches (easy to miss one, as QC-011 showed). |
| Host `QuotePaths` uses workspace-relative `.sofa/artifacts` | Zero new `ExecutorOptions` field; the host artifacts dir *is* `<workspace>/.sofa/artifacts`. | New `ArtifactsDir` option (redundant, two sources of truth). |
| `DispatchSessionLauncher` name | Matches `sandboxruntime.DispatchEngine` naming so the two dispatchers read as a pair. | `RoutingSessionLauncher` (inconsistent naming). |

## 5. Test-first ordering

`tasks.md` lists, per story, the failing test task **before** the implementation task. Red evidence
is recorded in `summary.md` §Red→Green.