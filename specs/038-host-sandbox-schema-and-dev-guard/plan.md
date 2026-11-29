# Implementation Plan: `sandbox { runtime = "host" }` Contract, Host-Relative Paths, and `--dev` Guard (`038-host-sandbox-schema-and-dev-guard`)

**Branch**: `038-host-sandbox-schema-and-dev-guard`

**Spec**: `specs/038-host-sandbox-schema-and-dev-guard/spec.md`

**Blueprint**: `docs/stage4/038-host-sandbox-schema-and-dev-guard.md` (binding: package paths, signatures, error strings, test list).

## Constitution & Governance Gates

- `.specify/memory/constitution.md`: TDD (Red → Green → Refactor), pure `internal/` slices with no new external
  processes, `golden` reuse for block registration/decoding/DAG, `lower_snake_case` HCL names.
- `AGENTS.md`: no production code before `spec.md`/`plan.md`/`tasks.md`; failing test task before every
  implementation task; `gofmt`/`go vet`/`go test ./... -count=1` before completion.
- Host-mode execution is never inferred from prompts: the guard is implemented in control-plane and executor code.

## Technical Context

- Go module `github.com/lonegunmanb/sofa`; `hashicorp/hcl/v2`, `github.com/zclconf/go-cty/cty`,
  `github.com/lonegunmanb/golden` (block registration, decoding, DAG plan traversal).
- No new dependencies. No schema/archive format changes: host paths are derived at evaluation time from the
  existing relative artifact/import paths plus the bound sandbox runtime.
- Runtime baseline: Plan-time sandbox values are wholly known when consumer blocks are decoded because `golden`
  executes DAG nodes (`Decode` + `ExecuteDuringPlan`) in topological order, and `InitConfig` injects the Root
  singleton `sandbox = sandbox.<name>` traversal edge.
- Tier 1 only (no containers, no network). Tier 2 Podman execution of host sandboxes is out of scope for 038
  (039/040 own the runner execution path; 037 already shipped the runner-side host prompt layout).

## Design Decisions

1. **Optional pointer image.** `SandboxBlock.Image *string \`hcl:"image,optional"\``; `SandboxConfig.Image` stays
   `string` and is fed through a `sandboxImage()` accessor returning `""` when the pointer is nil. This keeps
   `Value()`, `SandboxConfig()`, runtime engines, and archive payloads unchanged in shape.
2. **Host validation in `SandboxConfig.Validate()`.** Runtime first (now including `host`), then—only for host—the
   image/mount/resources/network exclusions, so `SandboxConfig` constructed outside `SandboxBlock` (archives,
   daemon payloads) is validated identically. The "even an empty `image` attribute" rule is enforced at block
   level (`b.Image != nil`) because a `string` config cannot distinguish set-empty from unset.
3. **Path projection helpers.** `Artifact.ArtifactPath(host bool)` / `Artifact.HostPath()` and
   `ImportArtifact.ImportPath(host bool)` / `ImportArtifact.HostPath()`; `ContainerPath()` keeps its current
   meaning and output. `artifactValueForRuntime(artifact, host)` is the single cty projector used by
   `artifactValue`, `WorkerBlock.Values()`, and the worker `artifact()` function.
4. **Runtime predicate.** `workerspec.SandboxRuntimeIsHost(cty.Value) bool` unwraps marks, tolerates
   nil/null/non-object/absent `runtime`, and compares case-insensitively against `"host"`.
5. **Plan-time resolution point.** `WorkerBlock.decodeCore` resolves `planned.Sandbox` before evaluating
   `system_prompt`/`prompt`, then calls `applySandboxRuntime` (sets the host flag, rebuilds `importPaths`) and
   `syncImportLocals(ctx)` so `import_artifact.<name>.path` is host-correct in the same evaluation pass.
   `ExecuteDuringPlan` re-applies the decision defensively before the planned config snapshot is exported.
6. **Apply-time parity.** `attachWorkerLocals` gains a `host bool` argument derived from `baseCfg.Sandbox` at both
   call sites (`EvalReadyWorker`, `ProjectDynamicInstance`), so deferred prompts and dynamic instance expansion use
   the same projection. `decodeImportsFromPlanMap` still strips the container prefix, which re-derives the host
   path from the preserved relative path.
7. **Server guard.** A recursive `planHasHostSandbox(*plan.Plan) bool` walker visits `Plan.Nodes()` and every
   `NodeSpec.Module.Plan`; `handleCreateRun` returns `422` with the frozen message right after `LoadArchive`
   (before config preflight, blob put, and `StartRun`) when `!s.cfg.DevMode`.
8. **Daemon guard.** Invocation-level rejection (before task scheduling) in `handleStartNodeInvocation`
   (`req.Sandboxes` covers worker and `qc` sandbox) and `handleRunMergeInvocation` (`req.Sandbox.Runtime`).
9. **CLI.** `--temp-dir` binds to a new `devServerConfig.TempDir`; `DevWorkerTempDir(absStateDir, explicit)` is a
   pure, exported resolver (non-empty trimmed explicit value wins, else `<absStateDir>/worker-tmp`).

## Files

| File | Change |
| --- | --- |
| `internal/sandbox/spec/schema.go` | optional `*string` image, host validation/defaults, stable `Value()` shape |
| `internal/sandbox/spec/schema_test.go` | host/podman schema decoding tests, pointer-friendly fixtures |
| `internal/worker/spec/artifact.go` | `HostArtifactsRoot`/`HostImportsRoot`, host path helpers, runtime projector |
| `internal/worker/spec/schema.go` | sandbox predicate usage, plan-time import refresh, host-aware `Values()`/`artifact()` |
| `internal/worker/spec/fallback.go` | accept host artifact path in declared-artifact matching |
| `internal/worker/spec/worker_test.go`, `dynamic_test.go` | Plan-time host path tests (explicit + singleton) |
| `internal/applyeval/eval.go` | host-aware `attachWorkerLocals` (deferred worker + dynamic instance) |
| `internal/applyeval/eval_test.go` | host + podman control cases through plan archive round-trip |
| `internal/server/handlers.go`, `server_test.go` | recursive host guard (root + nested module) and dev allow |
| `internal/worker/daemon/daemon.go`, `daemon_test.go` | `DevMode` guard for `start_node` / `run_merge_candidate` |
| `internal/cli/server_cmd.go`, `cli_test.go` | `--temp-dir`, dev default resolver and tests |
| `docs/hcl-contract.md` | host sandbox contract documentation |

## Risks & Mitigations

- **Stable cty object shape**: host export always sets `image = ""`, `network = "host"`; no attribute is added or
  removed, so `golden` reference type inference is untouched.
- **Legacy fixtures without `runtime`**: the predicate returns container for any sandbox object lacking a known
  string `runtime`, keeping every existing test and call site valid.
- **Fallback matching regression**: `matchesDeclaredArtifact` accepts either projection, so host workers can still
  declare fallbacks keyed on artifact paths.
- **Deferred expression literals**: they stay container-absolute on purpose; `internal/applyeval` strips the
  container prefix and re-projects from the preserved relative path, so host paths never leak into the archive.

## Validation

1. `gofmt -l .` (empty), `go vet ./...`, `go test ./... -count=1`.
2. Targeted suites: `go test ./internal/sandbox/... ./internal/worker/spec/... ./internal/applyeval/...
   ./internal/server/... ./internal/worker/daemon/... ./internal/cli/... -count=1`.
