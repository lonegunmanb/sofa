# Feature Specification — 040 Host WorkerRunner, QC `depth=1` shallow-clone isolation, and container-free `sofa server --dev` E2E

**Slice key**: `040-host-worker-qc-shallow-clone-and-e2e`
**Status**: Final — implemented; QC revision round 2 defects (QC-010/QC-011/QC-012) fixed and
proven; QC-009 bookkeeping synchronised with verified delivery (see §7 for exactly what was executed
and what remains unverified)
**Blueprint**: `docs/stage4/040-host-worker-qc-shallow-clone-and-e2e.md` (frozen)
**Stage**: 4 (final slice). `038`, `039`, `041` are merged and MUST NOT change behaviour.

## 1. Problem

Stage 4 introduced `sandbox { runtime = "host" }` (`038`), the `tflint`-style harness plugin
installer (`039`), and the host/container-aware runtime-contract prompts (`041`). What is still
missing is the point where those pieces are actually driven:

* `WorkerRunner` cannot execute a `host` Work or QC phase: it hard-codes container mount
  layouts (`/.sofa/artifacts`, `/.sofa/imports`, `/.sofa/session-store`,
  `DefaultContainerWorkingDir`), always uses `ContainerSessionLauncher`, and always resolves the
  target platform from the container engine.
* There is no workspace `.sofa/` exclusion, so a host agent (or `git add -f`) can stage
  `.sofa/**` into a `sofa/ckpt/*` or `sofa/work/*` commit.
* QC in host mode would run against the *main* workspace, i.e. the agent's workspace is handed to
  the read-only QC session. There is no `git clone --depth=1 --no-local` isolated clone and no
  proof that QC did not mutate it.
* `sofa server --dev` and `sofa worker` only construct a `PodmanEngine` and a
  `ContainerSessionLauncher`, so a host-only workflow requires Podman to be installed, and a node
  mixing `host` and `podman` phases cannot be executed.

## 2. Operator / developer stories

| # | Story | Acceptance |
|---|-------|------------|
| US1 | As a developer on a laptop without Podman, I can run `sofa server --dev` and `sofa apply` a workflow whose sandbox is `runtime = "host"` end-to-end. | Artifact published, `sofa/work/<run>/<node>` pushed, no container binary ever invoked. |
| US2 | As a developer, `.sofa/**` can never reach a `sofa/ckpt/*` or `sofa/work/*` commit — even with `writable_paths = ["**"]`, `writable_paths` omitted, or `git add -f .sofa/artifacts/x`. | `.sofa/` is written into `.git/info/exclude`; `.sofa/**` changes are reported unauthorized and reverted by the status-path gates **and** before every checkpoint write (regular, pause, escalation). |
| US3 | As a QC author, the read-only LLM QC session and `qc.gatekeeper` see a `git clone --depth=1 --no-local` snapshot, never the agent workspace. | Clone lives at `<execRoot>/qc-workspace-r<n>`, has `.git/shallow`, and the main workspace bytes are identical before/after QC. |
| US4 | As a workspace author, if QC mutates the clone it fails deterministically with a stable error. | `worker runner: qc workspace tampered during read-only QC round %d: <path>` |
| US5 | As a workflow author, one node can use `host` Work and `podman` QC (or the reverse). | Each phase selects its own launcher, platform, and compiler target. |
| US6 | As a skill author, `disabled_skills` staging and skill relocation work on the host. | Absolute `<StageRootDir>/dir-<idx>` entries appear in `SkillDirectories`, `+x` preserved; an absolute skill dir outside all permitted roots is rejected. |
| US7 | As a workflow author mixing runtimes, host QC audits exactly what the Work phase delivered (artifacts and imports), even when Work ran in a container. | The clone receives the Work phase's real artifact/import directories byte-for-byte; a missing source fails the round. |
| US8 | As a QC author, a gatekeeper that mutates the clone cannot become the QC baseline. | The tamper baseline is captured before gatekeepers and verified immediately after `RunGatekeepers` returns — before its error, failure, rework, or exhausted-fallback outcome is processed — and after each LLM QC turn, including gatekeeper-only QC. |
| US9 | As a developer, QC can never modify the code it is auditing — not even through a tracked symlink that resolves out of the clone. | The Work workspace and its artifact/import directories are snapshotted before the clone and re-verified after the gatekeepers, after every LLM QC round, and in gatekeeper-free rounds; any change fails with `worker runner: qc mutated the work workspace during read-only QC round %d: <label>: <path>` and nothing is published. |
| US10 | As a skill author, an approved root cannot be used as a lexical springboard to a directory outside it. | Host skill directories are validated on their resolved path (`EvalSymlinks` on both the entry and every root), so a symlinked ancestor that lands outside the bundle/workspace/imports/mount roots is rejected with the frozen containment error. |

## 3. Deterministic invariants

Blueprints `docs/stage4/README.md` §3/§5 and `docs/stage4/040-*.md` §1/§3 are binding. The
invariants this slice must uphold:

1. **No `golden` re-implementation.** No HCL block registration, decoding, meta-attribute, or DAG
   logic is touched. `golden.MetaAttributeNames` / `golden.MetaNestedBlockNames` remain the only
   filter source.
2. **Container mode is byte-identical.** Every host branch is gated on
   `sandbox.Runtime == sandboxspec.HostRuntime` or `ExecutorOptions.HostMode`. Container paths
   (`/.sofa/artifacts`, `/.sofa/imports`, `/.sofa/session-store`, `/workspace`) and the existing
   prompt builder output are unchanged.
3. **`.sofa` is never committable.** `<workspace>/.git/info/exclude` contains the standalone line
   `/.sofa/`; `.gitignore` is never touched; `.sofa/**` is a forbidden prefix in every
   `StatusPaths` gate.
4. **QC sees only a shallow clone.** `git clone --depth=1 --no-local <file://…> <dest>` succeeded
   and `<dest>/.git/shallow` exists. `--no-local` guarantees no object hardlinks to the source.
5. **QC is read-only and provably so.** A deterministic snapshot of the clone worktree (regular
   files by SHA-256 + mode, directories by mode, symlinks by link target, only the root `.git`
   metadata directory excluded) is taken **before** any gatekeeper runs and must be identical after
   the gatekeepers and after every LLM QC turn. A mutating gatekeeper is tampering, not a new
   baseline.
6. **QC audits what Work delivered.** The Work-phase artifact and import directories are copied
   into the clone from wherever that phase actually kept them (host: `<workspace>/.sofa/*`,
   container: `<execRoot>/*`); a missing source is an error, never an empty directory.
7. **Checkpoint writes are gated too.** The `.sofa/` forbidden prefix is enforced before *every*
   checkpoint save (regular summary checkpoint, human-decision pause, escalation) including when
   `writable_paths` is omitted.
8. **Per-phase platform.** `host` phases use `runtime.GOOS`/normalized `runtime.GOARCH`;
   container phases keep `resolveTargetPlatform`.
9. **No new direct `os/exec` in `internal/worker/runner`.** Host tool execution goes through
   `sandboxruntime.HostEngine` / `DispatchEngine`.
10. **QC cannot reach the published state.** A disposable clone cannot be chrooted and `git clone`
   checks tracked symlinks out verbatim, so a link such as `../workspace/...` resolves back into the
   main workspace. Isolation is therefore *enforced by verification*: the Work workspace and its
   artifact/import directories are snapshotted before the clone is made and must be byte-identical
   (same snapshot rules as invariant 5) after the gatekeepers and after every LLM QC turn. A
   difference fails the round before any checkpoint or publication.
11. **Gatekeeper exits are all gated.** Success, `error`, `failure`, `rework`, and the exhausted
    `fallback` path all pass the post-gatekeeper isolation verification first; a failing gatekeeper
    that mutated its view cannot publish or trigger an extra Work turn.
12. **`plugins/**` is read-only.** No writes there (it is a read-only mount per `039`).

## 4. Failure and recovery cases

| Case | Required behaviour |
|------|--------------------|
| `git` binary missing | `CloneShallowSnapshot` returns the underlying `runGit` error naming `clone`; the Work/QC round fails with that error; no clone dir is left behind (execRoot teardown). |
| Git adapter is not host-capable (a test fake) and the sandbox is `host` | Deterministic error `worker runner: host sandbox requires a git adapter with host workspace support` (no panic, no silent container fallback). |
| Clone silently produced a full clone | `git shallow clone: "<dest>" is not a shallow clone (missing .git/shallow); --depth=1 was not honoured`. |
| Destination already exists non-empty | `git shallow clone: destination "<dest>" must not exist or must be empty`. |
| Source path is a symlink during `SyncWorktreeChanges` | `git worktree sync: source path "<rel>" is a symlink`. |
| Path escapes the workspace (`..`, absolute, drive prefix) | `git worktree sync: path "<rel>" escapes the workspace` (containment via `os.Root`). |
| QC mutated / added / deleted a clone file | `worker runner: qc workspace tampered during read-only QC round %d: <path>` — round fails. |
| Gatekeeper returns error/failure/rework/exhausted-fallback after mutating the clone | The tamper error is raised instead of the gatekeeper outcome; the fallback artifact is not published and no extra Work turn runs. |
| `.sofa` staged (even `git add -f`) | Reported unauthorized and reverted; never in a commit. |
| Skill dir escape (`../` or absolute outside bundle/workspace/imports/mount source) | Rejected before staging with `worker runner: skill_directories entry %q is outside the permitted host roots (bundle, workspace, imports, or a sandbox mount source)`; the lenient "missing skill" behaviour is preserved only for non-absolute entries. |
| Approved root reached through a symlinked ancestor | Resolved containment check rejects it with the same frozen error; the manifest is never read and the path never reaches `SkillDirectories`. |
| QC writes through a tracked symlink into the Work workspace | `worker runner: qc mutated the work workspace during read-only QC round %d: <workspace\|artifacts\|imports>: <relpath>`; no work branch is pushed and no artifact is published. |
| Work artifact/import source dir missing at QC preparation | `worker runner: prepare host qc workspace round %d: qc state source directory %q does not exist` — QC fails instead of auditing empty inputs. |
| Gatekeeper mutates the clone | Same frozen tamper error, raised right after the gatekeepers and before any artifact is published. |
| Unchanged tracked symlink, or a symlink introduced/retargeted by QC | Unchanged links are legal (recorded by target); a new/removed/retargeted link is reported through the frozen tamper error. |
| Checkpoint fired while `.sofa/**` is force-staged | `.sofa/**` reverted before the checkpoint is written; allowed changes are kept. |
| `.git` or `.git/info` or `.git/info/exclude` is a symlink | `sofa exclude: "<path>" must not be a symlink`. |
| Podman absent but plan is host-only | `sofa server --dev` / `sofa worker` start; `detectTargetPlatformBestEffort` returns the real host platform. |
| `host` runtime outside `--dev` | `038`'s guard is untouched: distributed server returns `422`, daemon rejects `start_node`/`run_merge_candidate`. |

## 5. Acceptance criteria (1:1 with blueprint §4)

| AC | Blueprint §4 item | Executable test |
|----|-------------------|-----------------|
| AC1 | 1. `EnsureSofaExclude` idempotency | `internal/git/host_workspace_test.go`, `internal/git/cli_integration_test.go` |
| AC2 | 2. host `QuotePaths` accept/reject matrix + container regression | `internal/tool/runtime/executor_host_quote_test.go` |
| AC3 | 3. host skill relocation + `disabled_skills` staging | `internal/worker/runner/skills_host_test.go` |
| AC4 | 4. host Work `OpenSessionRequest` absolute paths/platform/`go_tool` | `internal/worker/runner/host_runner_test.go` |
| AC5 | 5. host workspace layout + `.sofa` forced-add revert | `internal/worker/runner/host_runner_test.go` |
| AC6 | 6. per-phase platform mixing, `qc-workspace-r<n>`, tamper, non-host adapter | `internal/worker/runner/host_qc_test.go`, `host_launcher_test.go` |
| AC7 | 7. dev defaults return host platform when Podman detection fails | `internal/cli/dev_engine_test.go` |
| AC8 | 8. real-git shallow clone / sync / `.sofa` never copied | `internal/git/cli_integration_test.go` |
| AC9 | 9. full `WorkerRunner.Run` host E2E | `internal/worker/runner/runner_integration_test.go` |
| AC10 | 10. `TestSofaServerDevHostRuntimeEndToEndIntegration` (host gatekeeper + LLM QC + clone assertions) | `internal/cli/cli_integration_test.go` |
| AC11 | QC-001 checkpoint gate (regular / pause / escalation, nil + unrestricted allowlist) | `internal/worker/runner/host_sofa_gate_integration_test.go` |
| AC12 | QC-002 mixed-runtime QC state transfer (both directions) | `internal/worker/runner/host_qc_test.go` |
| AC13 | QC-003 gatekeeper mutation is tamper (LLM, gatekeeper-only, real clean-tree) | `internal/worker/runner/host_qc_test.go`, `runner_integration_test.go` |
| AC14 | QC-004/QC-005 snapshot covers directories, nested `.git`, symlinks | `internal/worker/runner/host_qc_snapshot_test.go` |
| AC15 | QC-006 outside absolute host skill dir rejected | `internal/worker/runner/skills_host_test.go` |
| AC16 | QC-007 `file://` URL escaping | `internal/git/host_workspace_test.go`, `internal/git/cli_integration_test.go` |
| AC17 | QC-010 tracked escaping symlink cannot mutate/publish the Work workspace (real git) | `internal/worker/runner/runner_integration_test.go` (`TestWorkerRunnerHostQCSymlinkEscapeIsTamperIntegration`) |
| AC18 | QC-011 tamper verification precedes every gatekeeper exit | `internal/worker/runner/host_qc_test.go` (`TestWorkerRunnerHostQCGatekeeperTamperPrecedesGatekeeperOutcome`) |
| AC19 | QC-012 symlinked-ancestor escape rejected (resolved containment) | `internal/worker/runner/skills_host_test.go` (`TestPrepareSessionSkillsHostModeResolvesSymlinkedAncestors`) |

## 6. Out of scope

HCL schema/validation (`038`), installer/engine/opener internals (`039`), `SystemPrompt` wording
(`041`), `golden` wrappers, Stage 5 / `container_nesting`, `plugins/**`, Vue dashboard.

## 7. Verification status

**Executed and passing** (exact commands in `summary.md`): `gofmt -l .` (clean), `go vet ./...`,
`go vet -tags integration ./...`, `go test ./... -count=1` (Tier 1), and the targeted Tier 2
suites `internal/git`, `internal/worker/runner` (`Host|Snapshot|Mixed|Sofa|Symlink|Tamper|Gatekeeper`
selectors) and `internal/cli` — including the real-git host E2E tests
(`TestWorkerRunnerHostRuntimeEndToEndIntegration`,
`TestWorkerRunnerHostQCGatekeeperMutationWithCleanTreeIntegration`,
`TestWorkerRunnerHostQCSymlinkEscapeIsTamperIntegration`).

Every QC-revision regression test was RED-proved first and GREEN after the fix: QC-010 reproduced
`status=succeeded` with the work branch pushed and `qc-tampered` published; QC-011 reproduced a
successful publication from the exhausted-gatekeeper branch; QC-012 reproduced a silently accepted
escaping skill directory.

**Skipped in this environment (not claimed as passing):** the CLI host E2E
`TestSofaServerDevHostRuntimeEndToEndIntegration` — `daprd` is not installed here, so the test
self-skips with the message "daprd is required to run `sofa server --dev`". The CLI wiring it covers
(`DispatchEngine`, the dispatching `SessionLauncher`, `detectTargetPlatformBestEffort`) is
additionally covered by Tier 1 tests (`TestDispatchEngineRouting`,
`TestDispatchSessionLauncherRoutesHostAndContainer` and friends,
`internal/cli/dev_engine_test.go`), but no Dapr-backed end-to-end pass is claimed from this
environment. Every test that needs Podman
(`TestSofaServerDevAndCLIEndToEndIntegration`,
`TestWorkerRunnerEndToEndGitPodmanAndBlobStoreIntegration`,
`TestWorkerRunnerWithExternalCopilotPluginPodmanIntegration`,
`TestWorkerRunnerWithExternalAntigravityPluginPodmanIntegration`,
`TestWorkerRunnerCrossEpochDivergedWorkBranchRepublishGitIntegration`,
`TestWorkerRunnerBundleMountSkillStagingAndGatekeeperIntegration`,
`TestExecuteMergeCandidateEndToEndGitAndPodmanIntegration`). Container-mode code paths are unchanged
by this slice and remain covered by Tier 1 tests.

**Untested guarantees:** concurrent QC rounds; behaviour of nested `.git` *repositories* beyond
entry-level snapshotting (a nested repo directory is snapshotted as files/dirs, not as a repository);
Windows-specific host runs (`hostPlatform` normalisation is unit-tested, no live Windows E2E);
symlink-escape detection on platforms without symlink support (the regression test needs a POSIX
host); a QC clone chroot/jail (host mode deliberately relies on verification rather than
containment, which is why invariant 10 exists).
