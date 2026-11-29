# Tasks: Nested Container Sidecar Engine (`043-container-nesting-sidecar-engine`)

**Input**: `specs/043-container-nesting-sidecar-engine/spec.md`, `plan.md`
**Blueprint**: `docs/stage5/043-container-nesting-sidecar-engine.md`

## Phase 0: Prerequisite shim (`042` not merged on this branch)

- [x] T000 Add the minimal `042` declarations to `internal/sandbox/spec/schema.go` — `DefaultNestedPodmanImage`,
  `DefaultNestedDockerImage`, `DefaultNestingStartupTimeout`, `ContainerNestingSpec` (exact `json` tags),
  `SandboxConfig.ContainerNesting`, and `cloneSandboxConfig` deep copy — with no default derivation, validation,
  prompt, planner-export or docs changes.

## Phase 1: Tests first (Red Phase — MUST fail before implementation)

> **Disclosed deviation (QC-011).** Tasks T001–T009 were originally marked as a completed Red phase, but the tests
> were authored alongside the implementation. The recorded failures came from **mutating the finished production
> code**, which is regression-sensitivity testing, not tests-first Red. These checkboxes are retained as "work done"
> only; they are **not** evidence of Red-first TDD. Authentic Red-first evidence exists for the QC round 1 repairs in
> Phase 5.

- [x] T001 [US1] Add `TestBuildSidecarRunArgsPodmanMatrix` covering inner `podman`, `privileged=true` (`--privileged`),
  `--network <outer>`, `-p 127.0.0.1::19500` ownership, socket/tmp/storage mounts, nested resources, outer
  `--http-proxy=false`, `sh -euc` entrypoint, and `podman system service --time=0 unix:///.sofa/engine/engine.sock`.
  Run and confirm failure (undefined `BuildSidecarRunArgs` / `ContainerNestingSpec`).
- [x] T002 [US1] Add `TestBuildSidecarRunArgsUnprivilegedAndDocker` covering `privileged=false` security options +
  `/dev/fuse`, inner `docker` `dockerd-rootless.sh`, `--registry-mirror`, and outer podman `--http-proxy=false`.
- [x] T003 [US1] Add `TestBuildSidecarRunArgsRegistryMirrorTOML` asserting `BuildRegistryMirrorTOML` output and that
  the script writes via positional `$1` (no literal URL in the script body).
- [x] T004 [US1] Add `TestBuildSidecarRunArgsValidation` asserting fail-closed errors for invalid nesting runtime,
  blank/whitespace image, non-positive `startup_timeout`, non-http(s)/credentialed mirror, invalid volume/sidecar names.
- [x] T005 [US4] Add `TestPodmanEngineStartDetachedSidecarLifecycle` (recorded fake runner) asserting: two
  `volume create` calls, sidecar run before main run, readiness probe, main run args contain
  `--network=container:<sidecar>` + `sofa-sock-*:/.sofa/engine:rw` + `sofa-tmp-*:/tmp:rw` + injected
  `CONTAINER_HOST`/`DOCKER_HOST`/`TESTCONTAINERS_RYUK_DISABLED` before user `Env`, and `Port` redirects to sidecar.
- [x] T006 [US3] Add `TestPodmanEngineStartDetachedProbeTimeoutCleansUp` asserting a timeout error includes the last
  stderr and reverse cleanup removes main, sidecar and both volumes.
- [x] T007 [US3] Add `TestPodmanEngineRemoveContainerCascadesSidecar` asserting `RemoveContainer(main)` removes main,
  sidecar and both temp volumes, preserves the externally supplied `NestingStorageVolume`, and drops the map entry.
- [x] T008 [US2] Add `TestPodmanEngineRunGatekeepersSidecarLifecycle` asserting per-gatekeeper fresh sidecar with no
  image-store mount, start → probe → main run ordering, and sidecar/volume cleanup after the run with no leaks.
- [x] T009 Run `go test ./internal/sandbox/runtime/... -count=1` and confirm the new tests fail for the expected
  reasons (missing declarations), then proceed to Green. **Corrected (QC-011):** the observed failures came from
  mutating completed production code, not from a tests-first Red run.

## Phase 2: Implementation (Green Phase)

- [x] T010 [US1] Add `ContainerNestingSocketDir`/`ContainerNestingSocketPath`/`ContainerNestingSocketURI`,
  `SessionMountLayout.NestingStorageVolume`, `GatekeeperRunSpec.NestingStorageVolume`, and the `VolumeManager`
  interface (with `var _ VolumeManager = (*PodmanEngine)(nil)`) in `spec.go`.
- [x] T011 [US1] Create `sidecar.go` with `BuildSidecarRunArgs`, `BuildRegistryMirrorTOML`, `validateVolumeName`,
  `validateNestedRuntime`, `parseNestingStartupTimeout`, `validateRegistryMirror`, `nestingVolumeNames`,
  `nestingSidecarName`.
- [x] T012 [US4] Refactor `BuildRunArgs` into `buildRunArgs(layout, sidecarName)` with the public wrapper preserving
  byte-identical output when the sidecar name is empty; add `--network=container:<sidecar>`, no `-p`, sock/tmp mounts,
  and injected env before user env.
- [x] T013 [US4] Implement `PodmanEngine` volume lifecycle (`CreateVolume`/`RemoveVolume`/`removeVolumes`),
  sidecar-aware `StartDetached`, `waitForSidecar` probe, `Port` redirect, cascading `RemoveContainer`, and mutex-guarded
  `sidecars` map.
- [x] T014 [US2] Extract `runGatekeeper` and add `prepareRunArgs` so `RunGatekeepers` starts/probes a fresh sidecar
  per gatekeeper and defers reverse cleanup on every path, preserving snapshot/restore semantics.

## Phase 3: Tier 2 integration

- [x] T015 Add `//go:build integration` nested-engine tests with graceful skips (missing `podman`, failing
  `podman info`, unpullable image) covering nested `podman run --rm` echo, shared `/tmp` and `/workspace` binds, inner
  `-p 18080:18080` reachable at `127.0.0.1:18080`, and post-`RemoveContainer` leak assertions. **Reworked per QC-009/010
  (T027/T028).** Status: compiles and **skips** in this environment (`podman` is not installed); the runtime behavior
  is therefore **unverified**.

## Phase 4: Verification (Refactor while green)

- [x] T016 Run `gofmt -l .` (empty), `go vet ./...`, `go vet -tags integration ./...`, `go test ./... -count=1`, and
  `go test ./internal/sandbox/runtime/... ./internal/sandbox/spec/... -count=1`.
- [x] T017 Write `specs/043-container-nesting-sidecar-engine/summary.md` with files changed, exported API for `044`,
  naming/cleanup guarantees, TDD evidence, gate results, integration status, and shim location. **Rewritten per
  QC-012 (T029)** to match the delivered implementation; the original version overstated mirror handling and cleanup
  guarantees.

## Phase 5: QC round 1 repairs (authentic Red → Green)

Every task below was executed in order: the listed test was added and run against the **unmodified** implementation,
its failure was observed, and only then the production fix was applied.

- [x] T018 [QC-001] Add `TestStartDetachedBoundsProbeByStartupDeadline` and
  `TestStartDetachedRejectsLateProbeSuccess`; observe a 5 s wedged probe and an accepted late success.
  Fix: `waitForSidecar` probes under `context.WithTimeout(ctx, startup_timeout)`, rejects post-deadline success,
  keeps the last stderr, and still honors caller cancellation.
- [x] T019 [QC-002] Add `TestRunGatekeeperIgnoresWorkImageStore` (inspects complete `source:target` mount pairs) and
  assert the existing lifecycle test forwards a Work store; observe the store being mounted. Fix: `runGatekeeper`
  always passes an empty `NestingStorageVolume`.
- [x] T020 [QC-003] Add `TestRemoveContainerRetainsOwnershipAcrossFailedCleanup`; observe ownership dropped before a
  successful cleanup. Fix: `releaseSidecarResources` drops the mapping only after every owned resource is removed.
- [x] T021 [QC-003/004] Add `TestStartDetachedIgnoresAbsentResources`; observe teardown failing on already-absent
  resources. Fix: `isAbsentResource` + idempotent `removeContainerWithVolumes`/`removeVolumes`.
- [x] T022 [QC-004] Add `TestStartDetachedRollbackReportsCleanupFailure` and
  `TestRunGatekeepersReportsCleanupFailure`; observe rollback/gatekeeper removal errors being discarded. Fix:
  `cleanup func() error` with `errors.Join` into the operation result.
- [x] T023 [QC-005] Add `TestDockerSidecarNeverInterpretsMirror`; observe the URL interpolated into script source.
  Fix: `--registry-mirror="$1"` plus rejection of metacharacter mirrors.
- [x] T024 [QC-006] Add `TestBuildSidecarRunArgsPodmanMirrorIsRegistryLocation`; observe `location = "https://…"`.
  Fix: `ParseRegistryMirror` translation + `insecure = true` + TOML delivered via `$1`.
- [x] T025 [QC-008] Add `TestRemoveContainerDestroysAnonymousVolumes`; observe `rm` without `-v`. Fix: `rm -f -v`.
- [x] T026 [QC-007] Add `TestDockerSidecarScriptInitializesRootlessEnvironment` **and**
  `TestParseRegistryMirror` (supplementary coverage written after the fix; not claimed as Red-first).
- [x] T027 [QC-009] Rework the Tier 2 primary image to the Podman-containing nested engine image so the nested
  client actually exists; document that it remains unverified where no runtime is installed.
- [x] T028 [QC-010] Rework Tier 2 ownership: full container/volume inventory baseline + delta, unrelated resources
  asserted present, bounded fallback cleanup registered before startup.
- [x] T029 [QC-011/012] Correct `plan.md`/`tasks.md` Red claims and rewrite `summary.md` and
  `/.sofa/artifacts/summary.md` to match the delivered behavior and the actual verification results.
