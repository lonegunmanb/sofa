# Tasks: Slice 140 — Isolated-Kernel RSA-4096 mTLS Sidecar, Prompt Adaptation and Tier 2 E2E

**Feature**: `specs/140-isolated-kernel-mtls-sidecar-prompt-and-tier2-e2e/`
**Blueprint**: `docs/stage9/140-isolated-kernel-mtls-sidecar-prompt-and-tier2-e2e.md`
**Legend**: `TDD` = the test was written and observed **failing** before the implementation task.

## Phase 1 — Reconnaissance and spec-first artifacts

- [x] **T001** Read the blueprint Steps 1–5 verbatim plus `docs/stage9/README.md` §Track D and
  `docs/stage9/multi-runtime-sandbox-and-nested-virt-scheduling-design.md` §1–§5; re-read every
  target source (`sidecar.go`, `sidecar_tls.go`, `spec.go`, `podman.go`, `backend.go`,
  `prompt_contract.go`) and the passed slice 139 two-phase `PrepareSidecarTLSBundle` /
  `ActivateServerCert` PKI.
- [x] **T002** Author `spec.md` (problem statement, US1–US7, FR-001..FR-011, NFR-001..NFR-005,
  out-of-scope) and `plan.md` (9-file plan, architecture, Red→Green→Refactor steps, decisions,
  risks).

## Phase 2 — Tier 1 container-nesting lifecycle (TDD)

- [x] **T003** (TDD) `internal/sandbox/runtime/podman_test.go`:
  `TestIsolatedKernelContainerNestingLifecycleAndRollback` (table over `katacontainer` + `gvisor`,
  `NestingStorageVolume: "sofa-work-store-abc"`) asserting the full sidecar CLI sequence
  (`network create sofa-net-<suffix>` → `volume create sofa-tmp-<suffix>` → `run -d … --cap-add all
  --security-opt seccomp=unconfined`), zero `--privileged`/`/dev/fuse`, the Kata 64G sparse ext4
  loop contract (`/.sofa/docker-backing:rw`, no direct `/var/lib/docker` host mount, `truncate -s
  64G`, `e2fsck -pf`, `dind dockerd` without `--iptables=false`), the gVisor
  `--log-driver=none --runtime io.containerd.runsc.v1 --tmpfs /var/lib/docker:exec` contract,
  primary-sandbox `--network sofa-net-<suffix>` + `-p 127.0.0.1::19500` +
  `DOCKER_HOST/DOCKER_TLS_VERIFY/DOCKER_CERT_PATH/SOFA_NESTING_HOST/TESTCONTAINERS_*`,
  `Port()` routing to the primary container, the five-step reverse teardown and the
  primary-`run`-failure rollback. Red observed:
  `container nesting sidecar requires runtime podman, docker, or nerdctl (got "katacontainer"/"gvisor")`.
- [x] **T004** `internal/sandbox/runtime/sidecar.go`: add `nestingNetworkName`,
  `buildIsolatedSidecarScript` (dynamic `waitTicks` from `startup_timeout`, Kata cgroup-v2/`/proc/sys`
  remount prelude, `mknod` loop devices + 64G sparse `ext4` self-healing mount with `tmpfs`
  fallback warning, `dind dockerd` wrapper with `dockerd` fallback, gVisor
  `--iptables=false --ip6tables=false`), `BuildIsolatedSidecarRunArgs` and
  `isolatedSidecarProbeArgs` (exact 10-element `0600` probe argv). (FR-001..FR-005)
- [x] **T005** `internal/sandbox/runtime/spec.go`: `isolatedNestingAttach`, `buildRunArgsWithNesting`
  (zero-privilege primary, `--network`, still `-p 127.0.0.1::19500`, isolated `-e` entries injected
  before `HandshakeEnv`, client PKI + tmp volume mounted immediately before `workspaceMounts` so
  `/workspace/.git:ro` stays last). (FR-006)
- [x] **T006** `internal/sandbox/runtime/podman.go`: extended `sidecarResources`
  (`networkName`/`tlsOuterDir`/`isolatedBridge`), `createNetwork`/`removeNetwork`,
  `prepareNestingRunArgs` isolated dispatch, `prepareIsolatedNestingRunArgs`
  (`PrepareSidecarTLSBundle` → store/remember → network → tmp volume → run → inspect-IP poll →
  `ActivateServerCert` → probe poll → `buildRunArgsWithNesting`), `Port()` gated by
  `!res.isolatedBridge`, and the five-step reverse `releaseSidecarResources` with `/workspace`
  `UID 0` ownership hand-back. (FR-007, FR-008)
- [x] **T007** Green: `go test ./internal/sandbox/runtime/... ./internal/worker/runner/... -count=1`
  passes with the new lifecycle test (54s / 1.9s).

## Phase 3 — System prompt adaptation (TDD)

- [x] **T008** (TDD) `internal/worker/runner/prompt_contract_test.go`:
  `TestBuildWorkRuntimeContractPromptContainerNestingIsolatedKernel` and
  `TestBuildQCRuntimeContractPromptContainerNestingIsolatedKernel` (kata/gvisor) requiring
  `DOCKER_TLS_VERIFY=1`, `DOCKER_CERT_PATH=/.sofa/engine-tls`, `$SOFA_NESTING_HOST:<port>`,
  `TESTCONTAINERS_HOST_OVERRIDE` and **no** `unix:///.sofa/engine/engine.sock`. Red observed: the
  prompt still emitted the UDS `DOCKER_HOST`. Existing podman/docker prompt tests left byte-identical.
- [x] **T009** `internal/worker/runner/prompt_contract.go`: `renderContainerNestingSection(
  sandboxRuntime, layout, nesting)` with a unified isolated-kernel branch and
  `nestedEngineTCPPort = 2376`; both call sites updated; UDS branches untouched. (FR-009)

## Phase 4 — Tier 2 live runtime E2E and HCL contract (TDD)

- [x] **T010** `internal/sandbox/runtime/testdata/capprobeplugin/main.go`: minimal
  `harnessplugin.Serve` + `UnimplementedAgentHarnessServer` + `GetCapabilities` returning
  `HarnessName: "capprobe"`; verified to build with `CGO_ENABLED=0 GOOS=linux`.
- [x] **T011** `internal/sandbox/runtime/multi_runtime_integration_test.go` (`//go:build integration`,
  `package runtime_test`): `TestMultiRuntimeNodeContainerLifecycle` (docker / nerdctl /
  katacontainer / gvisor: real `StartNodeContainer`, `uname -a` kernel-isolation assertions,
  `Port`, in-container `RunGatekeepers`, `StopNodeContainer`, zero residue),
  `TestMultiRuntimeIsolatedKernelHarnessPluginRoundTrip` (cross-compiled probe plugin mounted at
  `/.sofa/harness/work`, `NewExecContainerOpener` with `UseTCPPlugin`/`HostPluginPort`, real
  RSA-4096 `:19500` `GetCapabilities`), and `TestMultiRuntimeIsolatedKernelNestedDockerGrandchild`
  (`docker info --format '{{.Driver}}'` == `overlay2`, Kata 64G `docker.ext4` vs gVisor `tmpfs`
  `/var/lib/docker`, offline `docker load` + real `docker run --rm … echo nested-ok`). Every subtest
  `t.Skipf`s when the CLI / OCI runtime / image is absent, so `go test ./...` stays
  zero-external-dependency. (FR-010)
- [x] **T012** Fixed the pre-existing `-tags integration` build rot in `podman_integration_test.go`
  (`AllocatedDevices` is `[]sandboxspec.AllocatedDevice`, CDI flag is `--device nvidia.com/gpu=<id>`)
  so the Tier 2 file compiles: `go vet -tags integration ./internal/sandbox/runtime/...` is clean and
  `go test -tags integration -run TestMultiRuntime ./internal/sandbox/runtime/` skips cleanly.
- [x] **T013** `docs/hcl-contract.md`: `sandbox.runtime` enum extended with `"katacontainer" |
  "gvisor"`, isolated `network = "bridge"` rule with its exact Plan-time error, `container_nesting`
  default/matrix rows for isolated kernels (inner runtime forced to `docker`, image `docker:27-dind`,
  `privileged` ignored), the zero-`--privileged` red line, a new "隔离内核双沙箱契约" section
  freezing the `sofa-net-<hash>` bridge + RSA-4096 `:2376` mTLS sidecar orchestration and five-step
  teardown, the isolated prompt contract, and the `cpu.nested_virt` node attribute whitelist note.
  (FR-011)

## Phase 5 — Verification gate

- [x] **T014** `gofmt -s -w ./internal/sandbox/runtime ./internal/worker/runner` → no diffs.
- [x] **T015** `go vet ./...` and `go vet -tags integration ./internal/sandbox/runtime/...` → clean.
- [x] **T016** `git diff --exit-code internal/actor/ internal/third_party/wontonsched/` → untouched
  (guardrail honoured).
- [x] **T017** `go test -v -race ./internal/sandbox/runtime/... ./internal/worker/runner/... -count=1`
  and `go test ./... -count=1` → green.
- [x] **T018** `go run ./scripts/check-go-quality.go` → passes.
- [x] **T019** Wrote the change summary to `/.sofa/artifacts/summary.md`.
