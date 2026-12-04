# Feature Specification: `internal/sysinfo` Host Probing on `gopsutil/v4`

**Feature Directory**: `specs/062b-adhoc-sysinfo-gopsutil/`

**Created**: 2026-12-04

**Status**: Implemented by this slice (ad-hoc follow-up to `062`)

**Blueprint**: `docs/stage6/062-host-cpu-memory-probe-and-reserves.md` (behavior contract)

**Parent spec**: `specs/062-host-cpu-memory-probe-and-reserves/spec.md`

**Depends on**: `062`

## Authorization

Slice `062` recorded a human-signed contract amendment that froze the host reader as
zero-dependency platform files *and* recorded `gopsutil/v4` as an approved future swap of
`defaultHostReader` only. This slice executes that approved swap. No caller, test, or
attribute contract changes.

## Goal

Replace the four build-tagged `hostinfo_*.go` platform readers (`/proc` parsing, Darwin
`sysctl`, Win32 `GlobalMemoryStatusEx` + registry, and the unsupported-GOOS stub) with a
single `defaultHostReader` backed by `github.com/shirou/gopsutil/v4@v4.26.3`
(`mem.VirtualMemoryWithContext`, `cpu.InfoWithContext`), keeping `HostReader`,
`Probe`, `ParseMeta`, and `reserve.go` behaviorally identical except for the two ratified
"Parity Exceptions" below, and keeping the package zero-CGo on Linux, Darwin, and Windows.
Every other GOOS keeps the pre-adoption stub via `reader_stub.go`.

## Scope

- `go.mod` / `go.sum`: add `github.com/shirou/gopsutil/v4 v4.26.3` as a direct requirement.
- `internal/sysinfo/probe.go`: platform-neutral `Probe`, `ParseMeta`, `HostReader`, and the
  `NumCPU`/`Hostname`/`LookPath` methods of `defaultHostReader`.
- `internal/sysinfo/reader_gopsutil.go` (`//go:build linux || darwin || windows`): the
  gopsutil-backed `defaultHostReader` half plus injectable seams.
- `internal/sysinfo/reader_stub.go` (`//go:build !linux && !darwin && !windows`): the
  former `hostinfo_other.go` stub semantics, keeping the gopsutil import graph (and its
  uncached per-OS dependencies) out of every other target.
- `internal/sysinfo/probe_test.go`: deterministic seam tests plus a real-host smoke test.
- Delete `internal/sysinfo/hostinfo_linux.go`, `hostinfo_darwin.go`, `hostinfo_windows.go`,
  `hostinfo_other.go`.
- `internal/sysinfo/cpumodel.go`: trimming adjusted so NUL padding surrounding whitespace is
  also stripped, which is what the all-blank CPU-model parity case requires.

## Non-Goals

- No change to `HostReader` (its shape is the frozen contract implemented by CLI fakes).
- No new attribute keys, warnings, or reserve math; no change to `internal/cli`,
  `internal/actor`, `internal/worker`, `internal/server`, or `web/`.
- No new gopsutil capabilities (load average, swap, per-CPU stats, sensors) and no change
  to `NumCPU`/`Hostname`/`LookPath` (still `runtime.NumCPU`, `os.Hostname`, `exec.LookPath`).
- No module upgrade of unrelated dependencies and no `go` directive bump (`go 1.27.3`).

## Parity Acceptance Scenarios (vs. `062`)

1. **Attribute keys unchanged**: a successful probe emits exactly `os`, `arch`,
   `hostname`, `cpu.model`, `cpu.cores`, `memory.total`, `runtime`, `meta.<key>` under the
   same emptiness rules (blank hostname/model omitted; `os`/`arch` always present).
2. **Degradation unchanged**: a memory reader failure yields a non-fatal
   `sysinfo: probe host memory: ...` error, omits `memory.total`, keeps every readable
   attribute, and never panics. A `0` total is still treated as unavailable.
3. **Warnings unchanged**: `hostname: %v` and `cpu model: %v` warning strings are
   byte-identical; `cpu.model` is omitted (not blank-emitted) when the model is empty or
   unreadable.
4. **Reserve math unchanged**: `ComputeCapacity` default formula, explicit literals, and
   `reserve >= total` rejection are untouched and still pass their `062` tests.
5. **CPU model trimming**: gopsutil `InfoStat.ModelName` is passed through
   `normalizeCPUModel` (trim space and NUL padding); the first non-empty normalized result
   wins, so a leading whitespace/NUL-only entry is skipped and an all-blank non-empty slice
   yields an empty model with no warning.
6. **Context propagation**: the caller's `ctx` is checked before any host read (an
   already canceled context returns a wrapped `context.Canceled` and never probes), and the
   live context reaches the gopsutil call as a *derived* child that carries the pinned
   procfs root (see "Procfs Source Pinning"). Caller values, deadlines, and cancellation all
   propagate through that derivation.

## Platform Matrix

| GOOS | Memory source (gopsutil) | CPU model source (gopsutil) | CGo |
|------|--------------------------|-----------------------------|-----|
| linux | `mem` `/proc/meminfo` backend | `cpu` `/proc/cpuinfo` backend | none |
| darwin | `mem` `hw.memsize` sysctl backend | `cpu` `machdep.cpu.brand_string` backend | none |
| windows | `mem` `GlobalMemoryStatusEx` backend | `cpu` registry backend | none |
| other | no gopsutil backend linked; stub reports `sysinfo: memory probing unsupported on <goos>` | no gopsutil backend linked; stub returns empty model with nil error | none |

The `other` row is a build-tag decision, not a runtime one: `reader_stub.go` replaces
`reader_gopsutil.go`, so FreeBSD/Plan 9/NetBSD/OpenBSD/Solaris/AIX/DragonFly never link a
gopsutil `mem`/`cpu` backend even when gopsutil ships one. Those targets keep the exact
`hostinfo_other.go` result: a memory error that `Probe` turns into a non-fatal warning, and
an empty CPU model with **no** `cpu model` warning. `defaultHostReader.hostGOOS` also gates
the gopsutil path at seam level so the same degradation is unit-tested on a host platform.

## Procfs Source Pinning (Linux)

`062`'s Linux reader opened the fixed paths `/proc/meminfo` and `/proc/cpuinfo`. gopsutil
resolves its roots from `common.EnvMap` in the context (preferred) and then from
`HOST_PROC`/`HOST_SYS` in the process environment, so an inherited `HOST_PROC` would
silently redirect or suppress capacity reporting. `defaultHostReader` therefore hands
gopsutil a derived context carrying `common.EnvMap{HostProcEnvKey: "/proc",
HostSysEnvKey: "/sys"}`, which outranks the environment. Non-Linux targets are unaffected
because their backends do not consult those keys.

The pin is implemented as `context.WithValue`, i.e. a child of the caller's context, which
is how "forward the caller's context" and "never honor an inherited procfs override" are
satisfied at once: values, deadlines, and cancellation are inherited, and a pre-read
`ctx.Err()` check preserves the pre-adoption behavior of never probing the OS with a
canceled context.

## Parity Exceptions

Two `062` warning/selection behaviors cannot be preserved through the mandated upstream
calls. Both are explicit, documented exceptions — not re-implementations of the readers this
slice deletes — and both are pinned by tests.

1. **Darwin CPU-brand read failure is silent.** The pinned `cpu` Darwin backend discards the
   `machdep.cpu.brand_string` sysctl error and returns a zero `ModelName` with a nil error,
   so a failed read is indistinguishable from a legitimately empty model at this boundary.
   `CPUModel` therefore returns `("", nil)` and `Probe` omits `cpu.model` **without** the
   baseline `cpu model: ...` warning. Pinned by
   `TestProbeOmitsBlankCPUModelWithoutWarning` and
   `TestDefaultHostReaderCPUModeSelectionSkipsBlanks` (successfully returned blank models
   must not warn).
2. **Windows `cpu.model` is best effort.** The pinned `cpu` Windows backend reaches the
   `ProcessorNameString` registry value only after processor-topology, power-information,
   and SMBIOS probes succeed, and it suppresses its own registry open/read errors. A readable
   model can therefore be omitted when those unrelated reads fail, and a failed registry read
   no longer produces a warning. `Probe`'s own warning path is unchanged and still fires
   whenever the backend does return an error; pinned by
   `TestProbeWarnsAndOmitsModelOnCPUInfoError`.

Both exceptions are downstream observability gaps in the pinned upstream release; when
gopsutil exposes per-attribute errors for these backends the adapter can restore exact
parity without touching `Probe`.

## Zero-CGo Invariant

The package and its transitive dependency graph must build and test with `CGO_ENABLED=0`
for `linux`, `darwin`, and `windows`. gopsutil's `mem`/`cpu` packages select pure-Go
per-OS backends at that build configuration; its cgo-only paths sit behind `cgo` build
tags this slice never enables.

## Independent Test

`go test ./internal/sysinfo/ -run 'TestDefaultHostReader|TestProbeWithDefaultReader|TestPinnedHostRoots|TestProbeWarns'`,
`CGO_ENABLED=0 GOOS={linux,darwin,windows} go build ./internal/sysinfo/...`, and
`CGO_ENABLED=0 GOOS={plan9,freebsd} go build -mod=readonly ./internal/sysinfo/...` must all
pass, with the existing `062` probe/reserve suite remaining green without edits.

Host-verified (this slice's audit environment is `linux/amd64`): the whole probe/reserve
suite, the real-host smoke test, the `HOST_PROC=/proc/self` override regression, and the
`CGO_ENABLED=0` build/test matrix for `linux`. Darwin and Windows are verified by
cross-compilation only — their backends cannot be exercised here, which is why their two
behavior changes are ratified above as parity exceptions rather than claimed as verified
parity.
