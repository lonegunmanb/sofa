# Feature Specification: Decouple and extract the multi-runtime sandbox engine into `nib/sandbox/runtime`

**Feature Branch**: `180-decouple-and-move-nib-sandbox-runtime`

**Created**: 2026-12-12

**Status**: Approved

**Input**: `docs/stage12/README.md`, `docs/stage12/nib-substrate-extraction-design.md`,
`docs/stage12/180-decouple-and-move-nib-sandbox-runtime.md`, `.specify/memory/constitution.md`,
`scripts/check-go-quality.go`, `tools/linters/nibboundary/analyzer.go`.

## Scope

Slice 180 is one structural-before-behavioral step of the Stage 12 `nib` extraction:

1. Remove the two remaining domain couplings of `internal/sandbox/runtime`:
   - the `internal/git` `Adapter` field/constructor default is replaced by a narrow, pure
     consumer-side `WorkspaceGit` interface and a `ChangedPath` DTO owned by `nib`;
   - the `internal/worker/spec.GatekeeperConfig` field/parameter type is replaced by a pure
     `GatekeeperConfig` DTO owned by `nib`.
2. Move every production file of the multi-runtime container engine (`podman`, `docker`,
   `nerdctl`, `katacontainer`, `gvisor`, `host`, RSA-4096 mTLS nested Docker sidecar,
   `StreamingEngine`, out-of-band `ToolIPCDir` mounts, device used) into `nib/sandbox/runtime`.
3. Keep `internal/sandbox/runtime` as a transition facade of **real Go type aliases**
   (`type X = nibpkg.X`) and function forwarding, plus the two sofa-only constructor defaults that
   inject `internal/git.NewCLIAdapter` when no `WorkspaceGit` is supplied.

Out of scope: no container security invariant changes (unprivileged primary container, RSA-4096
mTLS only, Kata `driver` routing, GPU `withHostDeviceEnv` isolation, five-step sidecar teardown),
no `internal/git` or `internal/worker/runner` behavior changes, no `web/**`, no REST/WS/MCP/CLI
contract changes, no `.sofaplan`/TLA+ changes, and no touch of the parallel-branch areas
(`internal/daprhost`, `internal/actor/**`, `internal/actorrt`, `internal/actorspec`,
`internal/specgen`, `internal/artifact`, `internal/checkpoint`).

## Definitions

- **nib**: the domain-agnostic distributed-DAG substrate at
  `github.com/lonegunmanb/sofa/nib/...`, which must never import `sofa/internal/...`,
  `sofa/cmd/...` or `sofa/tools/...` (`[NIB001]`).
- **Real type alias**: `type X = nibpkg.X`; never `type X nibpkg.X`.
- **Consumer-side interface**: an interface declared by the consuming package naming only the
  methods it calls, so the producer (`internal/git`) decouples with no call-site rewrite.
- **Facade package**: an `internal/...` package that only re-exports nib symbols and keeps the
  sofa-only defaults.

## User Scenarios & Testing

### User Story 1 — Sandbox engine is reusable outside sofa (Priority: P1)

A downstream engine (`r42`) can construct and drive the host and multi-runtime container engines
without importing `sofa/internal`.

**Acceptance**: `go list -f '{{.Imports}}' ./nib/sandbox/runtime` contains no `sofa/internal/...`
path, and the moved engine suite passes.

### User Story 2 — Git coupling is inverted at the consumer boundary (Priority: P1)

The engine needs only `StatusPaths` and `RevertPaths` from a Git workspace. `internal/git.Adapter`
continues to satisfy the engine with zero behavioral change.

**Acceptance**: `nib/sandbox/runtime.WorkspaceGit` declares exactly those two methods;
`internal/git.ChangedPath` is a real alias of the nib DTO; `git.Adapter` values are accepted by
`PodmanEngineOptions.GitAdapter` / `HostEngineOptions.GitAdapter` without conversion.

### User Story 3 — Gatekeeper config is a pure DTO (Priority: P1)

`GatekeeperConfig` no longer lives in a sofa domain package as seen by the engine.

**Acceptance**: `nib/sandbox/runtime.GatekeeperConfig` is the single struct definition;
`internal/worker/spec.GatekeeperConfig` is a real alias and its decoding/validation behavior is
unchanged.

### User Story 4 — sofa behavior is preserved (Priority: P1)

Every existing sofa caller, CLI path, REST/WS payload, `.sofaplan`, MCP tool and TLA+ contract is
unchanged. The facade constructors keep the historical default `git` CLI adapter so host/container
gatekeepers that require a clean worktree behave exactly as before.

**Acceptance**: `go build ./...`, `go vet ./...`, `go test ./... -count=1`, `nibboundary ./nib/...`
and `go run ./scripts/check-go-quality.go` all pass with no forbidden directory modified.

## Requirements

- **FR-001**: `nib/sandbox/runtime` MUST compile with only `nib/...`, `pkg/...` and standard-library
  imports.
- **FR-002**: `WorkspaceGit` MUST be defined in `nib/sandbox/runtime` with `StatusPaths` and
  `RevertPaths` using the nib-owned `ChangedPath` DTO.
- **FR-003**: `internal/git.ChangedPath` MUST be `type ChangedPath = sandboxruntime.ChangedPath`
  (real alias, identical fields `Path`, `OldPath`, `Untracked`).
- **FR-004**: `nib/sandbox/runtime.GatekeeperConfig` MUST carry the same fields and `Clone` method;
  `internal/worker/spec.GatekeeperConfig` MUST be a real alias.
- **FR-005**: `internal/sandbox/runtime` MUST re-export every previously exported type, constant and
  function through real aliases/forwarders.
- **FR-006**: sofa-only default Git adapters MUST be injected by the `internal/sandbox/runtime`
  `NewPodmanEngine` / `NewHostEngine` forwarders, keeping prior behavior.
- **FR-007**: Tests that depend on packages not yet moved (`internal/harness/runtime` via
  `multi_runtime_integration_test.go`) MAY stay in `internal/sandbox/runtime`; every other test
  moves with the engine.
- **FR-008**: No container security invariant, container CLI argument, timeouts, TLS generation or
  cleanup ordering may change.

## Key Entities

- `WorkspaceGit`, `ChangedPath`, `GatekeeperConfig`, `PodmanEngine`, `HostEngine`,
  `DispatchEngine`, `SessionMountLayout`, `NodeContainerSpec`, `SidecarTLSBundle`,
  `StreamingEngine`, `Engine`, `VolumeManager`.

## Success Criteria

- **SC-001**: `nibboundary` reports zero `[NIB001]` findings for `./nib/...`.
- **SC-002**: All existing tests pass, including the moved engine unit suites.
- **SC-003**: `git diff --stat` shows no change under `web/**` or the parallel-branch directories.
- **SC-004**: Every `internal` façade declaration uses `=` aliases (no defined-type copies).
