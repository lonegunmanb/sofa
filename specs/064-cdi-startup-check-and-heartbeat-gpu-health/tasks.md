# Tasks: Slice 064 (TDD ordered)

Tests are never optional. Each story lists RED test tasks before GREEN implementation tasks, with
the recorded RED failure evidence. All tasks are `[x]` at completion.

## Story 1 — CDI spec validation (`internal/sysinfo`)

- [x] T1.1 RED: `TestEnsureNVIDIACDIAcceptsGeneratedSpec` (YAML `kind: nvidia.com/gpu` + 1 device → nil; `.yml` variant → nil).
- [x] T1.2 RED: `TestEnsureNVIDIACDIAcceptsJSONSpec` (JSON with `kind: nvidia.com/gpu` + lowercase `devices` / PascalCase `Devices` / upper-case kind → nil).
- [x] T1.3 RED: `TestEnsureNVIDIACDIFailsWhenSpecMissing` (missing dir / empty dir / `devices: []` / other-vendor `kind` / undecodable / wrong extension → exact error text).
- [x] T1.4 RED: `TestEnsureNVIDIACDISkipsWhenNoNVIDIAGPU` (CPU-only, Apple-only, zero-instance NVIDIA group, other vendor → nil, dirs never read).
- [x] T1.5 RED: `TestDisableGPUSkipsValidationAndClearsDevices` (`DisableGPU` with missing dirs → nil error, `ReportDevices()` empty) + `TestDefaultCDISearchDirs`.
- [x] T1.6 RED: `TestHasContainerRuntime` (docker/nerdctl/podman true; `host`, empty, `containerd`, nil false).
- [x] T1.7 RED: `TestEnsureNVIDIACDIIgnoresDirectories` / `TestHasContainerRuntimeMatchesJoinedProbeAttribute` (a `nested.yaml` directory is skipped; the joined `"docker,podman"` probe attribute is recognised).
- [x] T1.8 GREEN: `internal/sysinfo/cdi.go` (`CDIOptions`, `ReportDevices`, `EnsureNVIDIACDI`, `HasContainerRuntime`, `DefaultCDISearchDirs`, exact error constant).
- [x] T1.9 REFACTOR: single `cdiDocumentHasNVIDIADevices` acceptance helper shared by the YAML and JSON decode paths; joined-runtime parsing loop replaces the single-value switch.
  - RED evidence: `go test ./internal/sysinfo -run 'CDI|DisableGPU|HasContainerRuntime' -count=1` →
    `internal/sysinfo/cdi_test.go:69:23: undefined: EnsureNVIDIACDI`, `undefined: CDIOptions`,
    `undefined: HasContainerRuntime`, `undefined: DefaultCDISearchDirs` (`build failed`).
  - GREEN evidence: same command → `ok github.com/lonegunmanb/sofa/internal/sysinfo 0.008s`.

## Story 2 — Registry device-health merge (`internal/actor/registry`)

- [x] T2.1 RED: `TestHeartbeatMergesDeviceHealthInPlace` (card 2 flips `healthy=false` + `health_desc`; card 1 stays healthy; caller slice mutation after the heartbeat does not leak; status stays `HEALTHY`).
- [x] T2.2 RED: `TestHeartbeatDeviceMergePreservesLease` (claim a slot, heartbeat with every instance unhealthy → lease count 1, same lease key/process, `ActiveSlots` intact).
- [x] T2.3 RED: `TestHeartbeatAbsentDevicesLeaveCachedHealth` (a nil-`devices` heartbeat and a subset heartbeat leave the degraded card untouched and keep both groups).
- [x] T2.4 RED: `TestHeartbeatReqDevicesJSONRoundTrip` (`devices` present with `healthy:false` + `health_desc`; omitted when nil).
- [x] T2.5 GREEN: `registry/types.go` `HeartbeatReq.Devices` (`devices,omitempty`); `registry/actor.go` `mergeDeviceHealth` + `Heartbeat` wiring.
- [x] T2.6 REFACTOR: `deviceGroupKey` + `deviceGroupHasInstance` helpers; instance-UUID fallback so two groups sharing a key cannot mis-route health.
  - RED evidence: `go test ./internal/actor/registry -run Heartbeat -count=1` →
    `unknown field Devices in struct literal of type registry.HeartbeatReq`,
    `decoded.Devices undefined (type registry.HeartbeatReq has no field or method Devices)` (`build failed`).
  - Intermediate GREEN failure (kept the test data, fixed the algorithm):
    `TestHeartbeatMergesDeviceHealthInPlace: a card reported unhealthy must flip to false` — two
    groups with an identical `(vendor,type,model,memory,is_mig)` key made the key-only lookup apply
    every report to the first group; fixed with the instance-ID fallback (T2.6).
  - GREEN evidence: `go test ./internal/actor/registry -count=1` → `ok ... 0.006s`.

## Story 3 — 30s device health re-probe (`internal/worker/daemon`)

- [x] T3.1 RED: `TestDaemonRefreshesDeviceSnapshotOnInterval` (`DeviceHealthInterval=10ms`, probe flips a card unhealthy → `Devices()` and a later heartbeat payload carry it; the initial registration still reports the startup snapshot; ≥2 probe calls).
- [x] T3.2 RED: `TestDaemonHeartbeatNotBlockedByDeviceProbe` (probe blocks on `ctx.Done()`; ≥3 heartbeats still arrive; `Stop` returns within 3s).
- [x] T3.3 RED: `TestDaemonDeviceHealthLoopStopsWithContext` (probe counter frozen after `Stop`).
- [x] T3.4 RED: `TestDaemonProbeFailureKeepsPreviousSnapshot` (second probe errors → snapshot and heartbeat payload keep the first, healthy, snapshot).
- [x] T3.5 RED: `TestDefaultDeviceHealthIntervalIsThirtySeconds` (frozen 30s constant).
- [x] T3.6 GREEN: `DefaultDeviceHealthInterval`, `Options.{DeviceProbe,DeviceHealthInterval}`, mutex-guarded snapshot (`devices`, `Devices()`, `setDevices`, `snapshotDevices`), `deviceHealthLoop`/`refreshDeviceHealth`, heartbeat + initial/post-fence registration read the snapshot.
- [x] T3.7 REFACTOR: one `snapshotDevices()` accessor for all three call sites; the clone deep-clones groups, attribute maps and instance slices so the cache is never aliased (round 2 moved that body into `internal/devicehealth.Clone`).
  - RED evidence: `go test ./internal/worker/daemon -run 'Device|ProbeNotBlocked' -count=1` →
    `undefined: daemon.DefaultDeviceHealthInterval`, `unknown field DeviceHealthInterval in struct
    literal of type daemon.Options`, `unknown field DeviceProbe`, `d.Devices undefined`.
  - GREEN evidence: `go test ./internal/worker/daemon -count=1` → `ok ... 0.630s`.

## Story 4 — CLI `--disable-gpu` + CDI gating (`internal/cli`)

- [x] T4.1 RED: `TestDisableGPUFlagRegisteredOnWorkerAndServer` (bool flag, default `false`, usage mentions CDI).
- [x] T4.2 RED: `TestWorkerDisableGPUSkipsProbeAndCDI` (probe never called even with Podman present and a broken CDI dir; zero devices; `DeviceProbe` nil; no remediation text).
- [x] T4.3 RED: `TestWorkerFailsWhenNVIDIACDIUnavailable` (nvidia probe + Podman + missing CDI dir → error contains the exact remediation text including the `nvidia-ctk` command and `--disable-gpu`).
- [x] T4.4 RED: `TestWorkerSkipsCDIWithoutContainerRuntime` (nvidia GPUs but no container runtime → startup proceeds, devices and `DeviceProbe` kept; host mode needs no CDI).
- [x] T4.5 RED: `TestWorkerValidatesCDIWhenSpecPresent` (Podman + valid `nvidia.yaml` → no warning, all devices kept).
- [x] T4.6 RED: `TestServerDevDegradesToCPUOnlyWhenCDIUnavailable` (warning with the remediation text, zero devices, no `DeviceProbe`, daemon still constructed).
- [x] T4.7 GREEN: `hostCapacityFlags.{DisableGPU,CDIDegrade,CDISearchDirs}`, `hostCDISearchDirs`, `validateHostCDI`, `probeHostDevices` disable path, `deviceHealthProbe`.
- [x] T4.8 GREEN: `--disable-gpu` on `sofa worker` and `sofa server`; strict policy in `worker_cmd.go`, degrade policy + `devServerConfig.DeviceProbe` in `server_cmd.go`; daemon `DeviceProbe` wiring.
  - RED evidence: `go test ./internal/cli -run 'DisableGPUFlag|WorkerDisableGPU|WorkerFailsWhenNVIDIACDI|WorkerSkipsCDI|WorkerValidatesCDI|ServerDevDegrades' -count=1` →
    `internal/cli/worker_cmd_test.go:1123:14: undefined: hostCDISearchDirs` (`build failed`).
  - GREEN evidence: same command → `ok github.com/lonegunmanb/sofa/internal/cli 0.016s`.

## Verification

- [x] T5.1 `gofmt -l .` prints nothing.
- [x] T5.2 `go vet ./...` clean.
- [x] T5.3 `go test ./internal/sysinfo ./internal/worker/daemon ./internal/actor/registry ./internal/cli -count=1` green (sysinfo 0.010s, daemon 0.652s, registry 0.013s, cli 10.390s).
- [x] T5.4 `go test ./... -count=1` green (no failure lines; only `ok` / `no test files`).
- [x] T5.5 `go test -tags integration ./internal/worker/daemon -count=1` executed. Result:
  `TestProcessRegistryAndWorkerDaemon_MultiDaprdSchedulingAndReminderFailover` fails with
  `daprhost: resolve daprd binary: daprd not found in ~/.dapr/bin or PATH` — a missing external
  Dapr sidecar binary in the runner sandbox, not a slice-064 regression (the test never reaches
  daemon device code).

## Round 1 QC rework (RED -> GREEN, re-verified)

- [x] T6.1 RED: `TestEnsureNVIDIACDIFailsWhenSpecMissing/{yaml-without-kind,json-without-kind,yaml-devices-mapping,json-devices-mapping,yaml-devices-scalar}` — a spec without a top-level `kind`, or a `devices` node that is a mapping/scalar, must not satisfy the NVIDIA requirement.
  - RED evidence: `go test ./internal/sysinfo -run TestEnsureNVIDIACDI -count=1` →
    `json-without-kind`, `yaml-without-kind`, `json-devices-mapping`, `yaml-devices-mapping`:
    `An error is expected but got nil` (the old `(kind absent || nvidia)` rule and the
    map-counting `cdiDocumentLen` accepted them).
- [x] T6.2 GREEN: `cdiDocumentHasNVIDIADevices` requires `kind == nvidia.com/gpu`
  **and** a non-empty sequence from `cdiDeviceListLen` (slice/array only).
  (Round 2 first implemented this case-insensitively; round 4 T9.1 supersedes that with exact
  equality per the frozen blueprint §3.)
  `TestEnsureNVIDIACDIAcceptsJSONSpec` keeps only kind-bearing positives.
  - GREEN evidence: `go test ./internal/sysinfo -count=1` → `ok ... 0.006s`.
- [x] T6.3 RED: `TestEnsureNVIDIACDISkipsNamedPipe` (`syscall.Mkfifo` entry named `nvidia.yaml`) must return the remediation error without opening the pipe.
  - RED evidence: same command → `cdi_nonregular_unix_test.go:36: CDI scan blocked on a named
    pipe; startup must never wait on a non-regular spec entry` (3s deadline) — the old scan only
    skipped directories and reached `os.ReadFile`, which blocks on a FIFO.
- [x] T6.4 GREEN: `cdiDirHasNVIDIADevices` classifies every candidate with `os.Stat` (symlink
  targets followed) and skips anything that is not a regular file;
  `TestEnsureNVIDIACDIFollowsSymlinkedSpec` keeps the `/var/run/cdi` symlink case working.
  - GREEN evidence: `go test ./internal/sysinfo -count=1` → `ok ... 0.006s` (FIFO test finishes in
    milliseconds).
- [x] T6.5 RED: `TestDaemonPartialProbeDegradationAppliesObservedHealth` (probe returns one usable
  group plus a degradation error → card 2 must flip unhealthy, card 1 preserved, warning surfaced).
  - RED evidence: `go test ./internal/worker/daemon -run 'TestDaemonPartialProbeDegradation|TestDaemonDeviceSnapshotIsolation|TestDaemonFenceReRegisters' -count=1` →
    `unknown field Warnf in struct literal of type daemon.Options` (`build failed`), then after
    the option existed: `Condition never satisfied ... a usable partial probe result must update
    the reported health of the cards it covers`.
- [x] T6.6 GREEN: `Options.Warnf`, `overlayDeviceHealth`, `refreshDeviceHealth` applies a
  non-empty payload on a degradation error (overlaying only `Healthy`/`HealthDesc` and keeping
  unreported inventory) and keeps the previous snapshot only on a totally empty payload. The CLI
  wires `daemonWarnf` (`sofa worker` / `sofa server`) as the sink.
- [x] T6.7 RED: `TestDaemonDeviceSnapshotIsolation` — mutating `Options.Devices` after `New`, or
  mutating `Devices()`'s attribute map / instance field, must not change the next heartbeat or
  registration payload.
  - RED evidence: with the old `slices.Clone`-only snapshot the test would observe the mutated
    values; the `Warnf` build break above prevented a clean run, so RED was captured together
    with T6.5.
- [x] T6.8 GREEN: the single deep clone covers groups + attribute maps + instance slices (now `devicehealth.Clone`);
  `Devices()` delegates to the single `snapshotDevices()` body; `New` clones `Options.Devices`.
  - GREEN evidence: `go test ./internal/worker/daemon -count=1` → `ok ... 0.652s`.
- [x] T6.9 RED: `TestHeartbeatIgnoresMismatchedVendorReport` — an AMD report reusing a cached
  NVIDIA instance id must not overwrite that card.
  - RED evidence: `go test ./internal/actor/registry -run 'TestHeartbeatIgnoresMismatchedVendorReport|TestHeartbeatAppliesChangedProbeMetadata|TestHeartbeatTwoCardHealthWithActiveLease' -count=1` →
    `a foreign-vendor report must not overwrite a card` / `Should be empty, but was amdgpu: lost`.
- [x] T6.10 GREEN: `mergeDeviceHealth` resolves an instance to its full-tuple group first, then
  only to a same-`vendor` group that owns the instance id (`matchSameVendorInstance`); bare-id
  matching removed. `TestHeartbeatAppliesChangedProbeMetadataForKnownInstance` pins the other
  half: a renamed group still receives the health update and the registry keeps its own metadata.
  - GREEN evidence: `go test ./internal/actor/registry -count=1` → `ok ... 0.007s`.
- [x] T6.11 RED/GREEN: `TestHeartbeatTwoCardHealthWithActiveLease` — register two cards, claim a
  lease, heartbeat card 2 unhealthy with changed model/memory: persisted state keeps card 1
  healthy, card 2 unhealthy (`Unknown Error`), `HEALTHY` status, `ActiveSlots == 1` and the lease
  intact.
- [x] T6.12 RED/GREEN: `TestDaemonFenceReRegistersRefreshedDeviceHealth` — refresh with a fake
  probe, fence on the first heartbeat that carries the unhealthy observation, assert the
  post-fence registration carries the refreshed health (the startup registration still carries
  the startup snapshot).
- [x] T6.13 RED/GREEN (mutation-checked): `TestServerDevDisableGPUCutsProbeAndReProbe` — the
  behavioural `sofa server --dev --disable-gpu` path: probe never called, no CDI validation (no
  `nvidia-ctk` text), zero embedded-worker devices, nil `DeviceProbe`. Temporarily dropping
  `DisableGPU: disableGPU` in `server_cmd.go` made the test fail with the CDI warning, proving it
  guards the forwarding rather than just flag registration.
- [x] T6.14 Docs reconciled with the frozen blueprint: `contracts/cdi-validation.md` (kind
  required, sequence-only `devices`, mode-based non-regular skip), `contracts/heartbeat-devices.md`
  (constrained vendor+id identity rule + new guarantee rows), `spec.md`, `plan.md`,
  `data-model.md`, `research.md`.
- [x] T6.15 Verification re-run: `gofmt -l .` empty, `go vet ./...` clean,
  `go test ./internal/sysinfo ./internal/worker/daemon ./internal/actor/registry ./internal/cli -count=1`
  green, `go test ./... -count=1` green.

## Round 2 QC rework (RED -> GREEN, re-verified)

- [x] T7.1 Re-audit QC-001 against HEAD instead of trusting the earlier patch: `cdiDocumentHasNVIDIADevices`
  requires the top-level `kind` to satisfy `EqualFold(kind, nvidia.com/gpu)` (superseded in round 4
  by exact equality — see T9.1) and `cdiDeviceListLen` (slice/array only) `> 0`. No kind-less acceptance path remains in `cdi.go`, `contracts/cdi-validation.md`,
  `spec.md` or `data-model.md`.
  - Verification: `go test ./internal/sysinfo -run TestEnsureNVIDIACDI -count=1 -v` →
    `yaml-without-kind`, `json-without-kind`, `yaml-devices-mapping`, `json-devices-mapping`,
    `yaml-devices-scalar` all FAIL (rejected) as required; positives `lowercase-devices`,
    `pascal-case-devices`, `upper-case-kind` PASS; `ok internal/sysinfo 0.013s`.
- [x] T7.2 Re-audit QC-005 against HEAD: exactly one accessor (`snapshotDevices()`) performs the
  deep clone inside the mutex and is used by `Devices()`, the heartbeat and both registration
  paths; `New` and `setDevices` clone on entry so the caller's slice can never alias the cache.
  - Verification: `go test ./internal/worker/daemon -run TestDaemonDeviceSnapshotIsolation -count=1` →
    PASS (mutating the returned attribute map/instance and the original `Options.Devices` leaves the
    next heartbeat and both registration payloads byte-identical).
- [x] T7.3 RED (QC-010): `internal/devicehealth/devicehealth_test.go` — a table-driven identity test
  (full-tuple hit, same-vendor rename hit, foreign-vendor miss, absent inventory, empty report,
  duplicate same-key groups), deep-clone isolation, empty-map normalisation, and the empty-cache
  caller-policy case.
  - RED evidence: `go test ./internal/devicehealth -count=1` →
    `github.com/lonegunmanb/sofa/internal/devicehealth: no non-test Go files in
    /workspace/internal/devicehealth` / `FAIL ... [build failed]`.
- [x] T7.4 GREEN (QC-010): new leaf package `internal/devicehealth` with `Clone` and
  `OverlayHealth` only (plus the private `groupKey`/`groupHasInstance`/`matchSameVendorInstance`/
  `cloneAttributes` helpers). It imports only `strings` + `wontonsched`, so neither caller gains a
  dependency on the other.
  - GREEN evidence: `go test ./internal/devicehealth -count=1` → `ok 0.002s`.
- [x] T7.5 REWIRE (QC-010 + QC-005): `registry/actor.go` drops `cloneDeviceGroups`,
  `deviceGroupKey`, `deviceGroupHasInstance` and `matchSameVendorInstance`; `mergeDeviceHealth`
  delegates to `devicehealth.OverlayHealth` and every persisted-device assignment uses
  `devicehealth.Clone`. `daemon.go` drops `daemonDeviceGroupKey`/`daemonGroupHasInstance`;
  the daemon calls `devicehealth.Clone` directly at every cache boundary (no pass-through copy of
  the clone body remains) and `overlayDeviceHealth` keeps only the daemon-specific empty-cache
  seeding policy around `devicehealth.OverlayHealth`.
  - Verification: `grep` shows no remaining duplicate key/clone helper in either package;
    `go vet ./internal/worker/daemon ./internal/actor/registry` clean.
- [x] T7.6 Behaviour preserved end-to-end: `go test ./internal/devicehealth ./internal/actor/registry
  ./internal/worker/daemon -count=1` → `ok 0.004s / 0.011s / 0.649s`, covering the QC-003 partial
  overlay, the QC-004 constrained identity rule and the QC-006 two-card/lease and refresh→fence
  scenarios through the shared implementation.
- [x] T7.7 Docs reconciled: `plan.md`, `contracts/heartbeat-devices.md` and `research.md` name
  `internal/devicehealth` as the single home of the clone + identity rule and record why the
  call-site policies stay split.
- [x] T7.8 Verification re-run: `gofmt -l .` empty, `go vet ./...` clean,
  `go test ./internal/sysinfo ./internal/worker/daemon ./internal/actor/registry ./internal/cli -count=1`
  green, `go test ./... -count=1` green.

## Round 3 QC rework (documentation only, no new CLI feature)

- [x] T8.1 (QC-011) `spec.md` goal rewritten: the runtime-health story now states that refreshed
  per-instance health is visible through the existing `ProcessRegistry`/`ListProcesses` actor API
  and the `HeartbeatReq.Devices` wire field, with an explicit "delivered operator-facing surface"
  paragraph naming what this slice does and does not ship.
- [x] T8.2 (QC-011) `spec.md` US4 restated around `ListProcesses`: the observation point is the
  process record's `devices` (the same API the dashboard already reads), and the story states
  slice 064 adds no `sofa worker list` command.
- [x] T8.3 (QC-011) `spec.md` non-goals gained a `sofa worker list` deferral row: the worker CLI
  keeps only `sofa worker` (run); an operator CLI surface over device health is deferred to a
  separate slice that owns the worker CLI.
- [x] T8.4 (QC-011) `contracts/heartbeat-devices.md` gained a "Read surface" section: health is
  read back from `ListProcesses`/`ProcessRecord.devices`; no new CLI subcommand is part of this
  contract.
- [x] T8.5 (QC-011) `/.sofa/artifacts/summary.md` records the delivered-vs-deferred split
  explicitly, so the summary no longer implies an operator CLI was added.
- [x] T8.6 Verification (doc-level, no code change): `grep -rn "worker list"
  specs/064-cdi-startup-check-and-heartbeat-gpu-health/` returns only the deferral statements
  (goal line, US4, non-goals) and no promise of a delivered command;
  `grep -n "worker" internal/cli/worker_cmd.go` confirms `Use: "worker"` and no child command, so
  the spec now matches the code. `gofmt -l .` / `go vet ./...` / `go test ./... -count=1`
  unaffected (documentation-only change, re-run for completeness).

## Round 4 QC rework (RED -> GREEN, re-verified)

- [x] T9.1 (QC-012) RED: `TestEnsureNVIDIACDIFailsWhenSpecMissing/{yaml-upper-case-kind,yaml-padded-kind,json-upper-case-kind,json-padded-kind}`
  and the `upper-case-kind` positive removed from `TestEnsureNVIDIACDIAcceptsJSONSpec` — the frozen
  blueprint §3 requires `kind == "nvidia.com/gpu"`, and a runtime resolves CDI kind names
  literally, so a differently cased or whitespace-padded kind registers no `nvidia.com/gpu`
  namespace and must not satisfy the gate.
  - RED evidence: `go test ./internal/sysinfo -run TestEnsureNVIDIACDI -count=1` →
    `json-upper-case-kind`, `yaml-upper-case-kind`, `json-padded-kind`, `yaml-padded-kind`:
    `Error: An error is expected but got nil.` (the old `EqualFold(TrimSpace(kind))` accepted them).
- [x] T9.2 (QC-012) GREEN: `cdiDocumentHasNVIDIADevices` compares `cdiString(kind)` with plain `==`
  against `NVIDIACDIKind` (no case folding, no trimming); the `kind`/`Kind` **key** alias lookup is
  unchanged.
  - GREEN evidence: `go test ./internal/sysinfo -count=1` → `ok github.com/lonegunmanb/sofa/internal/sysinfo`.
- [x] T9.3 (QC-012) Docs reconciled with the frozen blueprint: `contracts/cdi-validation.md` (two
  new rejection rows for cased/padded kinds; acceptance clause now says "equals exactly, no case
  folding, no whitespace trimming"), `spec.md` FR3, `plan.md`, `data-model.md`, `research.md`
  (key aliases stay case-insensitive; the `kind` *value* must be exact).
- [x] T9.4 (QC-013) RED: `TestOverlayHealthRejectsDelimiterCollision` — cached
  `(nvidia, gpu, A|B)` vs reported `(nvidia|gpu, A, B)` with identical `memory`/`is_mig` and a
  shared instance ID must leave the cached card `Healthy=true` with an empty `HealthDesc`.
  - RED evidence: `go test ./internal/devicehealth -run TestOverlayHealthRejectsDelimiterCollision -count=1` →
    `a colliding tuple overwrote cached health: wontonsched.DeviceInstance{ID:"gpu-shared", Healthy:false, HealthDesc:"foreign report"}`
    (the `"|"`-joined key made both tuples equal, so the full-match branch skipped the vendor check).
- [x] T9.5 (QC-013) GREEN: `groupKey` is now a comparable struct
  `{vendor, typ, model, memory, isMIG}` built by `groupKeyOf` and compared field-wise — no
  delimiter, no concatenation. `contracts/heartbeat-devices.md` gained a "Tuple identity is
  field-wise" section.
  - GREEN evidence: `go test ./internal/devicehealth ./internal/actor/registry ./internal/worker/daemon -count=1`
    → all `ok`.
- [x] T9.6 (QC-014) RED (mutation): `TestServerDevArmsDeviceHealthProbe` runs `server --dev` with a
  GPU-recording probe, then asserts the captured daemon options carry a non-nil `DeviceProbe` with
  a zero `DeviceHealthInterval` (so the daemon applies `DefaultDeviceHealthInterval`), and invokes
  it to prove it re-probes the host and returns the refreshed `healthy=false` reading.
  - Mutation evidence (the coverage gap QC-014 describes): deleting
    `DeviceProbe: deviceHealthProbe(capacityFlags, resolvedHost.Devices)` in `server_cmd.go` →
    `TestServerDevArmsDeviceHealthProbe: Expected value not to be nil` — even though every other
    CLI test stayed green. Deleting the second forwarding site
    (`DeviceProbe: cfg.DeviceProbe` in `runDevServer`) produced the identical failure. Both files
    were restored byte-identically (`diff -q` clean).
- [x] T9.7 (QC-015) Docs: `spec.md` (delivered read surface + deferred list), non-goals,
  US4, `contracts/heartbeat-devices.md` ("Read surface"), `quickstart.md` and
  `/.sofa/artifacts/summary.md` no longer claim REST/WebSocket/dashboard consumers of
  `ListProcesses`; `GET /api/v1/workers`, `WorkersView`, WebSocket worker views and
  `sofa worker list` are all recorded as deferred to slice `067`.
  - Verification: `grep -rn "REST\|dashboard\|WorkersView" specs/064-*/` shows only deferral
    statements; `grep -rn "ListProcesses" internal/server internal/webui internal/cli web` finds no
    consumer.
- [x] T9.8 Verification re-run: `gofmt -l .` empty, `go vet ./...` clean,
  `go test ./internal/sysinfo ./internal/worker/daemon ./internal/actor/registry ./internal/cli ./internal/devicehealth -count=1`
  green, `go test ./... -count=1` green.

## Round 5 — QC-016 default device-health cadence coverage

- [x] T10.1 (QC-016) Gap audit: no test exercised the default-resolution branch in
  `daemon.New` (`if deviceHealth <= 0 { deviceHealth = DefaultDeviceHealthInterval }`).
  `TestDefaultDeviceHealthIntervalIsThirtySeconds` only compared the exported constant, every
  ticker test set `DeviceHealthInterval: 5ms`/`10ms` explicitly, and
  `TestServerDevArmsDeviceHealthProbe` asserted the CLI leaves the option unset (`assert.Zero`)
  and then called the captured probe directly — so the branch that decides the production
  cadence was never executed by a running daemon.
- [x] T10.2 (QC-016) RED (mutation), mutation A — default branch set to `45 * time.Second`:
  `go test ./internal/worker/daemon -run TestDaemonDefaultDeviceHealthCadence -count=1` →
  `Error: Should be zero, but was 1` / `Messages: the re-probe must not run before one full DefaultDeviceHealthInterval`
  and `Messages: the default cadence must re-probe once per DefaultDeviceHealthInterval`. The whole
  pre-existing daemon + CLI suite stayed green under this mutation, which is exactly the coverage
  hole QC-016 describes.
- [x] T10.3 (QC-016) RED (mutation), mutation B — default branch set to `5 * time.Second` (too
  short): same test → `Error: Should be zero, but was 5` /
  `Messages: the re-probe must not run before one full DefaultDeviceHealthInterval`. So the test
  pins the cadence from both directions instead of merely asserting "some period". Both mutations
  were reverted from a pristine copy; `git diff --name-only` lists only
  `internal/worker/daemon/daemon_test.go` (i.e. `daemon.go` is byte-identical to HEAD).
- [x] T10.4 (QC-016) GREEN: `TestDaemonDefaultDeviceHealthCadence` in
  `internal/worker/daemon/daemon_test.go` runs a real daemon (no erroring `Start`) inside a
  `testing/synctest` bubble with `DeviceProbe` set and **no** `DeviceHealthInterval` override, and
  asserts, on virtual time:
  1. zero probe calls after `DefaultDeviceHealthInterval - 2ms` have elapsed (no probe before one
     full period);
  2. exactly one call at the 30s mark, with the recorded `time.Since(start)` rounding to
     `DefaultDeviceHealthInterval`;
  3. still one call one 2ms short of the second period, then the second call 4ms later, with
     `secondProbe - firstProbe == DefaultDeviceHealthInterval` (no drift, re-armed loop);
  4. the refreshed `healthy=false` reading actually reaches the next `Heartbeat` payload.
  - GREEN evidence: `go test ./internal/worker/daemon -run 'TestDaemonDefaultDeviceHealthCadence|TestDefaultDeviceHealthIntervalIsThirtySeconds' -count=1`
    → `ok github.com/lonegunmanb/sofa/internal/worker/daemon 0.01s` (virtual time, no 30s wall
    clock cost, deterministic — `synctest.Wait()` drains the bubble's goroutines between steps).
- [x] T10.5 Verification re-run: `gofmt -l .` empty, `go vet ./...` clean,
  `go test ./internal/sysinfo ./internal/worker/daemon ./internal/actor/registry ./internal/cli ./internal/devicehealth -count=1`
  green, `go test ./... -count=1` green.
