# Tasks: Slice 062 (TDD ordered)

Tests are never optional. Each story lists RED test tasks before GREEN implementation.

## Story 1 — Reserve formula

- [x] T1.1 RED: `TestReserveDefaultFormula` (64 GiB ⇒ 1 GiB; 4 GiB ⇒ total/10).
- [x] T1.2 RED: `TestReserveExplicitValues` (`"0"`, `"2g"`, `"512m"`, cpu `"0.5"`, invalid).
- [x] T1.3 RED: `TestReserveRejectsNonPositiveAllocatable` (equal and greater, both dims).
- [x] T1.4 GREEN: `internal/sysinfo/reserve.go` `ComputeCapacity`.
- [x] T1.5 REFACTOR: reuse `wontonsched.Parse*`; no duplicated unit grammar.

## Story 2 — Probe & attributes

- [x] T2.1 RED: `TestProbeBuiltInAttributes` (os/arch/hostname/model/cores/memory/runtime/host).
- [x] T2.2 RED: `TestProbeMetaAttributes` (valid, invalid key forms, duplicate last-wins).
- [x] T2.3 RED: `TestProbeDegradesWhenReaderFails` (no panic, attrs retained, warning error).
- [x] T2.4 GREEN: `internal/sysinfo/probe.go` (`HostReader`, `Probe`, `ParseMeta`).
- [x] T2.5 GREEN: platform-tagged zero-CGo readers (`/proc`, sysctl, Win32).

## Story 3 — Registry persistence

- [x] T3.1 RED: `TestRegisterProcessStoresCapacityAndAttributes` (round-trip + update).
- [x] T3.2 GREEN: `registry/types.go` additive fields.
- [x] T3.3 GREEN: `registry/actor.go` create + update persistence and map cloning.

## Story 4 — Daemon pass-through

- [x] T4.1 GREEN: `daemon.Options` plain capacity/attribute fields.
- [x] T4.2 GREEN: both `RegisterProcessReq` literals forward fields.

## Story 5 — CLI flags

- [x] T5.1 RED: `TestWorkerRejectsInvalidMetaFlag`.
- [x] T5.2 RED: `TestWorkerRejectsInvalidReserveFlags`.
- [x] T5.3 RED: `TestWorkerAcceptsCapacityAndMetaFlags`.
- [x] T5.4 GREEN: `resolveHostCapacity` helper + worker/server flags and wiring.

## Verification

- [x] T6.1 `gofmt -l .` empty.
- [x] T6.2 `go vet ./...`.
- [x] T6.3 `go test ./... -count=1`.
- [x] T6.4 `CGO_ENABLED=0 go build ./...`.
- [x] T6.5 `CGO_ENABLED=0 go test ./internal/sysinfo/... ./internal/actor/registry/... ./internal/cli/...`.

## Story 7 — QC round 1 repairs

- [x] T7.1 RED: `TestProbeOmitsZeroMemoryTotal` proves `(0, nil)` memory is unavailable, not `memory.total="0"`.
- [x] T7.2 GREEN: probe omits zero totals and returns the degradation warning.
- [x] T7.3 RED: `TestValidateReserveLiterals` / `TestWorkerValidatesFlagsEvenWhenMemoryProbeFails` prove invalid literals and CPU exhaustion fail before Dapr even when the memory probe fails.
- [x] T7.4 GREEN: `ValidateReserveLiterals` runs before probe; `ValidateCPUReserve` bounds reserves against a known CPU total on the degraded path.
- [x] T7.5 GREEN: Windows `readCPUModel` queries the registry processor brand string; `normalizeCPUModel` tested.
- [x] T7.6 GREEN: control-plane-only `sofa server` no longer probes hardware or validates worker reserve/label flags; only `--dev` does.
- [x] T7.7 RED: `TestWorkerRegistrationCarriesCapacityAndLabels`, `TestDevServerRegistrationCarriesCapacityAndLabels`, `TestWorkerDegradesToAttributesWhenMemoryProbeFails` capture `daemon.Options` through an injectable factory.
- [x] T7.8 RED: `TestWorkerDaemonRegistrationCarriesCapacityAndAttributes` asserts initial and post-fence registration payloads.
- [x] T7.9 RED: `TestRegisterProcessIsolatesAttributesWithoutSerialization` and `TestCloneAttributes` prove clone boundaries using a by-reference state manager; verified to fail when cloning is removed.

## Story 8 — QC round 2: authorized host-reader contract amendment

- [x] T8.1 Record the human-signed amendment in `spec.md` (Authorized Contract Amendment + Invariant 5).
- [x] T8.2 Record the amendment in `plan.md` (Constitution Check row II + Complexity Tracking row for `internal/sysinfo/hostinfo_*.go`).
- [x] T8.3 Record the amendment in `research.md` (frozen zero-dependency platform readers; gopsutil/v4 as approved future `defaultHostReader` swap).

## Story 9 — QC round 2 test-coverage repairs

- [x] T9.1 RED: `TestProbeSoftFailuresOmitKeysAndWarn` sets `hostnameErr`/`cpuErr`, a zero CPU count, and no runtimes; asserts a nil top-level error, retained `os`/`arch`/`memory.total`/`meta.pool`, non-empty `HostInfo.Warnings` naming hostname and cpu model, and omission of `hostname`, `cpu.model`, `cpu.cores`, `runtime`. Verified RED by removing the warning appends (fails with `Warnings = ["logical cpu count unavailable"]`), then restored.
- [x] T9.2 RED: `TestProbeMetaValueEdgeCases` asserts `empty=` is a present key with an empty value (through `ParseMeta` and `Probe`) and `expr=a=b` keeps the literal `a=b`. Verified RED twice: splitting on every `=` yields `"a"`, and skipping empty values drops `meta.empty`; both restored.
- [x] T9.3 RED: `TestControlPlaneServerIgnoresWorkerReserveFlags` now injects a call-recording reader and asserts zero host reads; a companion `TestDevServerDoesProbeHostHardware` asserts a non-zero count so the recorder is proven live. Verified RED by hoisting the capacity probe above the `dev` branch (count 7, plus reserve-flag errors), then restored.

## Story 10 — QC round 3 test-coverage repairs

- [x] T10.1 RED: `TestProbeOmitsEmptyHostnameAndDetectsNerdctl` asserts a successful empty hostname read omits the `hostname` key, and that `nerdctl` is recognized in the sorted runtime set (`docker,nerdctl,podman`, plus `docker,host,nerdctl,podman` with `AllowHostSandbox`). Verified RED twice: assigning `attrs["hostname"]` unconditionally fails with `got ""`, and removing `nerdctl` from `runtimeCandidates` fails with `runtime = "docker,podman"`; both restored.
- [x] T10.2 RED: `TestRegistryCapacityWireNames` asserts the literal JSON keys `total_milli_cpu`, `allocatable_milli_cpu`, `total_memory_bytes`, `allocatable_memory_bytes`, `attributes` for both `RegisterProcessReq` and `ProcessRecord`, and that `attributes` is omitted (omitempty) when nil. Verified RED by renaming the tag to `total_milli_cpus`.
- [x] T10.3 RED: `TestRegistryReadsLegacyRecordWithoutCapacityFields` seeds a pre-slice persisted payload without the new keys and asserts `ListProcesses` still returns the record with zero capacity and empty attributes. Verified RED by rejecting records with zero `total_milli_cpu` in `loadState`.
- [x] T10.4 RED: `TestDevServerDegradesToAttributesWhenMemoryProbeFails` drives `server --dev` with a failing memory reader and asserts the `warning` on stderr, daemon construction, retained `hostname`/`meta.pool`/`os`/`arch`/`cpu.model`, no `memory.total`, and all four capacity fields zero. Verified RED by deleting the dev-server warning print and by nulling the forwarded attributes; both restored.
