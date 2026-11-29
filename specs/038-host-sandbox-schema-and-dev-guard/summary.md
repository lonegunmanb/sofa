# Implementation Summary: `038-host-sandbox-schema-and-dev-guard`

**Status**: Complete. All blueprint §3 scope items implemented, and every blueprint §4 scenario has a
passing test — including root-singleton sandbox inheritance for host artifact *and* import paths at Plan time,
after archive reload, and during ApplyEval for both `worker` and `dynamic_worker`. No deviation from the
frozen blueprint contracts.

## Files changed

| File | Change |
| --- | --- |
| `internal/sandbox/spec/schema.go` | `SandboxBlock.Image` is now `*string` with `hcl:"image,optional"`; exported `HostRuntime = "host"`; `SandboxConfig.Validate()` accepts `runtime = "host"` and enforces the four frozen messages (image → mounts → resources → network, default `network = "host"`); `ExecuteDuringPlan` runs the host block-level exclusions (image → mount → resources) **before** the generic at-most-one-resources check, and applies the runtime-aware network default; `Value()` keeps a stable object shape by emitting `image = ""`; container runtimes keep every existing rule (image required, non-empty/no whitespace, default network `bridge`); runtime enum message extended to `... or host`. |
| `internal/worker/spec/artifact.go` | New `HostArtifactsRoot = ".sofa/artifacts"` / `HostImportsRoot = ".sofa/imports"`; `Artifact.HostPath()` / `ArtifactPath(host bool)`, `ImportArtifact.HostPath()` / `ImportPath(host bool)`; `SandboxRuntimeIsHost(cty.Value)` (object **and** map shaped values, map indexed via `cty.StringVal("runtime")`, with known/null/string-type guards so no input panics); `artifactValueForRuntime` (existing `artifactValue` delegates with `host=false`). |
| `internal/worker/spec/schema.go` | `WorkerBlock.hostSandbox` state (reset on `Decode`); `applySandboxRuntime` re-projects artifact/import locals from the bound `sandbox` value (`sandbox.Value().GetAttr("runtime")`) during `decodeCore`, immediately after the `sandbox` reference resolves, so prompt/system_prompt evaluation and `Values()` see host-relative paths; `importArtifactsObject`/`importArtifactValue` helpers; `decodeFallback` receives the host flag. |
| `internal/worker/spec/fallback.go` | `decodeFallback`/`decodeFallbackArtifacts`/`matchesDeclaredArtifact` accept `hostSandbox bool` and compare against `art.ArtifactPath(hostSandbox)`, so declared artifacts still match under the host projection. |
| `internal/applyeval/eval.go` | `hostSandbox := workerspec.SandboxRuntimeIsHost(baseCfg.Sandbox)` threaded into `attachWorkerLocals` at both deferred re-evaluation call sites (`EvalReadyWorker` and `ProjectDynamicInstance`), applying the identical host/container decision as Plan time. |
| `internal/server/handlers.go` | In `handleCreateRun`, when `!s.cfg.DevMode`, `planHasHostSandbox(loaded.Plan)` recursively walks the plan and every nested `n.Module.Plan` and returns `422` with `sandbox runtime "host" is only allowed in single-node "sofa server --dev" mode`. `--dev` accepts it. |
| `internal/worker/daemon/daemon.go` | New `rejectHostSandboxes` helper (no-op when `opts.DevMode`); `handleStartNodeInvocation` rejects any `req.Sandboxes` entry with `Runtime == "host"` and `handleRunMergeInvocation` rejects `req.Sandbox.Runtime == "host"`, both with `daemon: sandbox %q uses runtime "host", which is only allowed in single-node "sofa server --dev" mode`, before any task is scheduled. |
| `internal/cli/server_cmd.go` | New `--temp-dir` flag; `devServerConfig.TempDir`; exported `DevWorkerTempDir(absStateDir, explicit)` (trimmed explicit wins, else `<absStateDir>/worker-tmp`); embedded `WorkerDaemon.Options.TempDir` uses it. |
| `docs/hcl-contract.md` | `sandbox` contract documents `runtime = "host"`: image must be omitted, no `mount`/`resources`, `network` defaults to and only accepts `"host"`, relative `.sofa/artifacts` / `.sofa/imports` paths, `--dev`-only guard, and `--temp-dir`. |

## Tests added (all passing)

| Test | Package | Covers |
| --- | --- | --- |
| `TestSandboxBlockHostRuntimeSchema` | `internal/sandbox/spec` | host passes when omitting `image`/`network` (`network == "host"`), explicit `network = "host"` passes, `image`, `image = ""`, `mount`, `resources`, `network = "bridge"`, `network = "none"` each rejected with the frozen message, `Value()` emits `image = ""`. |
| `TestSandboxBlockContainerRuntimeStillRequiresImage` | `internal/sandbox/spec` | `podman` without `image` still fails; container defaults preserved. |
| `TestHostSandboxRelativeArtifactAndImportPaths` | `internal/worker/spec` | Plan-time decode with an explicit `sandbox = sandbox.host_dev` reference: `artifact().path` → `.sofa/artifacts/summary.md`, defaulted import → `.sofa/imports/defaulted`, explicit `path = "in"` → `.sofa/imports/in`; podman stays `/.sofa/...`. |
| `TestHostSandboxFallbackDeclaredArtifactPath` | `internal/worker/spec` | declared-artifact matching under the host projection. |
| `TestDynamicWorkerHostSandboxRelativePaths` | `internal/worker/spec` | `dynamic "worker"` content with an explicit `sandbox` reference resolves host-relative artifact/import paths at Plan time; podman stays container-absolute. |
| `TestWorkerRootSandboxDefaultResolvesArtifactPaths` | `internal/planner` | `sandbox` omitted on a path-bearing producer *and* consumer: the single root sandbox is inherited through the DAG, so prompt/system_prompt and the exported `worker.<name>.artifact.<name>.path` resolve `.sofa/artifacts/docs/design.md` / `.sofa/imports/spec` (host) or `/.sofa/...` (podman). |
| `TestDynamicWorkerRootSandboxDefaultResolvesArtifactPaths` | `internal/planner` | `sandbox` omitted on a `dynamic "worker"` content block: the inherited singleton resolves artifact (`artifact("report").path`), defaulted import (`import_artifact.spec.path`) and the producer's exported `path`, for host and container. |
| `TestEndToEndRootSandboxSingletonInheritsRelativePaths` | `internal/applyeval` | Plan archive round trip where neither `worker.impl` nor the `dynamic_worker` content declares `sandbox`: the inherited root singleton makes the re-evaluated prompts, `Imports["in"].ImportPath(...)` and `Artifacts[...].ArtifactPath(...)` yield `.sofa/artifacts/summary.md` / `.sofa/imports/in` (host) or `/.sofa/...` (container), including the dynamic instance artifact. |
| `TestEndToEndHostSandboxRelativeArtifactPaths` | `internal/applyeval` | Plan archive round trip with an explicit `sandbox` reference on `worker.impl` and the `dynamic_worker` content, then deferred re-evaluation: host yields `.sofa/imports/spec.md`, `.sofa/artifacts/logs/impl.txt` and `.sofa/artifacts/reports/task.json`, podman yields `/.sofa/...`, and import `ContainerPath()` stays container-absolute. |
| `TestRuns_HostSandboxGuardRequiresDevMode` | `internal/server` | non-dev `POST /api/v1/runs` → `422` for a root host plan and for a host sandbox inside a nested `module` plan; `DevMode: true` → `201`. |
| `TestWorkerDaemon_HostSandboxGuard` | `internal/worker/daemon` | `DevMode: false` rejects `start_node` with a host sandbox and `run_merge_candidate` with `Sandbox.Runtime == "host"` (nothing scheduled); `DevMode: true` accepts and executes both. |
| `TestSandboxBlockHostAcceptsNullImage` | `internal/sandbox/spec` | `image = null` decodes to a nil optional pointer, leaves `SandboxConfig.Image` empty, and a host sandbox accepts it while still emitting `image = ""` in `Value()`. |
| `TestSandboxBlockHostValidationOrder` | `internal/sandbox/spec` | host + image + two `resources` → image error; host + two `resources` → `must not declare resources`; podman + two `resources` → `must have at most one resources block`. |
| `TestSandboxRuntimeIsHost` | `internal/worker/spec` | focused predicate table: object host/container/padded-uppercase, legacy object without `runtime`, null/unknown/non-string runtime, map host/container/missing-key/non-string/unknown, null/unknown/nil/string/list values, and a marked object — every case asserted panic-free. |
| `TestServerHelpExposesTempDirFlag` | `internal/cli` | `sofa server --help` exposes `--temp-dir`. |
| `TestDevWorkerTempDir` | `internal/cli` | dev default `<absStateDir>/worker-tmp`, blank explicit falls back, explicit (trimmed) wins. |

Red → Green evidence: each suite was run first and failed for the expected reason — compile error on the
missing `*string` image field and `DevWorkerTempDir`; assertion failures showing `/.sofa/...` paths for host
sandboxes at Plan and Apply time, `201` instead of `422` in the server guard, and `nil` errors from the daemon
guard — before the corresponding implementation made them pass.

## Verification gates

```
gofmt -l .            # no output
go vet ./...          # no output
go test ./... -count=1 # all packages ok
```

One full-suite run hit a pre-existing environment flake in an unrelated package
(`internal/tool/runtime` `TestCompilerCompileCacheHitConcurrencyAndStaging`: `fork/exec ... text file busy`);
the test passes in isolation and the full suite re-run is fully green.

## QC Round 1 remediation

- **QC-001** `SandboxRuntimeIsHost` now branches on the value type: object types use `HasAttribute`/`GetAttr`,
  map types use `Index(cty.StringVal("runtime"))`, everything else returns `false`; the extracted runtime is
  re-checked for nil/null/unknown/`cty.String` before comparison. The map cases previously panicked
  (`HasAttribute on non-object Type`) and are now covered by `TestSandboxRuntimeIsHost`.
- **QC-002** `SandboxBlock.ExecuteDuringPlan` validates the host exclusions (image → mount → resources) before
  the generic at-most-one-resources cardinality check, so host sandboxes can never surface
  `sandbox must have at most one resources block`; container runtimes keep that cardinality error
  (`TestSandboxBlockHostValidationOrder`).
- **QC-004** Added `TestSandboxBlockHostAcceptsNullImage` and the focused `TestSandboxRuntimeIsHost` edge-case
  table (missing runtime, unknown runtime, null/partial objects, maps, non-objects), both red before the fixes.
- **QC-003** Governance finding: the runtime contract for this environment forbids the agent from running any
  `git add`/`commit`/`push`/`reset`; the sofa host captures checkpoints, branches, and pushes. The worktree
  contains the complete slice with no uncommitted gaps from this agent's side, and the consolidation into the
  repository-required atomic commit/push must be performed by the host's checkpoint mechanism (or a human
  operator) because the agent is not permitted to touch Git state.

## Deviations

The blueprint's contracts, error strings, and package paths are unchanged. The test list was initially
incomplete: the QC Round 2 audit found missing root-singleton inheritance and QC-only daemon guard tests,
which are now added (see QC Round 2 remediation). Three notes for the next slices:

1. `runtime` enum validation message now reads `sandbox runtime must be podman, docker, nerdctl, kirk, or host`
   (necessary extension of the existing message to admit the new runtime).
2. `internal/worker/spec/fallback.go` needed the host flag so `artifact`/`fallback` declared-artifact matching
   agrees with the host projection — required for FR-002 correctness, not a scope widening.
3. Deliberately untouched (039/040 concerns): `internal/applyeval/context.go buildWorkerArtifactsObject`
   (downstream `worker.x.artifact.y` values remain container-absolute) and the duplicate host constants in
   `internal/worker/runner/prompt_contract.go` from slice 037.

## QC Round 2 remediation (QC-005 … QC-009)

- **QC-005** `WorkerBlock.Decode` now binds the sandbox runtime (`resolveHostSandbox`) *before* native golden
  dynamic expansion, so `artifact()`/`import_artifact` paths consumed by `for_each` use the final roots.
  `decodeCore` still re-validates the binding. Regression tests:
  `TestHostSandboxDynamicExpansionUsesHostPaths` (worker `qc` dynamic gatekeeper consuming artifact and import
  paths) and `TestDynamicWorkerHostSandboxDynamicExpansionUsesHostPaths` (dynamic_worker content); both failed
  with container-absolute `/.sofa/...` before the fix.
- **QC-006** Added root-singleton inheritance coverage with `sandbox` omitted on the worker/content at three
  levels: `internal/planner` `TestWorkerRootSandboxDefaultResolvesArtifactPaths` (producer + consumer,
  artifact and import paths, exported `worker.<name>.artifact.<name>.path`, host and container) and
  `TestDynamicWorkerRootSandboxDefaultResolvesArtifactPaths` (`dynamic "worker"` content with an
  `import_artifact` declaration and assertion, plus the producer's exported `path`), and `internal/applyeval`
  `TestEndToEndRootSandboxSingletonInheritsRelativePaths` (archive reload + ApplyEval for a deferred worker
  and a deferred `dynamic_worker`, asserting prompt, `Imports["in"].ImportPath` and
  `Artifacts[...].ArtifactPath` in both host and container projections). Added
  `start_node rejects host-only qc sandbox when worker sandbox is container` to
  `TestWorkerDaemon_HostSandboxGuard`.
- **QC-007** `docs/hcl-contract.md` now documents host paths as `.sofa/artifacts/<rel_path>` /
  `.sofa/imports/<rel_path>`, noting the import `<rel_path>` defaults to the import name only when `path` is
  omitted.
- **QC-008** This summary and `/.sofa/artifacts/summary.md` now report the actual tested scenarios and the
  unresolved delivery status.
- **QC-009** `spec.md` no longer promises a worker-level unknown-sandbox fallback. Tolerance is scoped to
  `SandboxRuntimeIsHost` inputs/legacy fixtures; unknown worker `sandbox` bindings are still rejected by
  reference validation.

## Delivery status (QC-003 — OPEN, deferred to host)

QC-003 is a delivery/governance gate, not a code defect, and this agent cannot close it:

- `git remote -v` is **empty** — there is no remote to push to. `work` has no upstream tracking branch.
- This agent's runtime contract prohibits every mutating Git command
  (`git add`, `git commit`, `git push`, `git checkout`, `git reset`, `git clean`); the sofa host owns
  checkpoint commits, branch creation, squashing (`merge.integrate`), and pushes.
- Slice content is spread across the host's incremental checkpoint commits since `640a238` (15 commits in
  `640a238..HEAD` at the QC revise audit — 14 slice checkpoints plus the initial spec checkpoint, and the
  count grows with each host checkpoint), so HEAD is not the required single atomic per-slice commit.
- Worktree is otherwise clean and all gates pass.

The operator indicated the host should squash and push via its own delivery mechanism. This agent cannot
execute that closure and does **not** claim QC-003 resolved; closure remains pending host delivery and
verification. The out-of-scope helper script `scripts/close-slice-038-atomic-commit.sh` was deleted at the
operator's request.
