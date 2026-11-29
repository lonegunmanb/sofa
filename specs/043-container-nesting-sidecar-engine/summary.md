# Slice 043 — Implementation Summary (QC round 1 revision)

`043-container-nesting-sidecar-engine`: nested-container Sidecar engine, shared Pod network
namespace, named/anonymous volume lifecycle. `042` (schema defaults/validation/prompt/planner
export/docs) and `044` (trusted-repo, dual-directory runner, cross-round store wiring) are out of
scope and untouched.

## Files changed

| File | Change |
| --- | --- |
| `internal/sandbox/runtime/sidecar.go` | **new** — `ContainerNesting*` naming helpers, `BuildSidecarRunArgs`, `ParseRegistryMirror`, `BuildRegistryMirrorTOML`, podman + rootless-docker entrypoint scripts, probe argv, validators |
| `internal/sandbox/runtime/spec.go` | `ContainerNestingSocketDir/Path/URI`, `SessionMountLayout.NestingStorageVolume`, `GatekeeperRunSpec.NestingStorageVolume`, `VolumeManager`, `BuildRunArgs` → `buildRunArgs(layout, sidecarName)` wrapper |
| `internal/sandbox/runtime/podman.go` | `CreateVolume`/`RemoveVolume`, sidecar registry, bounded `waitForSidecar`, `prepareNestingRunArgs`, `releaseSidecarResources`, `removeContainerWithVolumes`, nesting-aware `StartDetached`/`Port`/`RemoveContainer`, `runGatekeeper` extraction |
| `internal/sandbox/runtime/podman_test.go` | nesting Tier 1 tests, updated for the QC repairs |
| `internal/sandbox/runtime/podman_nesting_qc_test.go` | **new** — 12 QC regression tests + `nestingToggleRunner` |
| `internal/sandbox/runtime/podman_integration_test.go` | two `//go:build integration` nesting tests, ownership-aware inventory/delta helpers |
| `internal/sandbox/spec/schema.go` | minimal `042` prerequisite shim (declarations only) |
| `specs/043-container-nesting-sidecar-engine/{spec,plan,tasks,summary}.md` | slice artifacts |

Untouched: `Engine`, `DispatchEngine`, `HostEngine`, `internal/git/cli.go`,
`internal/worker/runner/nesting_workspace.go`, `prompt_contract.go`, planner export.

## Exported API `044` may rely on

```go
const (
    ContainerNestingSocketDir  = "/.sofa/engine"
    ContainerNestingSocketPath = "/.sofa/engine/engine.sock"
    ContainerNestingSocketURI  = "unix:///.sofa/engine/engine.sock"
)

type VolumeManager interface {
    CreateVolume(ctx context.Context, sandbox sandboxspec.SandboxConfig, name string) error
    RemoveVolume(ctx context.Context, sandbox sandboxspec.SandboxConfig, name string) error
}
var _ VolumeManager = (*PodmanEngine)(nil)

type SessionMountLayout struct { /* … */ NestingStorageVolume string }
type GatekeeperRunSpec struct { /* … */ NestingStorageVolume string }

func BuildRunArgs(layout SessionMountLayout) ([]string, error)
func BuildSidecarRunArgs(layout SessionMountLayout, sidecarName, sockVol, tmpVol string) ([]string, error)
func ParseRegistryMirror(raw string) (location string, insecure bool, err error)   // new this round
func BuildRegistryMirrorTOML(mirror string) (string, error)                        // signature changed this round
```

`BuildRunArgs(layout)` is byte-identical to the pre-slice output when nesting is disabled. The
`BuildRegistryMirrorTOML` signature changed from `string` to `(string, error)` so an invalid mirror
fails closed instead of rendering unusable TOML — any `044` caller must handle the error.

## Naming and cleanup guarantees

- Names derive deterministically from the primary container name:
  `sofa-sc-<sha256[:12]>`, `sofa-sock-<sha256[:12]>`, `sofa-tmp-<sha256[:12]>`; every name is
  validated against `^[a-zA-Z0-9][a-zA-Z0-9_.-]*$` before any CLI call.
- Teardown order is always main → sidecar → sock volume → tmp volume. Containers are removed with
  `rm -f -v`, which also destroys sidecar-owned anonymous volumes (disposable image stores).
- Ownership of the `main → sidecar → volumes` mapping is registered before the first resource exists
  and released **only after every owned resource is confirmed removed**. A partial or canceled
  teardown returns a joined error and stays retryable via `RemoveContainer(main)`.
- Already-absent resources are idempotent successes (markers: `no such container/volume/object`,
  `does not exist`, `not found`).
- Removal errors during startup rollback and Gatekeeper cleanup are aggregated with `errors.Join`
  and propagated; `RunGatekeepers` returns both the `*GatekeeperFailure` and the cleanup error when
  both occur.
- `NestingStorageVolume` is caller-owned and is **never** removed. It is also forced empty at the
  Gatekeeper boundary so a persistent Work image store cannot influence a gate.
- Readiness: the probe polls every 250 ms under a `startup_timeout`-bounded context; a result
  observed after the deadline is rejected, and the timeout error carries the last stderr.

## TDD evidence

- **Original delivery (disclosed deviation, QC-011):** tests were authored alongside the
  implementation; the recorded "red" came from mutating completed production code. `plan.md` and
  `tasks.md` now label this as regression-sensitivity testing, not tests-first Red.
- **QC round 1 (authentic Red → Green):** `podman_nesting_qc_test.go` was added first and run against
  the unmodified implementation — all ten fix-targeted tests failed before any repair
  (`TestStartDetachedBoundsProbeByStartupDeadline` observed a 5.01 s wedged probe on a 1 s budget;
  `TestStartDetachedRejectsLateProbeSuccess` observed the late success being accepted;
  `TestRunGatekeeperIgnoresWorkImageStore` observed the Work store mounted; the mirror tests observed
  the URL interpolated into script source and `location = "https://…"` in the TOML; the cleanup tests
  observed dropped ownership, discarded errors, and `rm` without `-v`).
- `TestParseRegistryMirror` and `TestDockerSidecarScriptInitializesRootlessEnvironment` were written
  **after** their implementation and are supplementary coverage, not Red-first.

## Verification

| Gate | Result |
| --- | --- |
| `gofmt -l .` | empty |
| `go vet ./...` | pass |
| `go vet -tags integration ./...` | pass |
| `go test ./... -count=1` | pass (every package) |
| `go test ./internal/sandbox/runtime/ ./internal/sandbox/spec/ -count=1` | pass |
| `go test ./internal/sandbox/runtime/ -race -count=1` | pass |

### Integration tests

Both nesting tests **compile and vet** under `-tags integration` but **SKIP** here:
`podman is not installed: exec: "podman": executable file not found in $PATH`.

Consequently **unverified** in this environment: real Podman-in-Podman sidecar startup, nested image
pull/run, shared `/tmp` and `/workspace` visibility, inner `-p 18080` loopback reachability, Docker
rootless sidecar launch, and the real anonymous/image-store volume lifecycle. Only the argument
rendering, lifecycle sequencing, and cleanup bookkeeping are covered by fakes.

Pre-existing and unrelated: the package's older pre-043 integration tests do not probe for `podman`,
so they fail on a host without a runtime. They were left unchanged.

## `042` prerequisite shim

`042` is not merged on this branch, so declarations were added to
`internal/sandbox/spec/schema.go` at exactly the places `042` specifies — nothing else:

- `DefaultNestedPodmanImage`, `DefaultNestedDockerImage`, `DefaultNestingStartupTimeout` (beside the
  other runtime constants),
- `ContainerNestingSpec{Runtime, Image, Privileged, StartupTimeout, RegistryMirror, Resources}` with
  the `042` field order and `json` tags,
- `SandboxConfig.ContainerNesting` as the last field,
- the `cloneSandboxConfig` deep copy of `ContainerNesting`.

No default derivation, validation rules, prompt injection, planner export, or docs edits were added.
A later three-way rebase should dedupe these declarations rather than conflict on them.

## Limitations

- Podman registry mirrors support exactly one mirror and are rendered into
  `registries.conf.d/99-sofa-mirror.conf`; the implicit upstream registry is always `docker.io`.
- Docker mirror support depends on the image providing `dockerd-rootless.sh` (preferred) or
  `dockerd`; the declared `docker:27-dind-rootless` image is assumed to provide the former and this is
  **not** runtime-verified here.
- `NestingStorageVolume` is caller-owned: the engine mounts it but never creates or removes it, and
  reusable cross-round stores are `044`'s responsibility.
- Port publication is `127.0.0.1::19500` only, matching `ContainerPluginPort`.
