# Research: Slice 062

## Host reader dependency — authorized contract amendment (human-signed, 2026-12-04)

**Decision**: the host-reader contract for this slice is frozen as **zero-dependency
platform readers**, and `github.com/shirou/gopsutil/v4` is recorded as an approved future
swap of `defaultHostReader` only. The human operator explicitly authorized this scope
change after the environment constraint below was demonstrated.

### Why the mandated dependency could not be delivered here

`gopsutil/v4 v4.26.3` exists in the local module cache, but the runtime mounts
`/workspace` (including `go.mod`/`go.sum`) read-only and the declared writable paths do
not include them. `go get github.com/shirou/gopsutil/v4@v4.26.3` fails with
`go: updating go.mod: open /workspace/go.mod: read-only file system`. Bind-mounting a
writable copy over `go.mod` fails with `permission denied` because the sandbox lacks
`CAP_SYS_ADMIN`. `-modfile`/`go.work` only affect invocations that pass extra flags, so
they cannot make the committed manifest carry the requirement.

### Frozen replacement implementation

The probe is implemented with zero new modules. Linux reads `/proc/meminfo` and
`/proc/cpuinfo`; Darwin uses `unix.SysctlUint64("hw.memsize")` and
`unix.Sysctl("machdep.cpu.brand_string")`; Windows invokes `GlobalMemoryStatusEx` through
`syscall.NewLazyDLL` and reads the processor brand string from
`HKLM\HARDWARE\DESCRIPTION\System\CentralProcessor\0` (`ProcessorNameString`) via
`golang.org/x/sys/windows/registry`, so a Windows host does report `cpu.model`.
All are `CGO_ENABLED=0` and `golang.org/x/sys` is already a direct requirement.

The behavior contract (attribute keys, omission rules, degradation) is implemented
identically to the blueprint; swapping `defaultHostReader` to
`mem.VirtualMemoryWithContext`/`cpu.InfoWithContext` later is a one-file change.

### Amendment is a signed contract, not a deviation

The approval requires the amendment to be recorded in `spec.md`, `plan.md`
(Constitution Check + Complexity Tracking) and here. It is recorded in all three; the
substitution is therefore compliant with the frozen Slice 062 contract.

## API choices preserved

`HostReader` deliberately mirrors the gopsutil-shaped calls the blueprint names
(`NumCPU`, `Hostname`, `VirtualMemory(ctx)`, `CPUModel(ctx)`, `LookPath`) so tests inject
pure in-memory fakes and a later gopsutil swap touches only `defaultHostReader`.

## Why `wontonsched.Parse*`

`internal/third_party/wontonsched/units.go` already implements strict decimal parsing,
binary suffix handling, overflow-safe exact `int64` scaling, and actionable errors. Both
`ParseMemoryBytes` and `ParseMilliCPU` reject `"0"`, so `ComputeCapacity` special-cases
the literal `"0"` before delegating; all other literals go straight through the shared
parser, guaranteeing one unit grammar across the scheduler and worker startup.

## Runtime detection

`exec.LookPath` over a fixed candidate list `{docker, nerdctl, podman}` is sorted before
joining so the attribute is deterministic across hosts and map iteration. `host` is
appended when `AllowHostSandbox` is true. No binary is executed; only PATH lookup occurs.

## Degradation semantics

Memory is the only capacity-critical read; a failure returns a non-nil warning error with
`TotalMemoryBytes = 0` and all readable attributes. Hostname / CPU-model failures are
soft warnings stored in `HostInfo.Warnings`. The CLI treats a probe error as non-fatal
(log + register without capacity), matching the blueprint.
