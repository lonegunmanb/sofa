# Implementation Plan: Slice 062

## Design

1. `internal/sysinfo/probe.go`
   - `HostReader` interface: `NumCPU`, `Hostname`, `VirtualMemory(ctx)`, `CPUModel(ctx)`,
     `LookPath`.
   - `defaultHostReader` uses `runtime.NumCPU`, `os.Hostname`, platform-tagged
     `readVirtualMemory` / `readCPUModel`, and `exec.LookPath`.
   - `Probe(ctx, ProbeOptions) (HostInfo, error)` emits built-in attributes, sorted runtime
     set, `meta.<key>`, and `TotalMilliCPU = cpuCount * 1000`. A memory-read failure is a
     non-panicking warning error while all readable attributes are retained.
   - `ParseMeta([]string) (map[string]string, error)` validates keys `^[a-zA-Z0-9_.-]+$`,
     rejects empty keys/missing `=`, allows empty values, last-wins duplicates.
2. `internal/sysinfo/reserve.go`
   - `ComputeCapacity(HostInfo, ReserveOptions) (Capacity, error)`.
   - Unset memory ⇒ `min(1<<30, total/10)`; `"0"` ⇒ 0; else `wontonsched.ParseMemoryBytes`.
   - Unset/`"0"` CPU ⇒ 0; else `wontonsched.ParseMilliCPU`.
   - Reject `reserve >= total` on both dimensions with actionable wrapped errors.
3. `internal/actor/registry` (additive)
   - `RegisterProcessReq` / `ProcessRecord` gain total/allocatable CPU/memory and
     `Attributes map[string]string` with JSON tags from the contract.
   - Create and update paths persist the fields; maps are cloned on write and on read.
4. `internal/worker/daemon` (additive)
   - `daemon.Options` gains plain pass-through fields; both `RegisterProcessReq` literals
     forward them. No `sysinfo` import in the daemon.
5. `internal/cli`
   - `--memory-reserve` (default `""`), `--cpu-reserve` (default `"0"`), repeatable
     `--meta` on `sofa worker` and `sofa server`.
   - `resolveHostCapacity` parses meta, probes, and computes capacity. Flag/validation
     errors are fatal; host reader failure becomes a warning and capacity-known=false.
   - Capacity + attributes forwarded into `daemon.Options` (`sofa worker` and
     `sofa server --dev`).

## Authorized Contract Amendment (human-signed, 2026-12-04)

The blueprint specifies `github.com/shirou/gopsutil/v4`. The human operator explicitly
approved a scope/contract change for this slice: **the host-reader contract is frozen as
zero-dependency platform readers**, with `gopsutil/v4` recorded as an approved future swap
of `defaultHostReader` only.

Rationale (verified in this environment): the repository root is mounted read-only and the
runtime write boundary excludes `go.mod`/`go.sum`, so a new module requirement cannot be
added (`go get` → `open /workspace/go.mod: read-only file system`; `touch go.mod`,
`mount --bind` → `Read-only file system` / `permission denied`). The probe is therefore
implemented with the standard library plus platform syscalls (`golang.org/x/sys` is already
a direct requirement), keeping `CGO_ENABLED=0` and the exact same
`HostReader`/`Probe`/`ComputeCapacity` contract. The `HostReader` interface mirrors the
gopsutil call shape, so replacing the platform readers with
`mem.VirtualMemoryWithContext`/`cpu.InfoWithContext` later is a one-file change that does
not touch callers or tests. The signed approval is recorded in `spec.md` and
`research.md`; the amendment is a frozen contract, not a deviation.

## Constitution Check

| Principle | Check | Result |
|-----------|-------|--------|
| I. Spec-Driven Development | `spec.md`, `plan.md`, `tasks.md` authored before code | PASS |
| II. Zero-CGo & Portability | No cgo; build-tagged platform readers; `CGO_ENABLED=0 build` on Linux/Darwin/Windows | PASS (host-reader dependency amended by human sign-off) |
| III. Reuse over Re-implementation | `wontonsched.ParseMemoryBytes/ParseMilliCPU` reused for all unit parsing | PASS |
| IV. Runtime Safety Invariants | Invalid reserve never reaches a daemon; non-positive allocatable rejected | PASS |
| V. Test-First (TDD) | RED tests written and run before implementation | PASS |
| VI. Single-Purpose Slices | Probe/reserve/labels only; scheduling/GPU/061 flag untouched | PASS |

## Complexity Tracking

| Knock-on file | Justification |
|---------------|---------------|
| `internal/actor/registry/types.go` + `actor.go` | `RegisterProcessReq` is constructed inside `internal/worker/daemon`; capacity cannot reach persisted `ProcessRecord` without additive fields on both request and record. |
| `internal/worker/daemon/daemon.go` | The daemon owns both register literals (initial + post-fence); plain fields are the thinnest transport and avoid importing `sysinfo` into the actor/worker core. |
| `internal/cli/{worker,server}_cmd.go` | Startup is the only place flags are parsed; CLI owns probe/compute and fatal-vs-warning policy. |
| `internal/sysinfo/hostinfo_{linux,darwin,windows,other}.go` | **Authorized contract amendment (human-signed, 2026-12-04).** The blueprint's `gopsutil/v4` reader cannot be added because `go.mod`/`go.sum` are read-only and outside the runtime write boundary. The operator froze the host-reader contract as zero-dependency platform readers (`/proc`, `sysctl`, `GlobalMemoryStatusEx` + registry), with gopsutil/v4 an approved future swap of `defaultHostReader` only. No caller/test/contract change is required for that future swap. |
