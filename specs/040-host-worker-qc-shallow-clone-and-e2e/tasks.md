# Tasks — 040 Host WorkerRunner & QC shallow-clone isolation

Every story lists **failing test tasks before implementation tasks** (Constitution §III, `AGENTS.md` §4).
Ordering is dependency-first.

## S0 — Spec artifacts (no code)

- [x] T0.1 `spec.md` — stories, invariants, failure taxonomy, AC map.
- [x] T0.2 `plan.md` — package plan, Constitution Check I–VI, Complexity Tracking.
- [x] T0.3 `research.md` — symbol / gap / reuse per blueprint item + anti-monolith check.
- [x] T0.4 `data-model.md` — host layout, session config matrix, snapshots, error taxonomy.
- [x] T0.5 `contracts/{host-workspace,quote-paths-host,host-session-launcher,host-qc-isolation,cli-dev-dispatch}.md`.
- [x] T0.6 `tasks.md` (this file).

## S1 — `internal/git` host workspace helpers + `.sofa` forbidden gate

Depends on: S0.

- [x] T1.1 **(RED)** `internal/git/host_workspace_test.go`: `EnsureSofaExclude` first call creates
  `/.sofa/`, second call adds nothing, pre-existing lines preserved, CRLF file normalised, symlinked
  `.git` rejected. Expect a compile failure (`undefined: SofaExcludePattern` …).
- [x] T1.2 **(RED)** `internal/git/pathmatch_test.go`: `FindUnauthorizedPathsWithForbidden` marks
  `.sofa/artifacts/x` unauthorized under `["**"]`; `FindUnauthorizedPaths` behaviour unchanged.
- [x] T1.3 **(RED)** `internal/git/cli_integration_test.go` (integration):
  real repo → `CloneShallowSnapshot` yields `.git/shallow`; a commit made in the source after the
  clone is absent from the clone; `SyncWorktreeChanges` syncs add/modify/delete; `.sofa` never copied.
- [x] T1.4 **(GREEN)** Implement `host_workspace.go` (`SofaExcludePattern`, `EnsureSofaExclude`,
  `CloneShallowSnapshot`, `SyncWorktreeChanges`) and
  `FindUnauthorizedPathsWithForbidden` in `pathmatch.go`.
- [x] T1.5 Refactor: extract `fileURLForPath`, `containedRelPath`, `copyFileWithin`.

Covers blueprint §4.1, §4.8; AC1, AC8.

## S2 — Host-mode `QuotePaths`

Depends on: S0.

- [x] T2.1 **(RED)** `internal/tool/runtime/executor_host_quote_test.go`: host accept matrix (workspace file,
  `.sofa/imports/x`, `.sofa/artifacts/x`, absolute `BundleDir` file, absolute `SkillDirs` file) and
  reject matrix (`/etc/passwd`, `../`, `.git/x`, symlink, directory, `/workspace/x`,
  `/.sofa/imports/x` in host mode). Container table re-run as a regression.
- [x] T2.2 **(GREEN)** Add `ExecutorOptions.SkillDirs`, `Executor.skillDirs`, host branch in
  `resolveQuoteRootAndRel`.

Covers blueprint §4.2; AC2.

## S3 — Host skill relocation

Depends on: S0.

- [x] T3.1 **(RED)** `internal/worker/runner/runner_test.go`: `prepareSessionSkills` with
  `HostMode: true` maps `config/…`/`modules/…`/`external_skills/…` to absolute `BundleDir` paths,
  `.sofa/imports/…` and `/.sofa/imports/…` to absolute `ImportsDir` paths, other relatives to
  `WorkspaceDir`; `disabled_skills` staging yields absolute `<StageRootDir>/dir-NN` with `+x`
  preserved (skipped on Windows); missing skills stay lenient.
- [x] T3.2 **(GREEN)** `sessionSkillsInput.HostMode`, host branch in `prepareSessionSkills` /
  `relocateSkillDirectory`.

Covers blueprint §4.3; AC3.

## S4 — `HostSessionLauncher` + `DispatchSessionLauncher`

Depends on: S0.

- [x] T4.1 **(RED)** `internal/worker/runner/host_launcher_test.go`: `hostPlatform()` returns
  `runtime.GOOS` + normalised `GOARCH`; `DispatchSessionLauncher` routes `host` → Host and
  `podman` → Container; nil sub-launchers produce the frozen errors; unknown runtime names the phase.
- [x] T4.2 **(GREEN)** `host_launcher.go` with `HostSessionLauncher`, `hostSessionHandle`,
  `DispatchSessionLauncher`, `hostPlatform`, `normalizeHostArch`.

Covers blueprint §4.6 (dispatch half); AC6.

## S5 — WorkerRunner host layout + per-phase platform

Depends on: S1, S3, S4.

- [x] T5.1 **(RED)** `internal/worker/runner/runner_test.go`: host Work session carries absolute host
  `WorkingDirectory`, absolute host `SessionStoreDirectory`, host skill dirs, host platform, and a
  host-compiled `go_tool`; container sessions unchanged.
- [x] T5.2 **(RED)** `internal/worker/runner/runner_test.go`: host layout creates
  `<workspace>/.sofa/{artifacts,imports}`, writes the exclude file, validates + publishes artifacts
  from there; a fake adapter reporting a staged `.sofa/artifacts/x` change is reverted even with
  `writable_paths = ["**"]`.
- [x] T5.3 **(GREEN)** `phaseLayout`, host dirs, `EnsureSofaExclude` after `PrepareWorkspace`,
  forbidden `.sofa/` prefix in `post-freeze` / `ValidateWorkspaceForHandoff` /
  `rollbackUnauthorizedIfPresent`, per-phase `workPlatform`/`qcPlatform`, `HostMode` executors.

Covers blueprint §4.4, §4.5; AC4, AC5.

## S6 — Host QC `--depth=1` isolation

Depends on: S5.

- [x] T6.1 **(RED)** `internal/worker/runner/host_qc_test.go`: clone naming `qc-workspace-r<n>`;
  tamper detection fails with
  `worker runner: qc workspace tampered during read-only QC round %d: <path>` using a launcher stub
  that writes into the clone before close; non-host git adapter surfaces
  `worker runner: host sandbox requires a git adapter with host workspace support`.
- [x] T6.2 **(RED)** `internal/worker/runner/runner_test.go`: mixed `host` work + `podman` QC and
  reverse select the right launcher and platform per phase.
- [x] T6.3 **(GREEN)** `host_qc.go` (`hostQCWorkspace`, `prepareHostQCWorkspace`,
  `snapshotHostWorkspace`, `verifyHostWorkspaceUnchanged`) and the host branch in `runQCRound`.

Covers blueprint §4.6; AC6.

## S7 — CLI dispatch wiring

Depends on: S4, S5.

- [x] T7.1 **(RED)** `internal/cli/dev_engine_test.go`: `detectTargetPlatformBestEffort` returns the
  real host platform when the runtime bin is missing (`podman-not-installed`)
  (`TestDetectTargetPlatformBestEffortFallsBackToRealHostPlatform`), host gatekeepers route without
  Podman, container gatekeepers still use Podman.
- [x] T7.2 **(GREEN)** `server_cmd.go`: `DispatchEngine` for daemon + per-node engine, dispatch
  launcher, host `ToolExecFactory`, host platform fallback.
- [x] T7.3 **(GREEN)** `worker_cmd.go`: same wiring with `DevMode: false` and the 038 rejection intact.

Covers blueprint §4.7; AC7.

## S8 — Tier 2 E2E

Depends on: S1–S7.

- [x] T8.1 **(RED)** `internal/worker/runner/runner_integration_test.go`:
  `TestWorkerRunnerHostRuntimeEndToEndIntegration` — natively built scripted plugin, `runtime = "host"`
  sandbox, Work writes `.sofa/artifacts/summary.md`, QC gatekeeper + read-only QC run in
  `qc-workspace-r<n>`, the clone is shallow (asserted from a launcher decorator before teardown),
  the main workspace is byte-identical across QC, `sofa/work/*` pushed (`git ls-remote`).
  Extend `testdata/scriptedplugin` with a host-aware mode keyed on `Getenv`/`req.WorkingDirectory`
  without changing container-mode behaviour.
- [x] T8.2 **(RED)** `internal/cli/cli_integration_test.go`:
  `TestSofaServerDevHostRuntimeEndToEndIntegration` — `--runtime-bin podman-not-installed`,
  `sofa apply` a host workflow, artifact published, `sofa/work/...` pushed with no `.sofa/` path,
  `sofa delete` removes ckpt/work branches.

Covers blueprint §4.9, §4.10; AC9, AC10.

## S9 — Docs & summary

- [x] T9.1 `docs/hcl-contract.md` host rows (`.git/info/exclude`, `.sofa/**` never committed,
  QC `depth=1` + tamper snapshot, host skill relocation). One surgical row in
  `docs/architecture-contract.md` if the dispatch wiring is described there.
- [x] T9.2 Verification gates: `gofmt -l .`, `go vet ./...`, `go vet -tags integration ./...`,
  `go test ./... -count=1`, `go test -tags integration ./internal/git/... ./internal/worker/runner/... ./internal/cli/...`.
- [x] T9.3 `summary.md` + `/.sofa/artifacts/summary.md` with Red→Green evidence and honest gate output.
## S10 — QC revision round (verdict `revise`, issues QC-001 … QC-009)

Each item was reproduced RED before the fix and re-run GREEN after it.

- [x] T10.1 **(RED→GREEN, QC-001)** `internal/worker/runner/host_sofa_gate_integration_test.go`:
  `TestWorkerRunnerHostAutomaticCheckpointsNeverCommitSofaIntegration` — real bare repository, agent
  force-stages `.sofa/artifacts/forced.txt`, then (a) a regular checkpoint, (b) a human-decision
  pause with `writable_paths` unset, (c) an escalation with `writable_paths` unset each persist a
  checkpoint branch whose tree contains **no** `.sofa/**` while `allowed/feature.txt` survives.
  Fix: `revertForbiddenPathsIfPresent` before every checkpoint write; `rollbackUnauthorizedIfPresent`
  now also runs when `writable_paths` is `nil` but forbidden prefixes exist.
- [x] T10.2 **(RED→GREEN, QC-002)** `internal/worker/runner/host_qc_test.go`:
  `TestWorkerRunnerMixedRuntimeQCSeesWorkState` — container-Work→host-QC and host-Work→host-QC both
  copy the real Work artifact/import contents byte-for-byte into the clone; a missing source errors.
  Fix: `prepareHostQCWorkspace` takes `hostQCStateDirs`.
- [x] T10.3 **(RED→GREEN, QC-003)** `internal/worker/runner/host_qc_test.go`
  `TestWorkerRunnerHostQCGatekeeperMutationIsTamper` (LLM QC + gatekeeper-only) and
  `runner_integration_test.go` `TestWorkerRunnerHostQCGatekeeperMutationWithCleanTreeIntegration`
  (real host engine, real git, mutating `sh` gatekeeper, `require_clean_worktree = true`).
  Fix: baseline captured before gatekeepers; `hostQC.verifyUnchanged()` after gatekeepers;
  `runQCRound` reuses the baseline instead of re-snapshotting.
- [x] T10.4 **(RED→GREEN, QC-004)** `internal/worker/runner/host_qc_snapshot_test.go`:
  `TestSnapshotHostWorkspaceRecordsDirectories`, `TestSnapshotHostWorkspaceCoversNestedGitDirectories`.
  Fix: directories recorded with mode; `.git` exclusion limited to the clone root.
- [x] T10.5 **(RED→GREEN, QC-005)** `TestSnapshotHostWorkspaceHandlesSymlinks`. Fix: symlinks
  snapshotted by link target (never dereferenced, never rejected).
- [x] T10.6 **(RED→GREEN, QC-006)** `internal/worker/runner/skills_host_test.go`:
  `TestPrepareSessionSkillsHostModeRejectsOutsideAbsolutePaths` (positive: `/workspace`,
  `/.sofa/imports`, bundle skill dir, explicit host root; negative: outside absolute dir).
- [x] T10.7 **(RED→GREEN, QC-007)** `internal/git/host_workspace_test.go`
  `TestFileURLForPathEscapesURLSensitiveCharacters` + `internal/git/cli_integration_test.go`
  `TestCLIAdapterCloneShallowSnapshotEscapesURLSensitivePathsIntegration`. Fix: per-segment
  `url.PathEscape` in `fileURLForPath`.
- [x] T10.8 **(RED→GREEN, QC-008)** `internal/cli/cli_integration_test.go`
  `TestSofaServerDevHostRuntimeEndToEndIntegration` now carries a real `qc` block (host sandbox,
  `model = "qc-model"`, non-empty `criteria`, `max_qc_rounds = 1`, `gatekeeper "shallow_clone"`
  expecting `git rev-parse --verify HEAD^` -> exit 128 with `require_clean_worktree = true`) and the
  scripted plugin writes `SOFA_SCRIPTED_QC_MARKER` recording `verdict/host/shallow/exclude/issues`.
  It also adds a second commit so `HEAD^` *would* resolve in a full clone, and asserts the main
  branch is unchanged. **Status in the final environment:** SKIPPED — `daprd` is not installed, so
  the test self-skips with "daprd is required to run `sofa server --dev`". A pass was reported in an
  earlier revision and could not be reproduced here; no Dapr-backed E2E pass is claimed.
- [x] T10.9 **(QC-009)** `spec.md` status, this task list, `specs/040-.../summary.md`,
  `/.sofa/artifacts/summary.md` and `contracts/host-qc-isolation.md` updated to match verified
  delivery, with executed checks, skips and untested guarantees stated separately.

## S11 — QC revision round 2 (verdict `revise`, issues QC-010 … QC-012 + QC-009)

Same discipline: each item was RED-proved against the pre-fix code before the fix, then re-run
GREEN.

- [x] T11.1 **(RED→GREEN, QC-011)** `internal/worker/runner/host_qc_test.go`:
  `TestWorkerRunnerHostQCGatekeeperTamperPrecedesGatekeeperOutcome` (gatekeeper `error`, `rework`,
  exhausted `fallback`, plain `failure`; each with a mutating gatekeeper). RED evidence: the `error`
  branch returned the runtime error, `rework`/`failure` ran an extra Work turn, and the exhausted
  `fallback` branch **published with `err == nil`**. Fix: `hostQC.verifyIsolation()` is called
  immediately after `RunGatekeepers` returns, before `gkErr`/`gkFail` is interpreted (Step 2c2),
  plus a gatekeeper-free check before the LLM session (Step 2c3).
- [x] T11.2 **(RED→GREEN, QC-012)** `internal/worker/runner/skills_host_test.go`:
  `TestPrepareSessionSkillsHostModeResolvesSymlinkedAncestors` — an approved root whose ancestor is
  a symlink to an outside directory is rejected; an ancestor resolving into another approved root is
  accepted (manifest read, dir forwarded); the `/workspace` → imports mapping still loads; a missing
  entry stays lenient. RED evidence: with the check disabled the escaping case returned no error.
  Fix: `verifyHostSkillContainment` resolves the entry and every root (`filepath.EvalSymlinks`) after
  the lexical check.
- [x] T11.3 **(RED→GREEN, QC-010)** `internal/worker/runner/runner_integration_test.go`:
  `TestWorkerRunnerHostQCSymlinkEscapeIsTamperIntegration` — real bare repository with a tracked
  relative symlink that resolves back into the run's `workspace`; the QC turn writes through it.
  RED evidence: `err=<nil> status=succeeded`, the work branch was pushed and the published
  `allowed/feature.txt` was `qc-tampered`. GREEN: the round fails with
  `worker runner: qc mutated the work workspace during read-only QC round 1: workspace: allowed/feature.txt`,
  `StatusFailed`, no work branch pushed, `main` unchanged. Fix:
  `captureHostQCSourceBaseline` + `verifySourceUnchanged`/`verifyIsolation`.
- [x] T11.4 **(QC-009)** `spec.md` (US9/US10, invariants 10–12, failure cases, AC17–AC19, honest
  §7), `research.md` R10 rows for QC-010…QC-012, `data-model.md` §5 (two baselines, real structs),
  `contracts/host-qc-isolation.md` (ordering, escaping-link policy, new frozen string),
  `plan.md`, `specs/040-.../summary.md` and `/.sofa/artifacts/summary.md` reconciled with the
  verified delivery, stating executed checks, skips, unresolved limitations and untested guarantees
  separately, and retaining the host-owned commit/push exception.
- [x] T11.5 Gates re-run after the fixes: `gofmt -l .`, `go build ./...`, `go vet ./...`,
  `go vet -tags integration ./...`, `go test ./... -count=1`, and the targeted Tier 2 selections
  (results in `summary.md`, including which suites self-skipped and why).
