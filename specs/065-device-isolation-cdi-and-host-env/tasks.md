# Tasks: Slice 065

Legend: `[ ]` pending, `[x]` done. Every story lists failing RED tests strictly before the GREEN
implementation tasks. TDD evidence (failure output) is recorded in the checkpoint diary.

## US1 — CDI per-device flags on container runtimes

- [x] RED T1.1 `internal/sandbox/runtime/device_args_test.go`: `BuildRunArgs` renders
  `--device nvidia.com/gpu=0 --device nvidia.com/gpu=1` in allocation order for two
  `nvidia`/`gpu` devices.
- [x] RED T1.2 Same file: empty `AllocatedDevices` produces exactly the `HEAD` arg list (pinned
  literal fixture) and no `--device`.
- [x] RED T1.3 Same file: `apple`/`gpu` allocation produces no `--device`.
- [x] RED T1.4 Same file: ids containing `=`, `"`, `;`, `'`, space are rejected with an error.
- [x] RED T1.5 Same file: `BuildSidecarRunArgs` renders the same per-device flags, before image.
- [x] RED T1.6 Same file: unset `Resources` never yields `--cpus`/`--memory`.
- [x] GREEN T1.7 `sandbox/spec/schema.go`: add `AllocatedDevice`.
- [x] GREEN T1.8 `sandbox/runtime/spec.go`: `AllocatedDevices` on `SessionMountLayout` +
  `NodeContainerSpec`; `deviceRunArgs` validator; append in `buildRunArgs`.
- [x] GREEN T1.9 `sandbox/runtime/sidecar.go`: append in `BuildSidecarRunArgs`.
- [x] GREEN T1.10 `sandbox/runtime/podman.go`: propagate through `NodeContainerLayout` and
  `runGatekeeper`.
- [x] REFACTOR T1.11 Extract the shared validator/emitter; rerun T1.1–T1.6.

## US2 — Linux host `CUDA_VISIBLE_DEVICES` isolation

- [x] RED T2.1 `internal/sandbox/runtime/host_test.go`: `HostDeviceEnv` matrix (linux two ids,
  linux none, linux apple, darwin, windows).
- [x] RED T2.2 Same file: `WithHostDeviceEnv` replaces an inherited value case-insensitively and
  keeps unrelated entries.
- [x] GREEN T2.3 `sandbox/runtime/host.go`: implement both helpers.
- [x] GREEN T2.4 `sandbox/runtime/host.go`: apply overlay in `HostEngine.RunGatekeepers`.
- [x] GREEN T2.5 `sandbox/runtime/spec.go`: `GatekeeperRunSpec.AllocatedDevices`.

## US3 — Runner plumbing

- [x] RED T3.1 `internal/worker/runner/host_launcher_test.go`: `HostSessionLauncher.Launch`
  passes exactly one `CUDA_VISIBLE_DEVICES` from the lease, and `""` when none.
- [x] RED T3.2 `internal/worker/runner/device_passthrough_test.go`: the end-to-end runner test
  forwards `NodeExecutionRequest.AllocatedDevices` to `NodeContainerSpec` and every
  `SessionMountLayout` / `GatekeeperRunSpec`; container `RunArgs` contain the CDI flags.
- [x] GREEN T3.3 `worker/runner/types.go`: `NodeExecutionRequest.AllocatedDevices`.
- [x] GREEN T3.4 `worker/runner/node_container.go`: forward into `NodeContainerSpec`.
- [x] GREEN T3.5 `worker/runner/worker_runner.go`: set on every `SessionMountLayout` and the
  `GatekeeperRunSpec`; `withHostDeviceEnv` overlays `HostDeviceEnv` on both host tool-exec sites.
- [x] RED T3.6a `worker/runner/device_passthrough_test.go`:
  `TestExecuteMergeCandidateForwardsAllocatedDevices` asserts the merge gatekeeper
  `GatekeeperRunSpec` receives the merge lease allocation, and
  `TestExecuteMergeCandidateWithoutAllocationKeepsGatekeepersUnaltered` asserts the additive
  contract (QC-002).
- [x] GREEN T3.6b `worker/runner/types.go` + `merge_primitive.go` +
  `worker/daemon/daemon.go` (`RunMergeCandidateRequest`): transport and forwarding, plus the single
  producer line in `actor/merge/actor.go` (see R10).
- [x] N/A T3.7 `worker/runner/host_qc.go`: not applicable — the file holds no
  `GatekeeperRunSpec`/`SessionMountLayout`; QC gatekeeper env is applied centrally in
  `HostEngine.RunGatekeepers` (see R9/D3).
- [x] GREEN T3.8 `worker/runner/host_launcher.go`: apply `WithHostDeviceEnv` to the base env.

## US4 — Control-plane and daemon passthrough

- [x] RED T4.1 `internal/actor/node/device_passthrough_internal_test.go`:
  `buildDaemonStartNodeRequest` copies `SlotLease.AllocatedDevices` into
  `DispatchSpec.AllocatedDevices`.
- [x] RED T4.2 `internal/worker/daemon/device_passthrough_test.go`: `StartNodeRequest` devices
  reach `NodeExecutor.ExecuteNode`; omitted stays `nil`.
- [x] GREEN T4.3 `actor/registry/types.go`: fields on `SlotLease` and `ClaimSlotResp`.
- [x] GREEN T4.4 `actor/node/types.go` + `actor.go`: `DispatchSpec` field, clone, request build.
- [x] GREEN T4.5 `worker/daemon/daemon.go`: `StartNodeRequest` field + forward to runner.
- [x] RED T4.6 `worker/daemon/device_passthrough_test.go`: `OneShotContainerRunner` final argv
  carries one `--device` per leased device and none when unallocated; an unsafe id is rejected
  before the runtime is reached (QC-002).
- [x] RED T4.7 `worker/daemon/device_passthrough_test.go`: the action-tool and trap-probe one-shot
  runners inherit the `start_node` allocation, and an explicit request allocation wins (QC-002).
- [x] GREEN T4.8 `worker/daemon/daemon.go`: `ExecuteActionRequest`/`PollTrapRequest`
  `AllocatedDevices`, `Options.ActionContainerRunnerFactory`, and
  `NewOneShotContainerRunner(devices)` into `SessionMountLayout`. (The interim per-daemon memo was
  replaced by the authoritative lease lookup in T4.17 — see QC-007.)
- [x] RED T4.9 `internal/actor/node/device_passthrough_internal_test.go`:
  `TestOnlyDispatchSpecCarriesAllocation` proves `DispatchSpec` is the sole allocation carrier and
  `StartOrResumeReq` exposes no silently discarded field (QC-004).
- [x] GREEN T4.10 `internal/actor/node/types.go`: stray `StartOrResumeReq.AllocatedDevices` removed.
- [x] RED T4.11 `sandbox/runtime/device_args_test.go`: privileged nesting plus allocation is
  rejected with no argv; unprivileged nesting still emits the per-device flags; unallocated
  privileged nesting keeps its baseline argv (QC-003).
- [x] GREEN T4.12 `sandbox/runtime/sidecar.go`: fail-closed guard in `BuildSidecarRunArgs`.
- [x] RED T4.13 `sandbox/runtime/host_test.go` + `worker/runner/tool_device_env_internal_test.go`:
  gatekeeper and production-style tool-exec children observe exactly the leased devices (QC-005).
- [x] GREEN T4.14 `worker/runner/worker_runner.go`: `resolveToolExec` then overlay for host
  dispatch, leaving container exec untouched (QC-001).
- [x] GREEN T4.15 `worker/daemon/device_passthrough_test.go`: `signallingReporter` bounds the
  passthrough tests on the post-flush outcome report (QC-006).
- [x] RED T4.16 `worker/daemon/device_passthrough_test.go`: `leaseRegistry` (a `ListProcesses`
  capable fake) plus `grantedLease`; the action and probe one-shots resolve the epoch-keyed live
  lease, and stale/foreign grants resolve to nothing (QC-007).
- [x] GREEN T4.17 `worker/daemon/daemon.go`: the unsound memo is deleted; `leaseLister`,
  `leaseKeyForNode`, `cloneAllocatedDevices` and `resolveOneShotDevices` make the control plane's
  lease the single one-shot authority, with no cross-node or historical fallback (QC-007).
- [x] RED T4.18 `worker/daemon/device_passthrough_test.go`: `TestActionOneShotResolvesLeaseOnNonOwningWorker`
  (two daemons, lease owner ≠ action executor), `TestActionOneShotFinalArgvForEpochFence`
  (final argv), `TestMergeCandidateUsesOnlyItsOwnClaim` (QC-002 / QC-009).
- [x] GREEN T4.19 `sandbox/runtime/host.go`: `HostEngine.WithAllocatedDevices` +
  unexported `allocatedDevices`/`deviceScoped`, and `Exec` applies the overlay last, after
  sanitisation and after the caller env map (QC-008).
- [x] RED T4.20 `worker/daemon/device_passthrough_test.go`: real Linux children launched through the
  action and trap-probe host paths report exactly the leased ids, and `""` when nothing is leased,
  while the parent advertises `CUDA_VISIBLE_DEVICES=7,8,9` (QC-008 / QC-009).
- [x] RED T4.21 `sandbox/runtime/device_visibility_integration_test.go` (`//go:build integration`):
  deterministic CDI fixture via `--cdi-spec-dir`; the leased device is visible through the sidecar
  that hosts the nested engine and the unleased one is not; an unallocated sidecar sees neither.
  Skips with an explicit reason when no CDI-capable runtime is present (QC-011).
- [x] RED T4.22 `worker/daemon/device_passthrough_test.go`: `productionRegistryAdapter` (the exact
  adapter type `NewDaprRegistryClient` returns) drives the real `OneShotContainerRunner`;
  `TestProductionRegistryAdapterEmitsActionLeaseDeviceFlags` and
  `TestProductionRegistryAdapterEmitsProbeLeaseDeviceFlags` assert the final argv carries
  `nvidia.com/gpu=0`/`=1` `/` `=4` for a granted lease and none when unleased. Initially RED because
  the shipped adapter had no `ListProcesses` (QC-013).
- [x] GREEN T4.23 `cli/server_cmd.go` + `worker/daemon/daemon.go`: `daprControlPlaneAdapter` (the
  adapter installed at `worker_cmd.go:181` and `server_cmd.go:347`) and `stubRegistryClient` both
  implement `ListProcesses`, sharing `daemon.ListSlotLeases` and pinned by
  `var _ daemon.LeaseLister` compile-time guards; `LeaseLister` exported for that assertion while
  staying off `RegistryClient` (QC-012).
- [x] RED T4.24 `worker/daemon/device_passthrough_test.go`: `TestHostActionChildSeesLeaseDeviceEnv` /
  `TestHostProbeChildSeesLeaseDeviceEnv` switched from `leaseRegistry` to the shipped adapter, and
  `TestProductionRegistryAdapterWithoutListerCapabilityFailsClosed` +
  `TestOneShotWithoutLeaseViewWarnsOncePerRun` + `TestListSlotLeasesFailsClosedWithoutClient` pin
  the fail-closed and loud-degradation behaviour (QC-012/QC-013).
- [x] GREEN T4.25 `worker/daemon/daemon.go`: `warnOneShotWithoutLeaseView` reports the missing lease
  view through `Options.Warnf` (wired to the command logger in production) naming the reason, the
  `run/node` and the epoch, so a grantless one-shot is distinguishable from a CPU-only lease.

## Verification gates

- [x] G1 `gofmt -l .` prints nothing.
- [x] G2 `go vet ./...` passes.
- [x] G3 `go vet -tags integration ./internal/sandbox/... ./internal/worker/... ./internal/actor/...` passes.
- [x] G4 `go test ./internal/sandbox/... ./internal/worker/... ./internal/actor/... -count=1` passes.
- [x] G5 `go test ./... -count=1` passes.
- [x] G6 `git status --porcelain` lists only allowlisted files (plus the recorded `podman.go`
  deviation).

## Verification results (executed, slice complete)

| Gate | Command | Result |
|------|---------|--------|
| G1 | `gofmt -l .` | no output |
| G2 | `go vet ./...` | pass |
| G3 | `go vet -tags integration ./internal/sandbox/... ./internal/worker/... ./internal/actor/...` | pass |
| G4 | `go test ./internal/sandbox/... ./internal/worker/... ./internal/actor/... -count=1` | all `ok` |
| G5 | `go test ./... -count=1` | all `ok`, no skips added |
| G6 | `git status --porcelain` | only `specs/065-device-isolation-cdi-and-host-env/{research,tasks}.md`; all Go changes were captured by the host checkpoints |

RED evidence (verbatim first failures):

```
internal/sandbox/runtime/device_args_test.go:51:9: layout.AllocatedDevices undefined (type SessionMountLayout has no field or method AllocatedDevices)
internal/sandbox/runtime/host_test.go:478:45: undefined: sandboxspec.AllocatedDevice
internal/actor/node/device_passthrough_internal_test.go:26:3: unknown field AllocatedDevices in struct literal of type registry.ClaimSlotResp
internal/actor/node/device_passthrough_internal_test.go:32:86: req.AllocatedDevices undefined (type daemon.StartNodeRequest has no field or method AllocatedDevices)
devices: expected [{nvidia gpu 0} {nvidia gpu 1}] actual []spec.AllocatedDevice <nil>   (worker/daemon forward)
```
