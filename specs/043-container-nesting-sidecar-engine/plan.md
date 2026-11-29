# Implementation Plan: Nested Container Sidecar Engine (`043-container-nesting-sidecar-engine`)

**Branch**: `043-container-nesting-sidecar-engine` | **Spec**: [spec.md](./spec.md)
**Blueprint**: `docs/stage5/043-container-nesting-sidecar-engine.md`

## Summary

Add a managed nested-container Sidecar engine to `internal/sandbox/runtime`:

- `sidecar.go`: pure `BuildSidecarRunArgs(layout, sidecarName, sockVol, tmpVol)` plus a unit-testable
  `BuildRegistryMirrorTOML` helper, volume-name validation and deterministic `sofa-sock-*`/`sofa-tmp-*` naming.
- `spec.go`: `ContainerNesting*` path constants, `SessionMountLayout.NestingStorageVolume`,
  `GatekeeperRunSpec.NestingStorageVolume`, the narrow `VolumeManager` interface, and a private
  `buildRunArgs(layout, sidecarName)` core with a byte-identical `BuildRunArgs(layout)` wrapper.
- `podman.go`: `CreateVolume`/`RemoveVolume`, sidecar-aware `StartDetached`, `Port` redirect,
  cascading `RemoveContainer`, readiness probe, and per-gatekeeper sidecar setup in `RunGatekeepers`.
- `internal/sandbox/spec/schema.go`: minimal `042` prerequisite shim (`ContainerNestingSpec`, defaults constants,
  `SandboxConfig.ContainerNesting`, `cloneSandboxConfig` deep copy) so this branch compiles without `042`.

## File Map

| File | Change |
| --- | --- |
| `internal/sandbox/runtime/spec.go` | constants, layout/spec fields, `VolumeManager`, `buildRunArgs` refactor |
| `internal/sandbox/runtime/sidecar.go` | new: `BuildSidecarRunArgs`, `BuildRegistryMirrorTOML`, validation + naming helpers |
| `internal/sandbox/runtime/podman.go` | volume lifecycle, sidecar start/probe/cleanup, `Port`/`RemoveContainer`/`RunGatekeepers` |
| `internal/sandbox/runtime/podman_test.go` | Tier 1 matrix + recorded-fake lifecycle tests |
| `internal/sandbox/runtime/podman_integration_test.go` | Tier 2 real Podman-in-Podman tests |
| `internal/sandbox/spec/schema.go` | `042` prerequisite shim only |
| `specs/043-container-nesting-sidecar-engine/*` | spec/plan/tasks/summary |

## Key Design Decisions

1. **Deterministic volume/sidecar naming.** Sidecar and volume names are derived from the primary container name
   (`sha256(name)[:12]`): `sofa-sc-<id>`, `sofa-sock-<id>`, `sofa-tmp-<id>`. This keeps `buildRunArgs` (which only
   receives the sidecar name) able to reproduce the exact socket/tmp mounts the engine created, without adding
   exported layout fields (merge surface for `044` stays exactly `NestingStorageVolume`).
2. **Mount policy.** The sidecar receives workspace mounts + socket/tmp/storage volumes only. Caller-declared
   `sandbox.mount` host paths (possible host caches) and all business env are excluded by construction.
3. **Command injection safety.** Volume/sidecar names are validated with `^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`. The
   `registry_mirror` URL is translated by `ParseRegistryMirror` into the engine's `host[:port][/namespace]`
   registry location (the nested engine rejects URI schemes there), sets `insecure = true` for plain `http`, and
   rejects credentials, query, fragment, and any character outside `[A-Za-z0-9._-]`/`:`/`/`. The rendered TOML — and
   the raw Docker mirror URL — reach the container only through the quoted positional argument `$1`
   (`printf '%s' "$1"`, `--registry-mirror="$1"`); no configuration value is ever concatenated into script source.
4. **Thread safety.** `PodmanEngine` keeps a `sync.Mutex`-guarded `map[mainName]sidecarResources`. The map is
   lazily initialized so a zero-value engine remains usable.
5. **Cleanup returns errors and keeps ownership until settled.** Start paths set up `defer`-driven cleanup guarded
   by a success flag; gatekeeper paths thread a `cleanup func() error` out of the setup helper and `defer` it inside
   a per-gatekeeper method. Removal failures are aggregated with `errors.Join` and joined into the returned error of
   `StartDetached`/`runGatekeeper` instead of being discarded. The `main → sidecar → volumes` mapping is registered
   before the first resource exists and is dropped **only after every owned resource is confirmed removed**, so a
   partial or canceled teardown stays retryable through `RemoveContainer`. `rm -f -v` destroys sidecar-owned
   anonymous image-store volumes; already-absent resources are idempotent successes.
6. **`RunGatekeepers` refactor.** The per-gatekeeper body moves into `runGatekeeper` so `defer` cleanup is scoped to
   one gatekeeper; snapshot/restore and timeout semantics are moved verbatim. A caller-supplied
   `NestingStorageVolume` is cleared at this boundary so a persistent Work image store can never influence a gate.
7. **Readiness deadline.** `waitForSidecar` derives `context.WithTimeout(ctx, startup_timeout)` and passes it to
   every probe command, so a wedged `info` cannot outlive the deadline; a success observed after the deadline is
   rejected, and the last stderr is retained for the timeout error.
7. **Public API stability.** `BuildRunArgs(layout)` stays the only public run-args entry and delegates to
   `buildRunArgs(layout, "")`; all nesting branches are gated on a non-empty sidecar name.

## Thread Safety / Injection Decisions

- Volume names and sidecar names are validated before use; placeholders are generated from a hash of the container
  name, not user text.
- Probe environment uses only fixed `CONTAINER_HOST`/`DOCKER_HOST` values.
- `PodmanEngine.sidecars` is the only mutable shared state and is fully mutex-protected.

## Constitution Check (Principles I–VI)

- **I. Spec-First Delivery** — PASS. `spec.md`, `plan.md`, `tasks.md` authored before production edits; blueprint
  `docs/stage5/043-*.md` followed verbatim for package paths, exported names, constants and cleanup ordering.
- **II. Strict Test-Driven Development** — **PARTIAL / DISCLOSED DEVIATION**. The original delivery authored
  `podman_test.go` alongside the implementation; the "red" evidence recorded there was obtained by **mutating the
  already-written production code** (reverting `--network=container:` and env injection) and observing three
  lifecycle tests fail. That is regression-sensitivity evidence, **not** authentic tests-first Red, and QC round 1
  (QC-011) correctly flagged the earlier `PASS` claim as unsupported. It has been downgraded here.
  Authentic tests-first Red **was** used for every QC round 1 repair: `podman_nesting_qc_test.go` was added and run
  before any fix, and all ten of its tests failed for the documented reasons (bounded probe, late success,
  gatekeeper image store, cleanup retry ownership, rollback error reporting, gatekeeper cleanup errors, Docker
  mirror interpolation, anonymous volumes, absent-resource idempotency, Podman mirror registry location) before the
  corresponding production changes were made. Two supplementary tests (`TestParseRegistryMirror`,
  `TestDockerSidecarScriptInitializesRootlessEnvironment`) were written **after** their implementation as coverage
  and are not claimed as Red-first.
- **III. Pure Core & Real-Dependency Boundaries** — PASS. `BuildSidecarRunArgs`/`BuildRegistryMirrorTOML` are pure;
  all process execution stays behind `CommandRunner`; Tier 2 exercises real Podman-in-Podman under
  `//go:build integration`.
- **IV. Runtime Enforcement Over Prompt Trust** — PASS. Isolation is enforced by namespaces, named volumes, mount
  policy and probe gating, never by prompt text; cleanup is deterministic.
- **V. Single-Node & Distributed Parity** — PASS. Behavior lives in `PodmanEngine`, shared by `DispatchEngine` for
  both standalone and distributed modes; `Engine`/`DispatchEngine`/`HostEngine` are untouched.
- **VI. Research-First & Surgical Sizing** — PASS. Inspected `spec.go`, `podman.go`, `podman_test.go`,
  `podman_integration_test.go`, `dispatch.go`, `host.go`, `internal/sandbox/spec/schema.go`, `internal/planner/export.go`
  and `internal/actor/run/run_actor.go` before scoping; no `golden` capability is re-implemented; single runtime slice.

## Complexity Tracking

| Item | Why needed | Simpler alternative rejected because |
| --- | --- | --- |
| `buildRunArgs(layout, sidecarName)` private core | primary container must join the sidecar netns without changing the public API | adding an exported sidecar layout field would expand the `044` merge surface |
| Deterministic hash naming | `buildRunArgs` only knows the sidecar name | passing volume names would require extra exported fields |
| `042` prerequisite shim | branch starts from a base without `042` | duplicating the full `042` slice would collide on rebase; shim is exactly the domain type/field/constants/deep copy |

## QC Round 1 Reconciliation

Twelve issues (QC-001…QC-012) were raised. Runtime repairs:

| Issue | Resolution |
| --- | --- |
| QC-001 readiness deadline | `waitForSidecar` probes under a `startup_timeout`-bounded context and rejects late success |
| QC-002 Gatekeeper image store | `runGatekeeper` always passes an empty `NestingStorageVolume` |
| QC-003 cleanup retry ownership | mapping dropped only after full success; absent resources are idempotent |
| QC-004 swallowed cleanup errors | cleanup returns `error`; rollback/gatekeeper failures are joined into the result |
| QC-005 Docker mirror shell | mirror only via `--registry-mirror="$1"`; metacharacter mirrors rejected |
| QC-006 Podman mirror rejected | `ParseRegistryMirror` → `host[:port][/namespace]`, `insecure = true` for HTTP |
| QC-007 Docker entrypoint | `HOME`/`XDG_RUNTIME_DIR` initialized, launcher probed, `dockerd` fallback, `exit 127` |
| QC-008 anonymous volume leak | container removal uses `rm -f -v` |
| QC-009 integration client | primary image is the Podman-containing nested engine image |
| QC-010 integration ownership | full container/volume inventory baseline + delta, unrelated resources asserted present, fallback cleanup registered before start |

Documentation repairs (QC-011, QC-012) are recorded in `tasks.md` and `summary.md`.
