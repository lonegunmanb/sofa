# Tasks: Slice 137 — Sandbox Multi-Runtime Engine Core

**Feature**: `specs/137-sandbox-multi-runtime-engine-core/`
**Blueprint**: `docs/stage9/137-sandbox-multi-runtime-engine-core.md`
**Legend**: `TDD` = the test was written and observed **failing** before the implementation task that follows it.

## Phase 1 — Reconnaissance and spec-first artifacts

- [x] **T001** Read the authoritative blueprint (`docs/stage9/137-*.md`, Steps 1–5), the Track D
  constraints in `docs/stage9/README.md`, and §2–§4 of
  `docs/stage9/multi-runtime-sandbox-and-nested-virt-scheduling-design.md`; audited every existing
  `PodmanEngine` dispatch site (`run`, `exec`, `port`, `rm`, `inspect`, volume calls), the current
  `rm -f -v -t 2` cascade, and `sidecar.go`'s isolated-kernel rejection that still belongs to `140`.
- [x] **T002** Author `specs/137-sandbox-multi-runtime-engine-core/spec.md` (problem statement, US1–US6,
  FR-001..FR-013, NFR-001..NFR-003, out-of-scope) and `plan.md` (ledger design, Red→Green→Refactor
  table, design decisions, verification commands). (FR-001..FR-013)

## Phase 2 — Runtime → backend resolution primitives

- [x] **T003** (TDD) `internal/sandbox/runtime/backend_test.go`:
  `TestResolveContainerBackendMatrix` covers the empty/`podman` defaults (podman-only
  `SupportsRmTimeout` + `DisablePodmanHTTPProxy`), `docker`, plain `nerdctl`, `katacontainer`
  (`nerdctl` + `io.containerd.kata.v2` + `IsolatedKernel`), `gvisor` (`nerdctl` +
  `io.containerd.runsc.v1` + `--log-driver=none` + `RequiresDetachedExec` + `IsolatedKernel`), the
  `kirk` pass-through, unknown-runtime rejection, and that an explicit `--runtime-bin` overrides
  **only** `CLIBin`. Red observed: `undefined: ResolveContainerBackend`, `undefined: KataOCIRuntime`,
  `undefined: GVisorOCIRuntime`. (FR-002, FR-012)
- [x] **T004** (TDD) `backend_test.go`: `TestRequiresTCPPluginTransport` asserts
  `hostOS != "linux" || IsIsolatedKernelRuntime(rt)` across every host/runtime pair (linux podman =
  UDS, linux kata/gvisor = TCP, darwin/windows = TCP). (FR-003)
- [x] **T005** (TDD) `backend_test.go`: `TestNormalizePublishedLoopbackAddr` accepts every observed
  runtime port format (`[::]:49154`, `19500/tcp -> 0.0.0.0:55001`, `-> 127.0.0.1:55002`, trailing
  newlines, interpolation across lines) and rejects empty/malformed mappings with a descriptive
  error. (FR-004)
- [x] **T006** Implement `internal/sandbox/runtime/backend.go` verbatim from the blueprint:
  `KataOCIRuntime`, `GVisorOCIRuntime`, `ContainerBackend`, `ResolveContainerBackend`,
  `RequiresTCPPluginTransport`, `NormalizePublishedLoopbackAddr`. (FR-001..FR-004)

## Phase 3 — Multi-runtime dispatch inside the engine

- [x] **T007** (TDD) `podman_test.go`: `TestPodmanEngineMultiRuntimeDispatch` runs the same engine
  across all five runtimes and asserts the CLI binary, the `--runtime` OCI flag, `--log-driver=none`,
  the absence of podman-only flags for non-podman CLIs, and that isolated kernels publish `:19500` on
  loopback instead of mounting `/.sofa/plugin` (UDS stays for linux podman). (FR-005, FR-010)
- [x] **T008** `spec.go`: `buildRunArgs` resolves `ResolveContainerBackend(layout.Sandbox.Runtime, "")`
  and injects `ExtraRunFlags` + `--runtime <oci>` immediately after `run --rm`; the network guard and
  the `/.sofa/plugin` decision now come from `RequiresTCPPluginTransport`; `--http-proxy=false` is
  gated on `backend.DisablePodmanHTTPProxy`. (FR-005)
- [x] **T009** `podman.go`: `PodmanEngine` gains `explicitBin` + a per-instance `containers` ledger
  backed by the package-level `globalContainerBackends sync.Map`; added `effectiveExplicitBin`,
  `backendForSandbox`, `containerBin`, `rememberContainer`, `forgetContainer`,
  `lookupContainerBackend`, `rmSupportsTimeout`. (FR-006)
- [x] **T010** `podman.go`: thread the resolved CLI through `CreateVolume`, `RemoveVolume`,
  `ExecStream` (and therefore `Exec`), `ReapProcesses`, `Port`, `StartDetached`,
  `prepareNestingRunArgs`, `waitForSidecar`, `StartNodeContainer`, `NodeContainerLayout`, and
  `DetectPlatform` (probes only the explicit binary when configured, otherwise
  `podman`/`docker`/`nerdctl` per requested format). (FR-007, FR-012)

## Phase 4 — Ownership ledger and leak-free cleanup

- [x] **T011** (TDD) `podman_test.go`:
  `TestPodmanEngineCrossInstanceRemoveContainerNeverSilentlyLeaks` starts a container through one
  engine, then asks a *different* engine to remove it while the first CLI answers
  `no such container`, and asserts the owning CLI still performs the removal. (FR-008)
- [x] **T012** `podman.go`: `removeContainerWithVolumes` consults the ledger first, then falls back to
  an orphan sweep across every `podman`/`docker`/`nerdctl` on `PATH` (or the explicit bin) so an
  absent-resource answer from the wrong CLI can never short-circuit the owning CLI;
  `removeContainerWithBin` emits `rm -f -v -t 2` only when `SupportsRmTimeout` (podman);
  `releaseSidecarResources` and `removeVolumesWithBin` remove volumes with the owning CLI;
  `StartDetached` registers ownership before `run` and forgets it on start failure. (FR-006, FR-008)
- [x] **T013** `podman.go`: `Port` and `StartNodeContainer` route published addresses through
  `NormalizePublishedLoopbackAddr` (removing the ad-hoc `parseHostPort`). (FR-009)

## Phase 5 — gVisor detached gatekeeper

- [x] **T014** (TDD) `podman_test.go`:
  `TestPodmanEngineGVisorStandaloneGatekeeperUsesDetachedExec` covers (a) a gatekeeper with container
  nesting never falling back to a foreground `run --rm`, (b) captured stdout/exit code surviving the
  detached hop (`exec -i` result surfaced in `GatekeeperFailure`), and (c) the standalone path doing
  `run -d` → blocking keeper script → `exec -i` → synchronous `rm`. Red observed: podman was used
  instead of `nerdctl`, `-t 2` was present, gVisor still issued a single foreground `run`. (FR-011)
- [x] **T015** `podman.go`: `runGatekeeper` gained the `backend.RequiresDetachedExec` branch — start
  with `-d` via `prepareNestingRunArgs` (sharing the node container when nested), `exec -i
  /bin/sh -c NodeContainerBlockingScript`, then a **synchronous** `RemoveContainer` with a 5s
  `context.Background()` timeout *before* `snap.reconcileAndRestore`, guarded by
  `removed`/`detachedStarted` defers. (FR-011, US3, US4)
- [x] **T016** Delete the now-dead `parseHostPort` and the unused `strconv` import; keep the podman
  argument sequence byte-identical. (FR-013)

## Phase 6 — Regression and quality gates

- [x] **T017** `go test ./internal/sandbox/runtime/... -count=1` — whole package green, including
  `TestBuildRunArgsEmptyAllocationIsByteIdenticalToHEAD`, `TestPodmanEngineRemoveContainerCascadesSidecar`
  (`rm -f -v -t 2` preserved), `device_args_test.go`, and
  `TestPodmanEngineStartNodeContainerRunFailureLeavesNothingBehind`. (US6, NFR-001)
- [x] **T018** `go test -race ./internal/sandbox/runtime/... -count=1` for the six new tests — all
  subtests PASS under the race detector (`globalContainerBackends` is a `sync.Map`). (NFR-001)
- [x] **T019** `go vet ./...` clean and `go test ./... -count=1` green across the repository.
  (NFR-002)
- [x] **T020** `go run ./scripts/check-go-quality.go` exits 0. (NFR-002)
- [x] **T021** Scope audit: `git status --porcelain` touches only
  `internal/sandbox/runtime/{backend.go,backend_test.go,podman.go,podman_test.go,spec.go}`; zero
  changes under `internal/actor/*`, `internal/third_party/wontonsched`, `internal/harness/*`,
  `internal/worker/*`; no `ECDSA`/`P-256` material introduced (the RSA-4096 PKI lands in `139`).
  (FR-013, NFR-003)
- [x] **T022** Record the blueprint-vs-pre-`140` sidecar reconciliation: `sidecar.go` still rejects
  isolated-kernel outer runtimes, so the gVisor nesting case asserts the routing decision (`-d`,
  `nerdctl`, `--runtime io.containerd.runsc.v1`, `--log-driver=none`, never `run --rm`) and tolerates
  the pre-`140` sidecar error. Documented in `/.sofa/artifacts/summary.md`.
