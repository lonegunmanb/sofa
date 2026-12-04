# Tasks: Slice 063 (TDD ordered)

Tests are never optional. Each story lists RED test tasks before GREEN implementation.

## Story 1 — NVIDIA physical cards

- [x] T1.1 RED: `TestProbeNVIDIAHomogeneousCardsAggregate` (2× 24564 MiB → one group, 2 instances, `memory=="25757220864"`, `is_mig=="false"`).
- [x] T1.2 RED: `TestProbeNVIDIAHeterogeneousCardsSplit` (A100 + L4 → two groups, deterministic order, distinct IDs).
- [x] T1.3 RED: `TestProbeNVIDIAUnhealthyCardRetained` (`Unknown Error`/`ERR!` kept, `Healthy=false`, non-empty `HealthDesc`).
- [x] T1.4 RED: `TestProbeNVIDIASilentWhenToolMissing` (`LookPath` false → empty, nil error).
- [x] T1.5 GREEN: `internal/sysinfo/gpu_nvidia.go` physical query parsing, CSV splitter, aggregation, health detection.
- [x] T1.6 REFACTOR: share the ordered `(Model, MemoryBytes, IsMIG)` aggregation helper.

## Story 2 — MIG instances & ignored IDs

- [x] T2.1 RED: `TestProbeNVIDIAMIGInstancesReplaceParent` (3× `1g.10gb` + 1× `3g.40gb` → 4 instances, `is_mig=="true"`, 10/40 GiB, parent UUID absent).
- [x] T2.2 RED: `TestProbeNVIDIAIgnoredGPUIDs` (ignore whole card, ignore one MIG UUID, ignore MIG parent → children dropped).
- [x] T2.3 GREEN: `nvidia-smi -L` parsing, MIG profile memory conversion, ignored-ID set, parent cascade.
- [x] T2.4 REFACTOR: single `parseMIGProfileMemory` helper documented in `research.md`.

## Story 3 — Apple GPU

- [x] T3.1 RED: `TestProbeAppleGPUOnlyWhenHostSandboxOnDarwinArm64` (table: `(darwin,arm64,true)`→1 group; false/amd64/linux→empty).
- [x] T3.2 GREEN: `internal/sysinfo/gpu_apple.go` gate, `system_profiler` + `sysctl` parsing, single `apple-gpu-0` instance.

## Story 4 — Platform dispatch

- [x] T4.1 RED: `TestProbeGPUsDispatchByPlatform` (never calls the NVIDIA runner on darwin; never calls Apple on linux).
- [x] T4.2 GREEN: `ProbeGPUs` dispatch with `runtime` defaults.

## Story 5 — Registry persistence

- [x] T5.1 RED: `TestRegisterProcessPersistsDeviceGroups` (2 groups incl. MIG; round-trip JSON; `devices` present; `healthy:false` preserved).
- [x] T5.2 RED: `TestRegisterProcessIsolatesDeviceGroups` (mutate request after register; stored state unchanged).
- [x] T5.3 GREEN: `registry/types.go` additive `Devices`; `registry/actor.go` `cloneDeviceGroups` on write and read.

## Story 6 — Daemon pass-through

- [x] T6.1 RED: `TestWorkerDaemonRegistrationCarriesDeviceGroups` (both initial and post-fence payloads carry devices).
- [x] T6.2 GREEN: `daemon.Options.Devices`; both `RegisterProcessReq` literals forward it.

## Story 7 — CLI flags & wiring

- [x] T7.1 RED: `TestWorkerAcceptsIgnoredGPUIDsFlag` (comma-separated + repeated reach `GPUProbeOptions.IgnoredGPUIDs`; devices land in `resolvedHostCapacity.Devices`).
- [x] T7.2 RED: `TestWorkerDegradesWhenGPUProbeFails` (probe error → warning, startup continues, capacity intact).
- [x] T7.3 RED: `TestServerDevRegistrationCarriesDeviceGroups` (`sofa server --dev` forwards devices into dev worker options).
- [x] T7.4 GREEN: `hostCapacityFlags.{IgnoredGPUIDs,GPUProbe}`, `resolvedHostCapacity.Devices`, `resolveHostCapacity` GPU probing.
- [x] T7.5 GREEN: `--ignored-gpu-ids` on `sofa worker` and `sofa server`; `devServerConfig.Devices`.

## Verification

- [x] T8.1 `gofmt -l .` empty.
- [x] T8.2 `go vet ./...`.
- [x] T8.3 `go test ./... -count=1`.
- [x] T8.4 `CGO_ENABLED=0 go build ./...`.
- [x] T8.5 `CGO_ENABLED=0 go test ./internal/sysinfo/... ./internal/actor/registry/... ./internal/cli/... ./internal/worker/daemon/... -count=1`.
## Additional regression tests (added during implementation)

- [x] T9.1 `TestRegisterProcessOmitsDevicesWhenAbsent` — `devices` is `omitempty`.
- [x] T9.2 `TestRegistryReadsLegacyRecordWithoutDevices` — pre-063 records still load.
- [x] T9.3 `TestWorkerSilentWhenNoGPUProbeError` — an absent GPU emits no warning.
- [x] T9.4 `TestGPUFlagsRegisteredOnWorkerAndServer` — `--ignored-gpu-ids` is a `stringSlice` on both commands.

## QC-001 repair — partial `--query-gpu` output must be preserved

- [x] T10.1 RED: `TestProbeNVIDIAPartialQueryFailurePreservesGroups` (row printed before the
  command error still becomes a group, and the error is still returned).
- [x] T10.2 RED: `TestProbeNVIDIAPartialQueryFailureMIGParentStaysNonAllocatable` (partial
  query with a MIG-enabled parent: children emitted, parent never allocatable, error kept).
- [x] T10.3 RED: `TestProbeNVIDIATotalQueryFailureReturnsError` (no usable row ⇒ empty + error).
- [x] T10.4 RED: `TestProbeNVIDIAMIGListFailureKeepsParsedGroups` (`-L` failure keeps non-MIG
  groups and reports the failure).
- [x] T10.5 GREEN: parse `out` before checking the command error; `errors.Join` the query,
  parse, and MIG-listing failures so a later step never overwrites an earlier one.
- [x] T10.6 Contract/spec updated: `contracts/gpu-probe-contract.md` degradation rules and
  `spec.md` invariant 2 now state the partial-output guarantee explicitly.
- [x] T10.7 Re-ran all five verification gates.

## QC-002 repair — partial `nvidia-smi -L` output must be preserved

- [x] T11.1 RED: `TestProbeNVIDIAMIGListFailureKeepsParsedGroups` rewritten so the fake `-L`
  returns a valid parent header plus a `MIG 1g.10gb … (UUID: MIG-…)` child **and** a non-nil
  error (previously an error with no bytes, which could not catch the loss).
- [x] T11.2 RED: `TestProbeNVIDIABothQueryAndListFailureJoinErrors` (query and listing both
  fail; both errors survive, children keep parity).
- [x] T11.3 GREEN: always call `parseNVIDIAMIG(listOut, …)` before inspecting `listErr`, then
  join the listing error with the parse and query errors instead of returning early.
- [x] T11.4 Contract/research updated: `contracts/gpu-probe-contract.md` states the
  partial-output rule applies to both NVIDIA commands; `research.md` corrects the earlier
  over-broad "never short-circuits" claim.

## QC-003 repair — bounded startup probe

- [x] T12.1 RED: `TestWorkerDegradesWhenGPUProbeHangs` (probe blocks on `<-ctx.Done()`;
  `gpuProbeTimeout` shrunk to 100 ms; worker still reaches `errDaemonCaptureStop` with a
  warning and the parsed group in daemon options).
- [x] T12.2 RED: `TestDevServerDegradesWhenGPUProbeHangs` (same for `sofa server --dev`).
- [x] T12.3 GREEN: `var gpuProbeTimeout = 10 * time.Second`; `probeHostDevices` derives
  `context.WithTimeout(ctx, gpuProbeTimeout)` (nil-ctx guard), preserving caller cancellation.

## QC-004 repair — failure and format coverage

- [x] T13.1 `TestProbeAppleGPUDegradesSilently` — nine degradation cases (missing/failing
  tools, empty display list, blank model, garbage JSON, unparsable/zero `hw.memsize`) all
  assert `nil, nil`.
- [x] T13.2 `TestProbeNVIDIAUnhealthyValueTable` — `[N/A]` and `N/A` added alongside
  `Unknown Error` / `ERR!`, asserting `Healthy=false` and raw `HealthDesc`.
- [x] T13.3 `TestProbeNVIDIAPhysicalQuotedModelName` — quoted comma-bearing model name unquoted
  with fields still aligned.
- [x] T13.4 `TestProbeNVIDIAMIGProfileMemory` — `1g.10gb`, `3g.40gb`, `7g.80gb`, `1g.5gb`,
  `1g.512mb`, `4g.2048mb` exact bytes; malformed profiles rejected.
- [x] T13.5 `TestProbeNVIDIAMIGInstancesReplaceParent` tightened to the exact 3×1g.10gb +
  1×3g.40gb layout with ordered UUIDs and per-profile memory.

## QC-005 repair — CLI degradation and server forwarding coverage

- [x] T14.1 `TestWorkerDegradesWhenGPUAndMemoryProbesBothFail` — both warnings on stderr
  (pins `joinCapacityWarnings`), capacity unknown, attributes intact, devices forwarded.
- [x] T14.2 `TestServerDevRegistrationCarriesDeviceGroups` extended with mixed
  comma-separated/repeated `--ignored-gpu-ids`, asserting the flattened
  `GPUProbeOptions.IgnoredGPUIDs` and `AllowHostSandbox == false` on the `--dev` probe.
- [x] T14.3 `TestServerWithoutDevNeverProbesGPUs` — control-plane-only server never probes.

## Verification (re-run after QC-002 … QC-005 repairs)

- [x] T15.1 `gofmt -l .` empty.
- [x] T15.2 `go vet ./...`.
- [x] T15.3 `go test ./... -count=1`.
- [x] T15.4 `CGO_ENABLED=0 go build ./...`.
- [x] T15.5 `CGO_ENABLED=0 go test ./internal/sysinfo/... ./internal/actor/registry/... ./internal/cli/... ./internal/worker/daemon/... -count=1`.
